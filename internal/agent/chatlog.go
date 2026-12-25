package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"atlas/internal/memory"
	"atlas/internal/textutil"
)

// ── chat ───────────────────────────────────────────────────────────────────

// RememberedFact is one durable memory fact that shaped an agent reply: the turn's auto-recall pack
// carried it into the model's context (see (*Engine).recall). Text plus the bank it lives in — the rest
// of a memory.Fact (ids, scores, flags) is prompt-side detail the chat has no use for.
type RememberedFact struct {
	Text string `json:"text"`
	Bank string `json:"bank"`
}

type ChatMsg struct {
	ID     int64   `json:"id"`
	Role   string  `json:"role"`
	Agent  string  `json:"agent"`
	Text   string  `json:"text"`
	Images []int64 `json:"images"` // artifact ids of attached pictures
	// Steered marks a user message sent while an agent was already working: it steers the running turn.
	Steered bool `json:"steered,omitempty"`
	// Interim marks an agent progress note posted between tool calls: rendered dimmed, it keeps the
	// run's live narration in the dialog after the thinking tile is gone.
	Interim bool `json:"interim,omitempty"`
	// Remembered carries the durable facts that shaped this agent reply — the post-budget set of the
	// turn's auto-recall pack (see (*Engine).recall), i.e. exactly what the model was actually given.
	// The UI renders it as a dimmed, collapsed "remembered" footer, so recall is visible and wrong or
	// creepy recall has a surface to be caught on. Nil on every other message.
	Remembered []RememberedFact `json:"remembered,omitempty"`
	// Tainted marks a reply written while untrusted content was in scope. The chat log is what
	// the merge path reads back to write the merged-chat note, so the taint must survive the
	// round trip: without it the note summarizing a poisoned chat reads as the user speaking
	// (see summaryAttribution in compact.go for why that is the laundering shape).
	Tainted bool `json:"tainted,omitempty"`
	// MovedFrom is the chat a message came from when chats were merged (MovedTitle its title).
	MovedFrom  string    `json:"moved_from,omitempty"`
	MovedTitle string    `json:"moved_title,omitempty"`
	Channel    string    `json:"channel"`
	Topic      string    `json:"topic"`
	TaskID     *int64    `json:"task_id,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

func (e *Engine) logChat(ctx context.Context, role, agent, text, channel, topic string, taskID int64) ChatMsg {
	return e.logChatImages(ctx, role, agent, text, channel, topic, taskID, nil)
}

// logChatImages writes a user row (a user message with its uploads): the user's own words
// always begin a turn of their own, so the row is never tainted — only agent replies carry
// the run's taint (see logChatRemembered).
func (e *Engine) logChatImages(ctx context.Context, role, agent, text, channel, topic string, taskID int64, images []int64) ChatMsg {
	return e.logChatFull(ctx, role, agent, text, channel, topic, taskID, images, false, false, nil, false)
}

// logChatRemembered logs an agent reply with its "what I remembered" footer — the only kind of message
// that carries one (see chatrun.go's final-answer branch). The reply is also the one chat-log row that
// learns the run's taint: it is what the merge path later reads to attribute the merged-chat note.
func (e *Engine) logChatRemembered(ctx context.Context, role, agent, text, channel, topic string, taskID int64, remembered []RememberedFact, tainted bool) ChatMsg {
	return e.logChatFull(ctx, role, agent, text, channel, topic, taskID, nil, false, false, remembered, tainted)
}

func (e *Engine) logChatFull(ctx context.Context, role, agent, text, channel, topic string, taskID int64, images []int64, steered, interim bool, remembered []RememberedFact, tainted bool) ChatMsg {
	m := ChatMsg{Role: role, Agent: agent, Text: text, Channel: channel, Topic: topic, Images: imgs(images), Steered: steered, Interim: interim, Remembered: remembered, Tainted: tainted}
	var tid *int64
	if taskID != 0 {
		tid = &taskID
		m.TaskID = tid
	}
	// the footer rides as jsonb (like tasks' ctx_breakdown and memory_ops' payload): display-only data
	// the chat never queries by, so a column per future field would be pure migration churn. '[]' keeps
	// non-footer messages uniform rather than NULL-special, and old rows pick it up from the default.
	rec := []byte("[]")
	if len(remembered) > 0 {
		if raw, err := json.Marshal(remembered); err == nil {
			rec = raw
		}
	}
	_ = e.DB.QueryRow(ctx, `INSERT INTO chat_messages(role,agent,text,channel,topic,task_id,images,steered,interim,remembered,tainted) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) RETURNING id,created_at`,
		role, agent, textutil.Clean(text), channel, topic, tid, m.Images, steered, interim, rec, tainted).Scan(&m.ID, &m.CreatedAt)
	e.Emit("chat.message", m)
	return m
}

// rememberedOf projects the recall pack's surviving facts onto the footer's wire shape: the pack holds
// full memory.Fact values for the prompt's benefit, while the footer needs only what a reader weighs a
// recalled fact by — the sentence and where it lives.
func rememberedOf(facts []memory.Fact) []RememberedFact {
	if len(facts) == 0 {
		return nil
	}
	out := make([]RememberedFact, len(facts))
	for i, f := range facts {
		out[i] = RememberedFact{Text: f.Text, Bank: f.Bank}
	}
	return out
}

// ChatHistory returns the latest messages of a channel/topic in chronological order.
func (e *Engine) ChatHistory(ctx context.Context, channel, topic string, limit int) ([]ChatMsg, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := e.DB.Query(ctx, `SELECT x.id,x.role,x.agent,x.text,x.channel,x.topic,x.task_id,x.created_at,x.images,x.steered,x.interim,x.moved_from,x.remembered,x.tainted,CASE WHEN x.moved_from='' THEN '' ELSE COALESCE(NULLIF(c.title,''),'a merged chat') END FROM
		(SELECT * FROM chat_messages WHERE channel=$1 AND topic=$2 ORDER BY id DESC LIMIT $3) x LEFT JOIN chats c ON c.topic=x.moved_from AND x.moved_from<>'' ORDER BY x.id`, channel, topic, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChatMsg
	for rows.Next() {
		var m ChatMsg
		var rec []byte
		if err := rows.Scan(&m.ID, &m.Role, &m.Agent, &m.Text, &m.Channel, &m.Topic, &m.TaskID, &m.CreatedAt, &m.Images, &m.Steered, &m.Interim, &m.MovedFrom, &rec, &m.Tainted, &m.MovedTitle); err != nil {
			return nil, err
		}
		if len(rec) > 2 { // '[]' is the empty footer; anything longer is the facts
			_ = json.Unmarshal(rec, &m.Remembered)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func ChatKey(channel, topic string) string {
	switch {
	case channel == "telegram" && topic != "":
		return "tg:topic:" + topic
	case channel == "telegram":
		return "tg:dm"
	case topic != "":
		return "web:" + topic // one of the user's several web chats (see chats.go)
	}
	return "web"
}

// Upload is a picture that came with a user message.
type Upload struct {
	Name string `json:"name"`
	MIME string `json:"mime"`
	Data []byte `json:"data"` // base64 on the wire
}

// Limits for pictures attached to one message.
const (
	MaxUploads     = 4
	MaxUploadBytes = 6 << 20 // 4 × 6 MB as base64 stays under the socket limit
)

// checkUploads validates pictures by content (not by the claimed type) and returns their real MIME types.
func checkUploads(us []Upload) ([]string, error) {
	if len(us) > MaxUploads {
		return nil, fmt.Errorf("at most %d images per message", MaxUploads)
	}
	mimes := make([]string, len(us))
	for i, u := range us {
		if len(u.Data) == 0 || len(u.Data) > MaxUploadBytes {
			return nil, fmt.Errorf("image %d: empty or larger than %d MB", i+1, MaxUploadBytes>>20)
		}
		switch m := http.DetectContentType(u.Data); m {
		case "image/jpeg", "image/png", "image/gif", "image/webp":
			mimes[i] = m
		default:
			return nil, fmt.Errorf("image %d: %s is not a supported picture (JPEG, PNG, GIF or WebP)", i+1, m)
		}
	}
	return mimes, nil
}

type UserMsg struct {
	Text    string
	Images  []Upload
	Channel string // web | telegram
	Topic   string
	// Reply receives the assistant's final answer (used by Telegram); may be nil.
	Reply func(agent, text string)
	// Narrate receives the assistant's interim progress lines as they happen (used by Telegram to
	// push them to the phone); may be nil. A channel with no live view — a phone — would otherwise
	// be silence from "typing…" to the final answer, which reads as a hang on long tool chains.
	Narrate func(agent, text string)
}

// PostSystem writes a system message (command output) into the visible conversation.
func (e *Engine) PostSystem(ctx context.Context, channel, topic, text string) {
	e.logChat(ctx, "system", "", text, channel, topic, 0)
}
