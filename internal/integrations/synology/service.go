// Package synology gives agents control over a Synology NAS (DSM 7):
// Download Station task management and File Station operations (browse,
// upload, mkdir, copy, move, rename, delete) — enough to organize files and
// folders on the NAS end-to-end, not just add downloads.
package synology

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"atlas/internal/linkstore"
	"atlas/internal/netguard"
	"atlas/internal/settings"
)

// Service is the shared synology integration state: settings come from the
// settings store, staged download handoffs from the link store. A DSM client
// (session cookie, API map) is built lazily on first use and rebuilt when the
// connection-relevant settings change, so a settings edit never leaves the
// tools talking to the old NAS.
type Service struct {
	Settings *settings.Store
	Links    *linkstore.Store
	// Sim: the runtime sim lane — the NAS answers from fixtures (see sim.go).
	Sim bool

	mu  sync.Mutex
	key string     // settings generation the client was built from
	cl  *dsmClient // nil until the first successful connect
}

// cfg loads the synology settings, filling defaults for anything unset.
func (s *Service) cfg(ctx context.Context) settings.Synology {
	cfg := settings.Load(ctx, s.Settings, settings.KeySynology, settings.DefaultSynology())
	if cfg.Volume == "" {
		cfg.Volume = "volume1"
	}
	if cfg.TimeoutSeconds <= 0 {
		cfg.TimeoutSeconds = 30
	}
	return cfg
}

// periodKey identifies the connection-relevant part of the configuration. The
// URL, credentials and transport choices rebuild the client (a new DSM
// session); the volume and WebDAV URL are read per call and do not.
func periodKey(cfg settings.Synology) string {
	return cfg.URL + "\x00" + cfg.Account + "\x00" + cfg.Password + "\x00" +
		fmt.Sprint(cfg.InsecureTLS) + "\x00" + fmt.Sprint(cfg.TimeoutSeconds)
}

// client returns a connected DSM client for the current settings, building
// one when none exists or the settings generation changed. Concurrent callers
// share the build: the first does discovery and login while the rest wait,
// so a settings change never produces a burst of logins (DSM's Auto Block
// counts rapid successive ones).
func (s *Service) client(ctx context.Context) (*dsmClient, error) {
	cfg := s.cfg(ctx)
	if s.Sim {
		// The simulated NAS: the same client shape, answering from fixtures —
		// no discovery, no login, and no session to log out of.
		base := strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
		if base == "" {
			base = "https://nas.sim.local"
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.cl == nil || s.key != simClientKey {
			c := newDSMClient(cfg, base, nil)
			c.sim = true
			// ds_complete gates on this API being present; the sim client
			// carries it so the gate passes (dsAPI still falls back to DS1).
			c.apiMap["SYNO.DownloadStation2.Task.Complete"] = apiInfo{Path: "DownloadStation/entry.cgi", MaxVersion: 2}
			s.cl, s.key = c, simClientKey
		}
		return s.cl, nil
	}
	if strings.TrimSpace(cfg.URL) == "" || strings.TrimSpace(cfg.Account) == "" {
		return nil, errors.New("no Synology NAS configured (Settings → Synology)")
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		return nil, errors.New("the configured NAS URL must start with http:// or https://")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	key := periodKey(cfg)
	if s.cl != nil && s.key == key {
		return s.cl, nil
	}
	old := s.cl
	c := newDSMClient(cfg, base, newHTTPClient(cfg))
	if err := c.discoverAPIs(ctx); err != nil {
		return nil, fmt.Errorf("synology: discover APIs: %w", err)
	}
	if err := c.login(ctx); err != nil {
		return nil, fmt.Errorf("synology: %w", err)
	}
	s.cl, s.key = c, key
	if old != nil {
		// DSM caps how many sessions one account may hold open; leaving the
		// previous generation's session behind leaks one slot per settings
		// change. Best-effort and off the tool call's critical path.
		go old.logoutBackground()
	}
	return c, nil
}

// Close releases the DSM session. Without it every restart would leave its
// predecessor's session logged in on the NAS, and DSM caps how many a single
// account may hold open at once.
func (s *Service) Close(ctx context.Context) {
	s.mu.Lock()
	c := s.cl
	s.cl, s.key = nil, ""
	s.mu.Unlock()
	if c != nil {
		c.logout(ctx)
	}
}

// newHTTPClient builds the shared keep-alive HTTP client for one settings
// generation. It clones netguard's guarded transport pattern — the dialer
// refuses private destinations unless allowed, redirects are re-checked by
// name — adding DSM's usual self-signed-certificate exception when the user
// accepts it. There is no client-level timeout: requests carry their own
// context deadline (cfg.TimeoutSeconds) so long operations like fs_tree can
// make many sequential requests under one tool timeout.
func newHTTPClient(cfg settings.Synology) *http.Client {
	d := netguard.Dialer(cfg.AllowPrivate)
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           d.DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   6,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
	}
	if cfg.InsecureTLS {
		// NAS self-signed certificates; the setting is the user's opt-in.
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec
	}
	allowPrivate := cfg.AllowPrivate
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 8 {
				return errors.New("too many redirects")
			}
			if !allowPrivate {
				return netguard.CheckURL(req.Context(), req.URL.String())
			}
			return nil
		},
	}
}

// logoutBackground ends the client's session on a best-effort basis with its
// own bounded context, for callers that cannot hand one in (the old client
// being replaced after a settings change). The password never reaches a logout
// request, so failures are safe to log.
func (c *dsmClient) logoutBackground() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c.logout(ctx)
}
