package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"atlas/internal/llm"
	"atlas/internal/settings"
)

const routePrompt = `Choose where a NEW message typed in Main belongs. You receive active chats with titles, project labels and recent text. Return JSON only: {"destination":"main|existing|new","topic":"exact topic for existing, otherwise empty","title":"short title for new, otherwise empty"}.
Keep greetings, general questions, ambiguous messages and follow-ups (such as "yes", "continue", or "fix it") in Main. Use existing only for a clear match to its subject. Use new only for a clearly distinct, substantial ongoing topic or project; do not make a chat for a quick question. Never invent an existing topic.`

// routeMain makes a conservative decision before persisting the message or choosing its session.
// Errors, timeouts, unknown topics, and busy destinations leave it in Main.
func (e *Engine) routeMain(ctx context.Context, text string) (Chat, bool) {
	if e.LLM == nil || strings.TrimSpace(text) == "" || settings.Load(ctx, e.Settings, settings.KeyGeneral, settings.General{}).RoutingOff || e.ChatBusy(ChatKey("web", "")) {
		return Chat{}, false
	}
	chats, err := e.Chats(ctx, false)
	if err != nil {
		return Chat{}, false
	}
	var b strings.Builder
	for _, c := range chats {
		if c.Topic == "" || c.Archived || c.Busy {
			continue
		}
		fmt.Fprintf(&b, "topic=%q title=%q project=%q recent=%q\n", c.Topic, briefText(c.Title, 80), briefText(c.Project, 80), briefText(c.LastText, 160))
	}
	fmt.Fprintf(&b, "\nNew message: %s", text)
	cctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	out, err := e.LLM.Complete(cctx, e.LLM.ActionRef(cctx, "chat_routing", "fast"), routePrompt, b.String(), true)
	if err != nil {
		return Chat{}, false
	}
	var choice struct {
		Destination string `json:"destination"`
		Topic       string `json:"topic"`
		Title       string `json:"title"`
	}
	if json.Unmarshal([]byte(llm.ExtractJSON(out)), &choice) != nil || e.ChatBusy(ChatKey("web", "")) {
		return Chat{}, false
	}
	switch choice.Destination {
	case "existing":
		for _, c := range chats {
			if c.Topic != "" && c.Topic == choice.Topic && !c.Archived && !e.ChatBusy(ChatKey("web", c.Topic)) {
				return c, true
			}
		}
	case "new":
		title := briefText(choice.Title, 60)
		if title == "" {
			return Chat{}, false
		}
		c, err := e.CreateChat(ctx, "", 0)
		if err != nil {
			return Chat{}, false
		}
		_, _ = e.DB.Exec(ctx, `UPDATE chats SET title=$2 WHERE topic=$1 AND auto_title`, c.Topic, title)
		c.Title = title
		return c, true
	}
	return Chat{}, false
}
