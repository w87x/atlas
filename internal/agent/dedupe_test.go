package agent

import (
	"context"
	"testing"
	"time"

	"assistant/internal/testutil"
)

func userRows(t *testing.T, h *harness, text string) (n int) {
	t.Helper()
	_ = h.e.DB.QueryRow(context.Background(), `SELECT count(*) FROM chat_messages WHERE role='user' AND text=$1`, text).Scan(&n)
	return
}

func rawRows(t *testing.T, h *harness, text string) (n int) {
	t.Helper()
	_ = h.e.DB.QueryRow(context.Background(), `SELECT count(*) FROM memory_raw WHERE text=$1`, text).Scan(&n)
	return
}

func sessUserMsgs(t *testing.T, h *harness, key, text string) (n int) {
	t.Helper()
	sess, err := h.e.Sessions.Chat(context.Background(), "Atlas", key)
	if err != nil {
		t.Fatal(err)
	}
	ms, _ := h.e.Sessions.Messages(context.Background(), sess.ID)
	for _, m := range ms {
		if m.Role == "user" && m.Content == text {
			n++
		}
	}
	return
}

// A double delivery — a reconnect replay of chat.send, a double click — is ingested once: one row, one raw
// note for memory, one answer, one turn.
func TestUserMessageIngestsAnIdenticalDeliveryOnce(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.fake.Handler = func(map[string]any, int) testutil.Reply { return testutil.Reply{Content: "fine", DelayMS: 400} }
	for i := 0; i < 2; i++ {
		if err := h.e.UserMessage(ctx, UserMsg{Text: "water the basil, gently"}); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, 15*time.Second, func() bool { return !h.e.ChatBusy(ChatKey("web", "")) })
	if n := userRows(t, h, "water the basil, gently"); n != 1 {
		t.Fatalf("a replayed message must be logged once, got %d rows", n)
	}
	if n := rawRows(t, h, "water the basil, gently"); n != 1 {
		t.Fatalf("a replayed message must feed memory once, got %d raw rows", n)
	}
	var replies int
	_ = h.e.DB.QueryRow(ctx, `SELECT count(*) FROM chat_messages WHERE role='agent' AND text='fine'`).Scan(&replies)
	if replies != 1 {
		t.Fatalf("the run must answer once, got %d replies", replies)
	}
	_ = h.e.DB.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE input='water the basil, gently'`).Scan(&replies)
	if replies != 1 {
		t.Fatalf("a replay must not start a second turn, got %d tasks", replies)
	}
}

// While a turn is running, a replay steers nothing — the run already carries those words, whether they opened
// it or were steered into it — and a changed message still steers, exactly once.
func TestReplayedMessageDoesNotSteerTwice(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.fake.Handler = func(map[string]any, int) testutil.Reply { return testutil.Reply{Content: "ok", DelayMS: 700} }
	say := func(text string) {
		t.Helper()
		if err := h.e.UserMessage(ctx, UserMsg{Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	key := ChatKey("web", "")
	say("go slow, take the scenic road")
	waitFor(t, 10*time.Second, func() bool { return h.e.ChatBusy(key) })
	say("go slow, take the scenic road") // the replay, inside the running turn
	say("go fast instead")               // a real second message
	waitFor(t, 15*time.Second, func() bool { return !h.e.ChatBusy(key) })
	if n := sessUserMsgs(t, h, key, "go slow, take the scenic road"); n != 1 {
		t.Fatalf("the run must carry the opening input once; a folded replay would double it: %d", n)
	}
	if n := userRows(t, h, "go slow, take the scenic road"); n != 1 {
		t.Fatalf("the replay must not be logged, got %d rows", n)
	}
	if n := userRows(t, h, "go fast instead"); n != 1 {
		t.Fatalf("the changed message must be logged, got %d rows", n)
	}
	if n := sessUserMsgs(t, h, key, "go fast instead"); n != 1 {
		t.Fatalf("the changed message must steer the run exactly once, got %d", n)
	}
}

// Inside the window a changed text is never a replay: two rows, two raw notes, and a steer the run takes.
func TestChangedTextPassesTheWindow(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.fake.Handler = func(map[string]any, int) testutil.Reply { return testutil.Reply{Content: "ok", DelayMS: 600} }
	h.e.UserMessage(ctx, UserMsg{Text: "one ping only"})
	h.e.UserMessage(ctx, UserMsg{Text: "one ping only, and a bit louder"})
	key := ChatKey("web", "")
	waitFor(t, 15*time.Second, func() bool { return !h.e.ChatBusy(key) })
	for _, text := range []string{"one ping only", "one ping only, and a bit louder"} {
		if n := userRows(t, h, text); n != 1 {
			t.Fatalf("changed text %q must be ingested, got %d rows", text, n)
		}
		if n := rawRows(t, h, text); n != 1 {
			t.Fatalf("changed text %q must feed memory, got %d raw rows", text, n)
		}
	}
	if n := sessUserMsgs(t, h, key, "one ping only, and a bit louder"); n != 1 {
		t.Fatalf("the second message must steer the run exactly once, got %d", n)
	}
}

// The window is only a window: once past it, the same words in the same chat count as a new message.
func TestChatDedupeWindowExpires(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.fake.Handler = func(map[string]any, int) testutil.Reply { return testutil.Reply{Content: "ok"} }
	base := time.Now().Add(-2 * time.Hour) // a controllable clock, unrelated to wall time
	var offset time.Duration
	h.e.dedupe().now = func() time.Time { return base.Add(offset) }
	say := func() {
		t.Helper()
		if err := h.e.UserMessage(ctx, UserMsg{Text: "say hi again"}); err != nil {
			t.Fatal(err)
		}
	}
	say()
	waitFor(t, 10*time.Second, func() bool { return !h.e.ChatBusy(ChatKey("web", "")) })
	say() // still inside the window: silently nothing
	if n := userRows(t, h, "say hi again"); n != 1 {
		t.Fatalf("inside the window the repeat must be dropped, got %d rows", n)
	}
	offset += chatDedupeWindow + time.Second
	say() // past it: a genuine new message
	waitFor(t, 10*time.Second, func() bool { return !h.e.ChatBusy(ChatKey("web", "")) })
	if n := userRows(t, h, "say hi again"); n != 2 {
		t.Fatalf("after the window the same words must pass, got %d rows", n)
	}
}
