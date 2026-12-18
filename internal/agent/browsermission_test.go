package agent

// Browser mission tests. The mission loop drives the registered browser tools, so the rig wires
// FAKE browser tools under the real names (the real ones need Chrome, which no test machine has);
// the one fake LLM plays the picker through scripted action replies. What is under test is the
// loop itself: the distillation contract, the tab forwarding, the failure budget, the bounds and
// the honest endings.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// fakeBrowser stands in for the four browser tools the mission drives: it records every inner
// call and answers from a script, so a test sees exactly what the loop did and with which args.
type fakeBrowser struct {
	mu    sync.Mutex
	calls []string
	reply func(name string, args map[string]any) (string, error)
}

func (f *fakeBrowser) record(line string) {
	f.mu.Lock()
	f.calls = append(f.calls, line)
	f.mu.Unlock()
}

func (f *fakeBrowser) snapshotReply() func(string, map[string]any) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reply
}

func (f *fakeBrowser) register(reg *tools.Registry) {
	for _, n := range []string{"browser_open", "browser_click", "browser_type", "browser_snapshot"} {
		name := n
		reg.Register(&tools.Tool{
			Name: name, Category: "browser", Risk: tools.RiskRead,
			Run: func(_ context.Context, _ *tools.Env, raw json.RawMessage) (string, error) {
				f.record(name + " " + string(raw))
				var args map[string]any
				_ = json.Unmarshal(raw, &args)
				if reply := f.snapshotReply(); reply != nil {
					return reply(name, args)
				}
				return "URL: about:blank\nTitle: Blank\n\n--- page text ---\nno page yet\n\n--- interactive elements (use ref) ---\n[1] a \"a link\"\n", nil
			},
		})
	}
}

// missionRig is an engine plus fakes, configured per test through the fields.
type missionRig struct {
	e    *Engine
	fb   *fakeBrowser
	fake *testutil.FakeLLM

	mu       sync.Mutex
	actions  []string // scripted picker replies, in order
	looper   string   // reply when the script runs out (empty: the chooser call fails)
	pickCall int
	sawAsk   []string // user prompts the picker received
}

func newMissionRig(t *testing.T, actions ...string) *missionRig {
	t.Helper()
	h := newHarness(t) // engine + registry with the agent tools (the mission among them) + fake model
	r := &missionRig{e: h.e, fb: &fakeBrowser{}, fake: h.fake, actions: actions}
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		sys := ""
		if ms, ok := req["messages"].([]any); ok && len(ms) > 0 {
			sys, _ = ms[0].(map[string]any)["content"].(string)
		}
		if !strings.Contains(sys, "browser worker") {
			return testutil.Reply{Content: "SEARCH"} // anything else: another part of the stack
		}
		user := ""
		if ms, ok := req["messages"].([]any); ok && len(ms) > 1 {
			user, _ = ms[1].(map[string]any)["content"].(string)
		}
		r.mu.Lock()
		r.sawAsk = append(r.sawAsk, user)
		i := r.pickCall
		r.pickCall++
		looper := r.looper
		r.mu.Unlock()
		if i < len(r.actions) {
			return testutil.Reply{Content: r.actions[i]}
		}
		if looper != "" {
			return testutil.Reply{Content: looper}
		}
		return testutil.Reply{Status: 500} // the chooser itself fails
	}
	r.fb.register(h.e.Tools)
	return r
}

// call runs the mission tool the way the runner would.
func (r *missionRig) call(t *testing.T, args string) (string, error) {
	t.Helper()
	tt, ok := r.e.Tools.Get("browser_mission")
	if !ok {
		t.Fatal("browser_mission tool not registered")
	}
	return tt.Run(context.Background(), &tools.Env{Agent: "Atlas", TaskID: 5}, []byte(args))
}

// The happy road: open, type, click, done — the caller gets the finding and the ledger, the tab
// the caller named is the tab every inner call used, and the page snapshots the loop read stay
// out of the result (and so out of the context of the caller).
func TestBrowserMissionDistillsAFlow(t *testing.T) {
	r := newMissionRig(t,
		`{"action":"open","url":"https://shop.test/catalog"}`,
		`{"action":"type","ref":3,"text":"mug","submit":true}`,
		`{"action":"click","ref":7}`,
		`{"action":"done","answer":"the mug costs 12.50"}`,
	)
	catalog := "URL: https://shop.test/catalog\nTitle: Catalog\n\n--- page text ---\nA shop.\n\n--- interactive elements (use ref) ---\n[3] input \"search\"\n[7] a \"mug page\"\n"
	results := "URL: https://shop.test/search\nTitle: Results\n\n--- page text ---\nResults for mug.\n\n--- interactive elements (use ref) ---\n[7] a \"mug page\"\n"
	detail := "URL: https://shop.test/mug\nTitle: Mug\n\n--- page text ---\nCopper mug, 12.50.\n\n--- interactive elements (use ref) ---\n"
	r.fb.mu.Lock()
	r.fb.reply = func(name string, _ map[string]any) (string, error) {
		switch name {
		case "browser_open":
			return catalog, nil
		case "browser_type":
			return results, nil
		case "browser_click":
			return detail, nil
		}
		return "URL: about:blank\n", nil
	}
	r.fb.mu.Unlock()

	out, err := r.call(t, `{"mission":"find the price of the mug","tab":"notes"}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Status: done",
		"the mug costs 12.50",
		"- open https://shop.test/catalog → ok",
		"- type 3 mug → ok",
		"- click 7 → ok",
		"Final page: https://shop.test/mug",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("result missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "page text") {
		t.Error("the snapshots the loop read must not leak into the result")
	}
	for _, c := range r.fb.calls {
		if !strings.Contains(c, `"tab":"notes"`) {
			t.Errorf("an inner call left the tab the caller named: %s", c)
		}
	}
	r.mu.Lock()
	picks, asks := r.pickCall, r.sawAsk
	r.mu.Unlock()
	if picks != 4 {
		t.Fatalf("the picker must run exactly four times, got %d", picks)
	}
	if len(asks) == 0 || !strings.Contains(asks[0], "MISSION: find the price of the mug") || !strings.Contains(asks[0], "CURRENT PAGE") {
		t.Error("the picker prompt must carry the mission and the current page")
	}
	tt, _ := r.e.Tools.Get("browser_mission")
	if !tt.Untrusted {
		t.Error("the mission finding originates in web pages: the tool must be Untrusted")
	}
}

// A dead browser is a blocked mission, not an endless error loop: the failure budget ends it and
// the result names the wall — the same honesty the rig sees with no Chrome installed.
func TestBrowserMissionGivesUpAfterRepeatedFailures(t *testing.T) {
	r := newMissionRig(t,
		`{"action":"click","ref":1}`,
		`{"action":"click","ref":1}`,
	)
	r.fb.mu.Lock()
	r.fb.reply = func(string, map[string]any) (string, error) {
		return "", errors.New("could not start the browser: no Chrome/Chromium installation found")
	}
	r.fb.mu.Unlock()

	out, err := r.call(t, `{"mission":"open the shop and find the mug"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Status: blocked") || !strings.Contains(out, "could not start the browser") {
		t.Fatalf("a dead browser must surface honestly, got:\n%s", out)
	}
	// the initial look plus two clicks failed: the budget (3 consecutive) ends the mission
	if len(r.fb.calls) != 3 {
		t.Errorf("the browser must be called exactly %d times, got %d", missionFailBudget, len(r.fb.calls))
	}
	r.mu.Lock()
	picks := r.pickCall
	r.mu.Unlock()
	if picks != 2 {
		t.Errorf("the picker must run twice before the budget ends the mission, got %d", picks)
	}
}

// A picker that never says done cannot loop forever: the step bound ends the mission with the
// honest incomplete status and a capped result.
func TestBrowserMissionStaysBounded(t *testing.T) {
	r := newMissionRig(t)
	r.mu.Lock()
	r.looper = `{"action":"click","ref":1}`
	r.mu.Unlock()

	out, err := r.call(t, `{"mission":"keep clicking forever"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Status: incomplete") {
		t.Fatalf("an endless mission must end at the bound, got:\n%s", strings.Split(out, "\n")[1])
	}
	if n := strings.Count(out, " → ok"); n != missionMaxSteps+1 {
		t.Errorf("the ledger must show exactly the bound (%d ok lines), got %d", missionMaxSteps+1, n)
	}
	if rr := []rune(out); len(rr) > missionResultCap {
		t.Errorf("the result must stay capped at %d runes, got %d", missionResultCap, len(rr))
	}
}

// Without the browser tools the mission must refuse honestly, not crawl by another route.
func TestBrowserMissionNeedsTheBrowserTools(t *testing.T) {
	h := newHarness(t) // the agent tools only — no browser tools in this registry
	tt, ok := h.e.Tools.Get("browser_mission")
	if !ok {
		t.Fatal("browser_mission tool not registered")
	}
	_, err := tt.Run(context.Background(), &tools.Env{Agent: "Atlas"}, []byte(`{"mission":"open example.com"}`))
	if err == nil || !strings.Contains(err.Error(), "needs the browser tools") {
		t.Fatalf("a mission without the browser tools must fail honestly, got: %v", err)
	}
}

// A huge page must not blow up the picker prompt: the page text is cut in place while the
// interactive elements — the part the picker acts on — survive whole.
func TestBrowserMissionCapsTheSnapshotForThePicker(t *testing.T) {
	r := newMissionRig(t, `{"action":"done","answer":"read it"}`)
	big := "URL: https://shop.test/big\nTitle: Big\n\n--- page text ---\n" +
		strings.Repeat("filler text ", 6000) +
		"\n\n--- interactive elements (use ref) ---\n[12] a \"deep link\"\n"
	r.fb.mu.Lock()
	r.fb.reply = func(string, map[string]any) (string, error) { return big, nil }
	r.fb.mu.Unlock()

	out, err := r.call(t, `{"mission":"read the big page"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Status: done") || !strings.Contains(out, "read it") {
		t.Fatalf("the mission must complete on a huge page, got:\n%s", out)
	}
	r.mu.Lock()
	asks := r.sawAsk
	r.mu.Unlock()
	if len(asks) == 0 {
		t.Fatal("the picker was never asked")
	}
	if n := len([]rune(asks[0])); n > missionObsCap+600 {
		t.Errorf("the picker prompt must stay near the observation cap, got %d runes", n)
	}
	if !strings.Contains(asks[0], "page text cut") || !strings.Contains(asks[0], `[12] a "deep link"`) {
		t.Error("the cut must land in the page text; the elements tail must survive whole")
	}
}

// A broken chooser (the fast model down) is a failed step, not a crash: the budget of failures
// ends the mission and only the initial look ever reached the browser.
func TestBrowserMissionReportsWhenTheChooserFails(t *testing.T) {
	r := newMissionRig(t) // no script, no looper: every picker call fails with HTTP 500
	out, err := r.call(t, `{"mission":"do anything"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Status: blocked") || !strings.Contains(out, "choose step 1 → failed") {
		t.Fatalf("a broken chooser must surface honestly, got:\n%s", out)
	}
	if len(r.fb.calls) != 1 {
		t.Errorf("only the initial look may reach the browser, got %d calls", len(r.fb.calls))
	}
}
