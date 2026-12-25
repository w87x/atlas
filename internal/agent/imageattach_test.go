package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"atlas/internal/llm"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// A tool that queues a picture for the model (an image_zoom crop) cannot deliver it on its own
// tool result: OpenAI-style servers reject image parts on tool-role messages. The runner must
// append a user-role note carrying the picture instead, right after the tool batch, so the next
// model turn sees the results and the crop together — the same channel an upload arrives on.

// TestAttachedImageRidesAUserNote drives a full task turn whose only tool call queues a picture,
// and asserts the note that carries it: user role, system provenance, the artifact id attached.
func TestAttachedImageRidesAUserNote(t *testing.T) {
	h := newHarness(t)
	h.e.Tools.Register(&tools.Tool{Name: "test_zoom", Description: "crop a picture", Base: true, Risk: tools.RiskRead,
		Params: tools.Obj("id", tools.Int("id", "the picture")),
		Run: func(_ context.Context, env *tools.Env, _ json.RawMessage) (string, error) {
			if env.AttachImage == nil {
				return "Error: no attach hook in this context.", nil
			}
			env.AttachImage(7)
			return "[image:7] crop of [image:3] saved and attached below.", nil
		}})
	h.fake.Handler = func(_ map[string]any, call int) testutil.Reply {
		if call == 0 {
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c0", Name: "test_zoom", Arguments: `{"id":3}`}}}
		}
		return testutil.Reply{Content: "I read the crop."}
	}
	_, ms := runOneTask(t, h, "zoom into the picture")
	var note *Msg
	for i := range ms {
		if ms[i].Provenance == "system" && strings.Contains(ms[i].Content, "picture") {
			note = &ms[i]
		}
	}
	if note == nil {
		t.Fatal("no system note carrying the crop was appended")
	}
	if note.Role != "user" {
		t.Fatalf("the crop must ride a user-role message (image parts are rejected on other roles), got %q", note.Role)
	}
	if len(note.ImageIDs) != 1 || note.ImageIDs[0] != 7 {
		t.Fatalf("the note must carry the queued artifact id 7, got %v", note.ImageIDs)
	}
}

// TestScriptCallGetsNoAttachHook pins the other half of the contract: a script-internal tool call
// has no model turn to show a picture to, so it must not even see the hook — its result lands in
// the goja VM, never in model context.
func TestScriptCallGetsNoAttachHook(t *testing.T) {
	reg := tools.NewRegistry(nil)
	hooked := 0
	reg.Register(&tools.Tool{Name: "zoom_stub", Description: "stub", Category: "t", Risk: tools.RiskRead,
		Run: func(_ context.Context, env *tools.Env, _ json.RawMessage) (string, error) {
			if env.AttachImage == nil {
				return "no hook", nil
			}
			hooked++
			env.AttachImage(42)
			return "hooked", nil
		}})
	e := NewEngine(Deps{Tools: reg})
	res := e.execOne(context.Background(), &activeRun{}, &tools.Env{Agent: AtlasName}, llm.ToolCall{Name: "zoom_stub", Arguments: "{}"}, false, &loopGuard{}, false)
	if hooked != 1 || len(res.attach) != 1 || res.attach[0] != 42 {
		t.Fatalf("a model-made call must see the hook and land the id in res.attach: hooked=%d attach=%v", hooked, res.attach)
	}
	res = e.execOne(context.Background(), &activeRun{}, &tools.Env{Agent: AtlasName}, llm.ToolCall{Name: "zoom_stub", Arguments: "{}"}, false, &loopGuard{}, true)
	if hooked != 1 || res.attach != nil {
		t.Fatalf("a script-made call must get no hook and no attach: hooked=%d attach=%v", hooked, res.attach)
	}
}
