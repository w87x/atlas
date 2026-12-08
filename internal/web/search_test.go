package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"atlas/internal/settings"
)

// A good html.duckduckgo answer parses into results with decoded addresses.
func TestSearchDDGParsesResults(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><body>
		<div class="result"><a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Ftransit.example%2Fbus42">Bus 42 timetable</a><a class="result__snippet">All stops and departure times</a></div>
		<div class="result"><a class="result__a" href="https://direct.example/page">Direct page</a><a class="result__snippet">A result whose link is already real</a></div>
		</body></html>`))
	}))
	defer site.Close()
	old := ddgSearchURL
	ddgSearchURL = site.URL
	defer func() { ddgSearchURL = old }()
	res, err := searchDDG(context.Background(), settings.Web{AllowPrivate: true}, "bus 42", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 2 {
		t.Fatalf("results: %+v", res)
	}
	if res[0].URL != "https://transit.example/bus42" || res[0].Title != "Bus 42 Timetable" && res[0].Title != "Bus 42 timetable" {
		t.Fatalf("the uddg tracking wrapper must be decoded: %+v", res[0])
	}
	if res[0].Snippet != "All stops and departure times" {
		t.Fatalf("snippet: %+v", res[0])
	}
	if res[1].URL != "https://direct.example/page" {
		t.Fatalf("a direct link is kept: %+v", res[1])
	}
}

// The anomaly wall answers HTTP 202 with a challenge page — a 2xx by status. The
// provider must name the block instead of parsing zero results out of the
// challenge and reporting "no results", which would read as an empty answer.
func TestSearchDDGNamesTheChallengePage(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`<html><body><form id="challenge-form" action="//duckduckgo.com/anomaly.js?sv=lite"><span class="header">DuckDuckGo</span></form></body></html>`))
	}))
	defer site.Close()
	old := ddgSearchURL
	ddgSearchURL = site.URL
	defer func() { ddgSearchURL = old }()
	_, err := searchDDG(context.Background(), settings.Web{AllowPrivate: true}, "bus 42", 5)
	if err == nil || !strings.Contains(err.Error(), "anti-bot") {
		t.Fatalf("the challenge must be named as a block, got: %v", err)
	}
}
