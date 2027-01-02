package telegram

import (
	"context"
	"testing"
)

func TestSimCall(t *testing.T) {
	b := &Bot{}
	ctx := context.Background()

	// getMe answers with the simulated identity.
	var me struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
	}
	if err := b.simCall(ctx, "getMe", nil, &me); err != nil {
		t.Fatal(err)
	}
	if me.Username != "atlas_sim" || me.ID != 424242 {
		t.Fatalf("getMe = %+v", me)
	}

	// Sends answer with incrementing message ids.
	var msg struct {
		MessageID int64 `json:"message_id"`
	}
	for want := int64(1); want <= 2; want++ {
		if err := b.simCall(ctx, "sendMessage", nil, &msg); err != nil {
			t.Fatal(err)
		}
		if msg.MessageID != want {
			t.Fatalf("message_id = %d, want %d", msg.MessageID, want)
		}
	}

	// An unmodelled call answers nothing rather than failing loudly.
	var any map[string]any
	if err := b.simCall(ctx, "getChatMember", nil, &any); err != nil {
		t.Fatal(err)
	}
}
