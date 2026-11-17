package agent

import (
	"context"
	"fmt"
)

// Greet posts Atlas's opening message when the web conversation is still empty, so the
// conversation starts with Atlas rather than an empty box.
func (e *Engine) Greet(ctx context.Context, text string) {
	var n int
	_ = e.DB.QueryRow(ctx, `SELECT count(*) FROM chat_messages WHERE channel='web' AND topic=''`).Scan(&n)
	if n > 0 {
		return
	}
	e.logChat(ctx, "agent", "Atlas", text, "web", "", 0)
	e.NoteToChat(ctx, "web", "Atlas", text)
}

// StopChat cancels the active Atlas turn of a conversation.
func (e *Engine) StopChat(key string) bool {
	e.mu.Lock()
	ar := e.chatRun[key]
	e.mu.Unlock()
	if ar == nil || ar.cancel == nil {
		return false
	}
	ar.cancel()
	go e.cancelDescendants(ar.Info.TaskID) // anything still running under this turn stops with it
	return true
}

func (e *Engine) ChatBusy(key string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.chatRun[key] != nil
}

// ClearChat wipes a conversation's agent context (chat log is kept unless purge).
func (e *Engine) ClearChat(ctx context.Context, channel, topic string, purge bool) error {
	key := ChatKey(channel, topic)
	e.StopChat(key)
	if e.DB != nil {
		_, _ = e.DB.Exec(ctx, `DELETE FROM chat_background_results WHERE channel=$1 AND topic=$2`, channel, topic)
	}
	sess, err := e.Sessions.Chat(ctx, "Atlas", key)
	if err != nil {
		return err
	}
	if err := e.Sessions.Clear(ctx, sess.ID); err != nil {
		return err
	}
	_ = e.Sessions.SetScratch(ctx, sess.ID, "")
	if purge {
		_, err = e.DB.Exec(ctx, `DELETE FROM chat_messages WHERE channel=$1 AND topic=$2`, channel, topic)
	}
	e.Emit("chat.cleared", map[string]any{"channel": channel, "topic": topic})
	return err
}

// CompactChat compacts a chat session on demand.
func (e *Engine) CompactChat(ctx context.Context, channel, topic string) error {
	atlas := e.profile(ctx)
	sess, err := e.Sessions.Chat(ctx, atlas.Name, ChatKey(channel, topic))
	if err != nil {
		return err
	}
	return e.CompactNow(ctx, sess, atlas)
}

// NoteToChat appends an assistant note to a chat session so later user replies have context
// (e.g. an agent dropped a message into a Telegram topic).
func (e *Engine) NoteToChat(ctx context.Context, key, agent, text string) {
	sess, err := e.Sessions.Chat(ctx, "Atlas", key)
	if err != nil {
		return
	}
	_, _ = e.Sessions.Append(ctx, sess.ID, Msg{Message: llmMsg("assistant", fmt.Sprintf("[message from %s to the user] %s", agent, text)), Provenance: "agent"})
}
