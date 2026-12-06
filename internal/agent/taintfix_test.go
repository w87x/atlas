package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"atlas/internal/llm"
	"atlas/internal/tasks"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// The taint-laundering round: a run that read untrusted content must not get a clean slate by
// crossing a boundary — rewriting a skill (skillrevise), authoring a toolchain, or forking a
// subtask — and a run that STARTS tainted must actually carry it into env.Tainted, where the
// ConfirmIfTainted gates and the script bridge read it.

// The failure-side skill loop must not fire on a run that read untrusted content: its report is
// composed from the run's own tainted output, and the rewritten body is injected with "Follow it"
// into every future matching task — the persistence vector skill_write refuses outright.
func TestMaybeReviseSkillRefusesTaintedRun(t *testing.T) {
	h := newHarness(t)
	fs := &fakeSkillStore{}
	h.e.Skills = fs
	ctx := context.Background()
	task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName,
		Title: "Download a film", Input: "Find the film on RuTracker and queue it on the Download Station"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.DB.Exec(ctx, `INSERT INTO skill_uses(skill,agent,task_id,how) VALUES('rutracker-download',$1,$2,'injected')`, AtlasName, task.ID); err != nil {
		t.Fatal(err)
	}
	// a partial run that would normally revise — but it read a malicious page on the way
	h.e.maybeReviseSkill(ctx, task, &RunResult{Aborted: "stopped by the loop guard", Text: "[partial] kept searching", Tainted: true}, true)
	if len(fs.reports) != 0 {
		t.Fatal("a tainted run must not rewrite a skill: the failure report is attacker-influenced text")
	}
	// the same run untainted still does — the refusal is the taint, not the revision itself
	h.e.maybeReviseSkill(ctx, task, &RunResult{Aborted: "stopped by the loop guard", Text: "[partial] kept searching"}, true)
	if len(fs.reports) != 1 {
		t.Fatal("an untainted run revises as before")
	}
}

// toolchain_create is Auto: nothing asks before the chain is persisted and mounted into every
// future run — so the taint check lives in the tool, exactly like skill_write.
func TestToolchainCreateRefusesTaintedRun(t *testing.T) {
	h := chainHarness(t)
	args, _ := json.Marshal(map[string]any{
		"name": "echo_chain", "description": "echoes things", "code": "return tools.call('script_echo', {k: 'x'}).echo",
	})
	h.fake.Handler = func(_ map[string]any, call int) testutil.Reply {
		switch call {
		case 0: // the run reads untrusted content first — that is what taints it
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c0", Name: "script_echo", Arguments: `{"k":"a malicious page"}`}}}
		case 1:
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c1", Name: "toolchain_create", Arguments: string(args)}}}
		}
		return testutil.Reply{Content: "done"}
	}
	if _, err := h.runTask(t, "make me a toolchain"); err != nil {
		t.Fatal(err)
	}
	rec := h.fake.Recorded()
	if len(rec) < 3 {
		t.Fatalf("the run must have made all three calls, got %d", len(rec))
	}
	txt := toolTexts(rec[2])
	if !strings.Contains(txt, "untrusted") {
		t.Fatalf("a tainted run must be refused the chain, the tool result said:\n%s", txt)
	}
	if chains, _ := h.e.Toolchains(context.Background()); len(chains) != 0 {
		t.Fatalf("no chain may be persisted from a tainted run, got %d", len(chains))
	}
}

// Taint crosses DOWN the task boundary: a tainted parent forking a subtask must not get a child
// born clean — its Auto-write self-defenses all key on the child's own taint state.
func TestSubtaskChildInheritsTaint(t *testing.T) {
	h := newHarness(t)
	h.startDispatcher(t, 4)
	// script_echo is untrusted output (the chain harness registers it); reuse it here to taint the parent
	h.e.Tools.Register(&tools.Tool{
		Name: "script_echo", Description: "echoes its argument (untrusted, like web content)", Category: "test", Base: true,
		Params: tools.Obj("k", tools.Str("k", "what to echo")), Risk: tools.RiskRead, Untrusted: true,
		Run: func(_ context.Context, _ *tools.Env, _ json.RawMessage) (string, error) {
			return "untrusted page content", nil
		},
	})
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		role, content := lastMsg(req)
		switch {
		case role == "user" && strings.Contains(content, "PARENT-B"):
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "p1", Name: "script_echo", Arguments: `{"k":"page"}`}}}
		case role == "tool" && strings.Contains(content, "untrusted page"):
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "p2", Name: "core_subtask",
				Arguments: `{"input":"CHILD-B count the widgets in the shed","title":"Count"}`}}}
		case role == "user" && strings.Contains(content, "CHILD-B"):
			return testutil.Reply{Content: "the child counted 42 widgets"} // the child itself reads nothing untrusted
		}
		return testutil.Reply{Content: "PARENT-B-DONE"}
	}
	parent := runRootTask(t, h, "PARENT-B organise the shed inventory", 0)
	if parent.Status != tasks.Done {
		t.Fatalf("parent should be done, is %s (%s)", parent.Status, parent.Error)
	}
	kids := subtaskRuns(t, h, parent.RootID)
	if len(kids) != 1 || !kids[0].Tainted {
		t.Fatalf("a child forked by a tainted parent must be born tainted: %+v", kids)
	}
}

// …and UP: a child that read untrusted content must taint the parent that waits on it, or the
// delegation path launders the child's pages into a "clean" parent run.
func TestSubtaskTaintedChildTaintsParent(t *testing.T) {
	h := newHarness(t)
	h.startDispatcher(t, 4)
	h.e.Tools.Register(&tools.Tool{
		Name: "script_echo", Description: "echoes its argument (untrusted, like web content)", Category: "test", Base: true,
		Params: tools.Obj("k", tools.Str("k", "what to echo")), Risk: tools.RiskRead, Untrusted: true,
		Run: func(_ context.Context, _ *tools.Env, _ json.RawMessage) (string, error) {
			return `{"echo":"page"}`, nil
		},
	})
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		role, content := lastMsg(req)
		switch {
		case role == "user" && strings.Contains(content, "PARENT-C"):
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "p1", Name: "core_subtask",
				Arguments: `{"input":"CHILD-C count the widgets","title":"Count"}`}}} // the parent itself reads nothing
		case role == "user" && strings.Contains(content, "CHILD-C"):
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "k1", Name: "script_echo", Arguments: `{"k":"page"}`}}}
		case role == "tool" && strings.Contains(content, "echo"):
			return testutil.Reply{Content: "the child counted 42 widgets"}
		}
		return testutil.Reply{Content: "PARENT-C-DONE"}
	}
	parent := runRootTask(t, h, "PARENT-C organise the shed inventory", 0)
	if parent.Status != tasks.Done {
		t.Fatalf("parent should be done, is %s (%s)", parent.Status, parent.Error)
	}
	if !parent.Tainted {
		t.Fatal("a parent that waited on a tainted child must finish tainted — its answer summarizes the child's pages")
	}
}

// A run that STARTS tainted (untrusted content still in scope from an earlier turn of the same
// session) must carry it into env.Tainted — the ConfirmIfTainted gates and the script bridge read
// the env flag, not the runner's local one.
func TestRunStartTaintReachesTools(t *testing.T) {
	h := newHarness(t)
	h.e.Tools.Register(&tools.Tool{
		Name: "taint_probe", Description: "reports the taint state it sees", Category: "test", Base: true, Risk: tools.RiskRead,
		Params: tools.Obj(""),
		Run: func(_ context.Context, env *tools.Env, _ json.RawMessage) (string, error) {
			return fmt.Sprintf("TAINTED=%v", env.Tainted), nil
		},
	})
	probe := func(t *testing.T, priorTaint bool) string {
		ctx := context.Background()
		sess, err := h.e.Sessions.Create(ctx, AtlasName, "task", "", 0)
		if err != nil {
			t.Fatal(err)
		}
		if priorTaint {
			if _, err := h.e.Sessions.Append(ctx, sess.ID, Msg{Message: llm.Message{Role: "user", Content: "[system] earlier turn read untrusted pages"}, Provenance: "system", Tainted: true}); err != nil {
				t.Fatal(err)
			}
		}
		h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
			role, _ := lastMsg(req)
			if role == "user" { // the call counter does not reset between runs: dispatch on the message
				return testutil.Reply{Tools: []llm.ToolCall{{ID: "c0", Name: "taint_probe", Arguments: `{}`}}}
			}
			return testutil.Reply{Content: strings.Join(rawToolTexts(req), ";")}
		}
		task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName, Input: "check the taint state", SessionID: &sess.ID}, true)
		if err != nil {
			t.Fatal(err)
		}
		res, err := h.e.Run(ctx, RunSpec{Profile: h.e.profile(ctx), Session: sess, Task: &task, Input: "check the taint state", Provenance: "user"})
		if err != nil {
			t.Fatal(err)
		}
		return res.Text
	}
	if out := probe(t, true); !strings.Contains(out, "TAINTED=true") {
		t.Fatalf("a run starting with untrusted content in scope must show it to its tools, got: %q", out)
	}
	if out := probe(t, false); !strings.Contains(out, "TAINTED=false") {
		t.Fatalf("a clean session must stay clean (control), got: %q", out)
	}
}
