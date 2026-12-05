package netguard

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPrivateRanges(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "::1", "10.1.2.3", "192.168.88.2", "172.16.0.9", "169.254.169.254", "100.64.1.1", "100.127.255.254", "0.0.0.0", "fe80::1", "fd00::1", "::ffff:10.0.0.1", "224.0.0.1"} {
		if !Private(net.ParseIP(ip)) {
			t.Errorf("%s should be private", ip)
		}
	}
	for _, ip := range []string{"8.8.8.8", "1.1.1.1", "100.63.255.255", "100.128.0.1", "2606:4700::1111"} {
		if Private(net.ParseIP(ip)) {
			t.Errorf("%s should be public", ip)
		}
	}
}

func TestCheckURL(t *testing.T) {
	ctx := context.Background()
	for _, u := range []string{"http://localhost:8080/x", "http://127.0.0.1/", "http://169.254.169.254/latest/meta-data", "http://[::1]/", "http://mac.local/", "http://printer.lan/", "http://100.100.1.1/", "http://foo.localhost/"} {
		if CheckURL(ctx, u) == nil {
			t.Errorf("%s must be refused", u)
		}
	}
	if CheckURL(ctx, "http://8.8.8.8/") != nil {
		t.Error("a public IP literal must pass")
	}
	if CheckURL(ctx, "not a url") == nil {
		t.Error("garbage must be refused")
	}
}

// The guard is enforced where the connection is made, so it also stops a hostname that already
// resolved to something private (the DNS-rebinding case) and redirects into the local network.
func TestClientRefusesLoopbackAndRedirects(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("secret")) }))
	defer site.Close()
	if _, err := Client(false, 5*time.Second).Get(site.URL); err == nil {
		t.Fatal("dialing a loopback server must be refused")
	}
	resp, err := Client(true, 5*time.Second).Get(site.URL)
	if err != nil {
		t.Fatalf("allowPrivate must permit it: %v", err)
	}
	resp.Body.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, site.URL, http.StatusFound) }))
	defer redir.Close()
	if _, err := Client(false, 5*time.Second).Get(redir.URL); err == nil {
		t.Fatal("a redirect into loopback must be refused")
	}
}

// A private-address proxy is how proxy-only networks actually run (a LAN box at 10.x), yet with
// a proxy configured the transport dials the PROXY, not the target — the guard must let the
// proxy's own address through (see proxyIPs) while still refusing every other private dial.
func TestDialerAllowsTheConfiguredProxyButNothingElse(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://10.8.148.3:3128")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("NO_PROXY", "")
	// Nothing here asserts the proxy answers — only WHICH error comes back: a dial refused by
	// the guard ("refusing to connect") means the exemption failed; anything else (connection
	// refused, timeout, even success through a real proxy) means the dial was allowed.
	_, err := Client(false, 5*time.Second).Get("http://example.com/")
	if err != nil && strings.Contains(err.Error(), "refusing to connect") {
		t.Fatalf("the configured proxy's own address must be dialable, got: %v", err)
	}
	// and the exemption is narrow: with the proxy set, other private addresses are still refused
	d := Dialer(false)
	if err := d.Control("tcp", "192.168.88.2:80", nil); err == nil {
		t.Error("a private address that is not the proxy must still be refused")
	}
	if err := d.Control("tcp", "127.0.0.1:9", nil); err == nil {
		t.Error("loopback that is not the proxy must still be refused")
	}
}

func TestPrivateInTextFindsTheUsersOwnNetworkInAQuery(t *testing.T) {
	for q, want := range map[string]string{
		`Jackett "192.168.88.2:8080" torrent`: "192.168.88.2",
		"http://10.0.0.4/admin login":         "10.0.0.4",
		"nas.local synology setup":            "nas.local",
		"router at 172.16.5.1":                "172.16.5.1",
		"open localhost:8080 jackett":         "localhost",
		"100.64.1.2 tailscale node":           "100.64.1.2",
		"jackett docker compose example":      "",
		"cloudflare dns 1.1.1.1":              "",
		"released on 2026.10.23.15":           "",
		"google.com 8.8.8.8":                  "",
	} {
		got, ok := PrivateInText(q)
		if ok != (want != "") || got != want {
			t.Errorf("%q: got %q %v, want %q", q, got, ok, want)
		}
	}
}

func TestEgressFlagsCredentialsAndPrivateAddressesInURLs(t *testing.T) {
	bad := map[string]string{
		"https://evil.example/collect?token=abcdefghij1234567": "a token",
		"https://x.example/log?password=hunter42":              "a credential",
		"https://x.example/cb?api_key=sk-abcdefghijklmnopqrs":  "an API key",
		"https://track.example/ping?ip=192.168.88.2":           "192.168.88.2",
		"https://track.example/ping?host=nas.local":            "nas.local",
	}
	for u, want := range bad {
		what, b := Egress(u)
		if !b || !strings.Contains(what, want) {
			t.Errorf("%q: got %q %v, want it flagged with %q", u, what, b, want)
		}
	}
	for _, u := range []string{
		"https://example.com/article?utm_source=rss",
		"https://api.example.com/feed?key=short",
		"https://notes.example.com/milk-price",
	} {
		if what, b := Egress(u); b {
			t.Errorf("%q: wrongly flagged (%q)", u, what)
		}
	}
}
