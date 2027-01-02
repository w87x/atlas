package agent

import (
	"context"
	"testing"

	"atlas/internal/llm"
)

// A batch's results are one transaction: all durable or none, so a dead run leaves every call of
// the batch unanswered rather than half-answered.
func TestAppendBatchPersistsAsOneUnit(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	sess, err := h.e.Sessions.Create(ctx, AtlasName, "task", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	ms := []Msg{
		{Message: llm.Message{Role: "tool", Content: "one", ToolCallID: "a", Name: "web_fetch"}, Provenance: "tool"},
		{Message: llm.Message{Role: "tool", Content: "two", ToolCallID: "b", Name: "web_fetch"}, Provenance: "tool"},
		{Message: llm.Message{Role: "tool", Content: "three", ToolCallID: "c", Name: "web_fetch"}, Provenance: "tool"},
	}
	ids, err := h.e.Sessions.AppendBatch(ctx, sess.ID, ms)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 3 || ids[0] <= 0 || ids[1] <= ids[0] || ids[2] <= ids[1] {
		t.Fatalf("batch ids: %v", ids)
	}
	got, err := h.e.Sessions.Messages(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("persisted %d of 3", len(got))
	}
	for i, m := range got {
		if m.Content != ms[i].Content || m.ToolCallID != ms[i].ToolCallID || m.Name != ms[i].Name {
			t.Fatalf("message %d round-tripped wrong: %+v", i, m)
		}
	}
	// an unknown session is an error, not a silent drop: the FK violation fails the whole tx
	if _, err := h.e.Sessions.AppendBatch(ctx, 999_999, ms); err == nil {
		t.Fatal("append to an unknown session must fail")
	}
	// an empty batch is a no-op
	if out, err := h.e.Sessions.AppendBatch(ctx, sess.ID, nil); err != nil || out != nil {
		t.Fatalf("empty batch: %v %v", out, err)
	}
}
