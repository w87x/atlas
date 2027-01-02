package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"atlas/internal/llm"
	"atlas/internal/memory"
	"atlas/internal/testutil"
)

// The pre-compaction flush harvests a task or subtask session's head into the raw memory bank
// before the summary replaces it: per-message rows the distillation loop digests like any other
// conversation. System provenance (earlier summaries, system notes) is the compaction's own
// bookkeeping and stays out; tool results ride as one brief line each; the task's id and the
// session's agent ride along for provenance and routing.
func TestFlushHeadHarvestsTaskSessions(t *testing.T) {
	d := testutil.DB(t)
	var evTyp string
	var ev map[string]any
	e := NewEngine(Deps{Memory: memory.New(d.Pool, nil, nil), Emit: func(typ string, data any) {
		evTyp = typ
		if m, ok := data.(map[string]any); ok {
			ev = m
		}
	}})
	ctx := context.Background()
	sess := &Session{Agent: AtlasName, Kind: "task", TaskID: 42}
	head := []Msg{
		{Message: llm.Message{Role: "user", Content: "task: fix the build"}, Provenance: "user"},
		{Message: llm.Message{Role: "assistant", Content: "Looking into it."}, Provenance: "agent"},
		{Message: llm.Message{Role: "tool", Name: "shell", Content: strings.Repeat("ok ", 300), ToolCallID: "c1"}},
		{Message: llm.Message{Role: "user", Content: "[Written by the assistant] an earlier summary"}, Provenance: "system"},
		{Message: llm.Message{Role: "assistant", Content: "Fixed: the Makefile target was missing."}, Provenance: "agent", Tainted: true},
	}
	e.flushHead(ctx, sess, head)

	rows, err := d.Pool.Query(ctx, `SELECT from_name,to_name,text,task_id,agent,tainted FROM memory_raw ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		from, to, text, agent string
		taskID                int64
		tainted               bool
	}
	var got []row
	for rows.Next() {
		var r row
		var tid *int64
		if err := rows.Scan(&r.from, &r.to, &r.text, &tid, &r.agent, &r.tainted); err != nil {
			t.Fatal(err)
		}
		if tid != nil {
			r.taskID = *tid
		}
		got = append(got, r)
	}
	rows.Close()

	if len(got) != 4 { // the system-provenance summary is skipped; everything else rides
		t.Fatalf("want 4 raw rows (the system message skipped), got %d: %+v", len(got), got)
	}
	if got[0].from != "user" || got[0].to != AtlasName || got[0].text != "task: fix the build" || got[0].taskID != 42 || got[0].agent != AtlasName || got[0].tainted {
		t.Fatalf("the task's opening message must ride as user→agent with the task's id: %+v", got[0])
	}
	if got[1].from != AtlasName || got[1].to != "user" || got[1].text != "Looking into it." {
		t.Fatalf("an assistant turn must ride as agent→user: %+v", got[1])
	}
	if !strings.HasPrefix(got[2].text, "tool shell result: ") || len([]rune(got[2].text)) > 400 {
		t.Fatalf("a tool result must ride as one brief line, got %d runes: %.60q", len([]rune(got[2].text)), got[2].text)
	}
	if got[3].text != "Fixed: the Makefile target was missing." || !got[3].tainted {
		t.Fatalf("the message's own taint must ride: %+v", got[3])
	}
	if evTyp != "memory.flush" || ev["n"] != 4 {
		t.Fatalf("want a memory.flush event carrying the count, got %q %+v", evTyp, ev)
	}
}

// The gate is the session kind — a chat harvests live through chatrun, so a chat compaction must
// not distil the same turns twice — and the cap keeps the harvest to the newest slice of the head.
func TestFlushHeadGatesChatAndCaps(t *testing.T) {
	d := testutil.DB(t)
	emitted := 0
	e := NewEngine(Deps{Memory: memory.New(d.Pool, nil, nil), Emit: func(string, any) { emitted++ }})
	ctx := context.Background()

	chat := &Session{Agent: AtlasName, Kind: "chat"}
	var chatHead []Msg
	for i := 0; i < 5; i++ {
		chatHead = append(chatHead, Msg{Message: llm.Message{Role: "user", Content: fmt.Sprintf("chat %d", i)}, Provenance: "user"})
	}
	e.flushHead(ctx, chat, chatHead)
	var n int
	_ = d.Pool.QueryRow(ctx, `SELECT count(*) FROM memory_raw`).Scan(&n)
	if n != 0 {
		t.Fatalf("a chat session harvests live — the flush must stay quiet, got %d rows", n)
	}
	if emitted != 0 {
		t.Fatal("a silent harvest must not raise the event")
	}

	sub := &Session{Agent: "Scout", Kind: "sub"}
	var subHead []Msg
	for i := 0; i < 130; i++ {
		subHead = append(subHead, Msg{Message: llm.Message{Role: "user", Content: fmt.Sprintf("m%d", i)}, Provenance: "user"})
	}
	e.flushHead(ctx, sub, subHead)
	_ = d.Pool.QueryRow(ctx, `SELECT count(*) FROM memory_raw`).Scan(&n)
	if n != 120 {
		t.Fatalf("want the newest 120 of the head, got %d rows", n)
	}
	var first, last, agent string
	var tid *int64
	_ = d.Pool.QueryRow(ctx, `SELECT text,agent,task_id FROM memory_raw ORDER BY id LIMIT 1`).Scan(&first, &agent, &tid)
	_ = d.Pool.QueryRow(ctx, `SELECT text FROM memory_raw ORDER BY id DESC LIMIT 1`).Scan(&last)
	if first != "m10" || last != "m129" {
		t.Fatalf("the cap must keep the newest slice: first %q, last %q", first, last)
	}
	if agent != "Scout" {
		t.Fatalf("rows must carry the session's agent: %q", agent)
	}
	if tid != nil {
		t.Fatalf("a subtask session has no task id to carry: %d", *tid)
	}
}
