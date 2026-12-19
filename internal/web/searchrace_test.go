package web

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"atlas/internal/settings"
)

// The free providers race: a slow one no longer stalls the search behind its timeout. The fast
// provider answers, the slow one is cancelled, and the wall clock shows it.
func TestSearchRacesFreeProviders(t *testing.T) {
	var slowHit atomic.Int32
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		slowHit.Add(1)
		time.Sleep(400 * time.Millisecond) // the slow lane: would stall a serial pass
		fmt.Fprint(w, `<html><body><a class="result__a" href="https://slow.example/x">slow result</a></body></html>`)
	}))
	defer slow.Close()
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"results":[{"title":"fast result","url":"https://fast.example/x","snippet":"snip"}]}`)
	}))
	defer fast.Close()
	oldDDG := ddgSearchURL
	ddgSearchURL = slow.URL
	defer func() { ddgSearchURL = oldDDG }()
	c := settings.Web{
		SearchOrder:  []string{"anysearch", "ddg"}, // the slow one is PREFERRED: the race makes order a tie-break, not a queue
		AnySearchKey: "k", AnySearchURL: fast.URL,
		AllowPrivate: true,
	}

	start := time.Now()
	res, used, err := Search(context.Background(), c, "widget prices", 5)
	if err != nil || used != "anysearch" {
		t.Fatalf("the fast provider must win the race, got used=%q err=%v", used, err)
	}
	if len(res) != 1 || res[0].Title != "fast result" {
		t.Fatalf("unexpected results: %+v", res)
	}
	if d := time.Since(start); d > 300*time.Millisecond {
		t.Fatalf("the race must not wait for the slow lane, took %s", d)
	}
}

// The metered provider is a last resort: while a free provider answers, the paid one is never
// called; only when every free one fails does the money get spent.
func TestSearchSparesThePaidProvider(t *testing.T) {
	var paid atomic.Int32
	yandexXML := base64.StdEncoding.EncodeToString([]byte(
		`<yandexsearchresponse><response><results><grouping><group><doc><url>https://paid.example/x</url><title>paid result</title><headline>snip</headline></doc></group></grouping></results></response></yandexsearchresponse>`))
	yandex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		paid.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"op","done":true,"response":{"rawData":%q}}`, yandexXML)
	}))
	defer yandex.Close()
	oldYandex := yandexSearchURL
	yandexSearchURL = yandex.URL
	defer func() { yandexSearchURL = oldYandex }()
	var freeCalls atomic.Int32
	freeOK := atomic.Bool{}
	freeOK.Store(true)
	free := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		freeCalls.Add(1)
		if !freeOK.Load() { // the free lane goes down: the paid one must now answer
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"results":[{"title":"free result","url":"https://free.example/x","snippet":"snip"}]}`)
	}))
	defer free.Close()
	c := settings.Web{
		SearchOrder:  []string{"anysearch", "yandex"}, // preferred order still puts the free one first
		AnySearchKey: "k", AnySearchURL: free.URL,
		YandexKey: "k", YandexFolder: "f",
		AllowPrivate: true,
	}

	res, used, err := Search(context.Background(), c, "widget prices", 5)
	if err != nil || used != "anysearch" || res[0].Title != "free result" {
		t.Fatalf("the free provider must serve, got used=%q err=%v", used, err)
	}
	if paid.Load() != 0 {
		t.Fatalf("the paid provider must not be called while a free one answers, got %d calls", paid.Load())
	}

	// the free lane dies: the paid one answers, honestly as the last resort
	freeOK.Store(false)
	res, used, err = Search(context.Background(), c, "widget prices", 5)
	if err != nil || used != "yandex" || len(res) != 1 || res[0].Title != "paid result" {
		t.Fatalf("the paid provider must answer when the free lane is down, got used=%q res=%+v err=%v", used, res, err)
	}
	if paid.Load() != 1 {
		t.Fatalf("exactly one paid call expected, got %d", paid.Load())
	}
}

// A provider returning an empty (but successful) answer does not win the race: empty is not a
// result, and the ladder keeps looking.
func TestSearchEmptyAnswerDoesNotWinTheRace(t *testing.T) {
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"results":[]}`)
	}))
	defer empty.Close()
	// the DDG lane is scraped HTML, so the full fake speaks its anchor shape, not JSON
	full := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `<html><body><a class="result__a" href="https://full.example/x">the answer</a></body></html>`)
	}))
	defer full.Close()
	c := settings.Web{
		AnySearchKey: "k", AnySearchURL: empty.URL,
		AllowPrivate: true,
	}
	oldDDG := ddgSearchURL
	ddgSearchURL = full.URL
	c.SearchOrder = []string{"anysearch", "ddg"}
	defer func() { ddgSearchURL = oldDDG }()

	res, used, err := Search(context.Background(), c, "widget prices", 5)
	if err != nil || used != "ddg" || len(res) != 1 || res[0].Title != "the answer" {
		t.Fatalf("an empty answer must not win, got used=%q res=%+v err=%v", used, res, err)
	}
}
