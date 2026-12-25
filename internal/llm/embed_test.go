package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// captureLog swaps the standard logger's output for a buffer so the tests can assert on the
// one-warning-per-streak behavior (counting lines, not just that logging happened).
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	flags := log.Flags()
	log.SetFlags(0)
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetFlags(flags); log.SetOutput(os.Stderr) })
	return &buf
}

func TestEmbedFailureStreakWarnsOnceAndSuccessRecovers(t *testing.T) {
	r := &Router{}
	buf := captureLog(t)
	warnings := func() int { return strings.Count(buf.String(), "llm: embedding model emb failing") }

	// below the threshold: a couple of failures can be bad luck, no announcement
	r.noteEmbed("emb", errors.New("connection refused"))
	r.noteEmbed("emb", errors.New("connection refused"))
	if w := warnings(); w != 0 {
		t.Fatalf("two failures must stay silent, got %d warnings", w)
	}
	// the streak reaches the threshold: exactly one warning, carrying the last error
	r.noteEmbed("emb", errors.New("no route to host"))
	if w := warnings(); w != 1 {
		t.Fatalf("a failing streak should warn exactly once, got %d", w)
	}
	if !strings.Contains(buf.String(), "no route to host") {
		t.Fatal("the warning should carry the last error")
	}
	// further failures keep counting but do not repeat the line
	for i := 0; i < 3; i++ {
		r.noteEmbed("emb", errors.New("still down"))
	}
	if w := warnings(); w != 1 {
		t.Fatalf("the warning must not repeat within a streak, got %d", w)
	}
	if n := r.embedFails["emb"]; n != 6 {
		t.Fatalf("failures are still counted after the warning, got %d", n)
	}
	// success clears the streak and says so once
	r.noteEmbed("emb", nil)
	if _, ok := r.embedFails["emb"]; ok {
		t.Fatal("a success must reset the streak")
	}
	if !strings.Contains(buf.String(), "llm: embedding model emb recovered") {
		t.Fatal("a success after failures should log the recovery")
	}
	// a fresh streak warns again — the reset really reset
	for i := 0; i < embedFailAfter; i++ {
		r.noteEmbed("emb", errors.New("down again"))
	}
	if w := warnings(); w != 2 {
		t.Fatalf("a new failing streak should warn again, got %d", w)
	}
	r.noteEmbed("emb", nil) // clears the fresh streak (and logs its recovery, as it should)
	// successes with no failing streak behind them stay quiet, and streaks are per model
	buf.Reset()
	r.noteEmbed("emb", nil)
	r.noteEmbed("other", errors.New("connection refused"))
	r.noteEmbed("other", nil)
	if buf.Len() != 0 {
		t.Fatalf("nothing to announce, got %q", buf.String())
	}
}

// newEmbedTestRouter builds a standalone Router around an httptest server serving /embeddings,
// so Embed runs through the real rotation and recording path (keyless provider: no database).
func newEmbedTestRouter(t *testing.T, failing func() bool) (*Router, *[]Call) {
	t.Helper()
	var mu sync.Mutex
	var calls []Call
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/embeddings" {
			http.NotFound(w, req)
			return
		}
		if failing() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"embedding server on fire"}}`))
			return
		}
		// one vector per input, as Client.Embed requires: it rejects a response missing any index
		var body struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(req.Body).Decode(&body)
		data := make([]map[string]any, len(body.Input))
		for i := range body.Input {
			data[i] = map[string]any{"index": i, "embedding": []float32{0.1, 0.2}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(srv.Close)
	r := &Router{
		client:     NewClient(),
		cool:       map[int64]time.Time{},
		embedFails: map[string]int{},
		snap: &snapshot{
			providers: map[int64]Provider{1: {ID: 1, Name: "testp", Kind: "custom", BaseURL: srv.URL, Enabled: true}},
			models:    map[string]Model{"emb": {ID: 1, Name: "emb", ProviderID: 1, ModelID: "text-embed-test", Kind: "embedding"}},
			lists:     map[string]List{},
			order:     []string{"emb"},
		},
	}
	r.OnCall(func(c Call) { mu.Lock(); calls = append(calls, c); mu.Unlock() })
	return r, &calls
}

func TestEmbedRecordsCallsOnTheUsageHookAndCountsFailures(t *testing.T) {
	buf := captureLog(t)
	failing := true
	r, callsPtr := newEmbedTestRouter(t, func() bool { return failing })
	calls := func() []Call { return *callsPtr }

	// ── failure: the Call lands on the hook with OK=false and the error, and the streak grows
	if v, err := r.Embed(context.Background(), "emb", []string{"hello"}); err == nil || v != nil {
		t.Fatalf("expected nil vectors and an error, got %v/%v", v, err)
	}
	cs := calls()
	if len(cs) != 1 {
		t.Fatalf("one embed should be recorded, got %d", len(cs))
	}
	c := cs[0]
	if c.Model != "emb" || c.Action != "embedding" || c.In != 1 || c.Out != 0 {
		t.Fatalf("wrong call shape: %+v", c)
	}
	if c.OK || c.Err == "" || !strings.Contains(c.Err, "500") || c.MS < 0 {
		t.Fatalf("failure not recorded faithfully: %+v", c)
	}

	// more failures cross the warning threshold; the hook keeps recording every one of them
	for i := 0; i < embedFailAfter; i++ {
		if _, err := r.Embed(context.Background(), "emb", []string{"hello"}); err == nil {
			t.Fatal("expected the failing endpoint to keep failing")
		}
	}
	if len(calls()) != 1+embedFailAfter {
		t.Fatalf("every embed should be recorded, got %d", len(calls()))
	}
	if w := strings.Count(buf.String(), "llm: embedding model emb failing"); w != 1 {
		t.Fatalf("the warning should fire once for the streak, got %d", w)
	}

	// ── success: OK=true with no error, the model actually used, and the streak recovers
	failing = false
	v, err := r.Embed(context.Background(), "emb", []string{"hello", "world"})
	if err != nil || len(v) != 2 || v[0] == nil || v[1] == nil {
		t.Fatalf("expected one vector per input, got %v/%v", v, err)
	}
	cs = calls()
	c = cs[len(cs)-1]
	if !c.OK || c.Err != "" {
		t.Fatalf("success not recorded faithfully: %+v", c)
	}
	if c.Model != "emb" || c.Action != "embedding" || c.In != 2 || c.Out != 0 {
		t.Fatalf("wrong call shape: %+v", c)
	}
	if _, ok := r.embedFails["emb"]; ok {
		t.Fatal("a successful embed must reset the failure streak")
	}
	if !strings.Contains(buf.String(), "llm: embedding model emb recovered") {
		t.Fatal("the recovery should be logged")
	}

	// the reset was real: failures below the threshold after a success stay silent
	failing = true
	for i := 0; i < embedFailAfter-1; i++ {
		_, _ = r.Embed(context.Background(), "emb", []string{"hello"})
	}
	if w := strings.Count(buf.String(), "llm: embedding model emb failing"); w != 1 {
		t.Fatalf("a reset streak below the threshold must not warn, got %d warnings", w)
	}
}

func TestEmbedSkipsRecordingWhenTheCallerGaveUp(t *testing.T) {
	r, callsPtr := newEmbedTestRouter(t, func() bool { return true })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.Embed(ctx, "emb", []string{"hello"}); err == nil {
		t.Fatal("a cancelled context should fail the embed")
	}
	if len(*callsPtr) != 0 {
		t.Fatalf("a caller that gave up is not a failure to record, got %+v", *callsPtr)
	}
	if n := r.embedFails["emb"]; n != 0 {
		t.Fatalf("a cancelled call must not count towards the streak, got %d", n)
	}
}

// The status bar asks the router whether embeddings are actually running (the EMB LED used to be
// a static configured/not-configured dot — a full re-embed ran with the LED never moving). In
// flight and just-finished calls both count; a cancelled call does not, like the usage hook.
func TestEmbedBusyTracksActivity(t *testing.T) {
	r, _ := newEmbedTestRouter(t, func() bool { return false })
	if r.EmbedBusy(time.Minute) {
		t.Fatal("a router that has never embedded must not read as busy")
	}
	entered, release := make(chan struct{}), make(chan struct{})
	blocking := func() bool { // hold one embed call in flight so busy can be observed mid-run
		select {
		case <-entered:
		default:
			close(entered)
		}
		<-release
		return false
	}
	r2, _ := newEmbedTestRouter(t, blocking)
	done := make(chan error, 1)
	go func() {
		_, err := r2.Embed(context.Background(), "emb", []string{"held"})
		done <- err
	}()
	<-entered
	if !r2.EmbedBusy(time.Second) {
		t.Fatal("an in-flight embed must read as busy")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !r2.EmbedBusy(10 * time.Second) {
		t.Fatal("a just-finished embed must stay busy within the window (the LED must not flicker between batches)")
	}
	time.Sleep(20 * time.Millisecond)
	if r2.EmbedBusy(5 * time.Millisecond) {
		t.Fatal("an old embed must not read as busy")
	}
	if r.EmbedBusy(10 * time.Second) {
		t.Fatal("activity from another router must not leak")
	}
}
