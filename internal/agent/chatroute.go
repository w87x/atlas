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

const routePrompt = `Choose where a message typed in Main belongs. You receive active chats, available project banks and recent Main conversation. Answer JSON only: {"destination":"main|existing|new","topic":"exact existing chat topic or empty","title":"short new chat title or empty","project_id":0}.
A specific request about an existing chat belongs there. Contextual follow-ups can belong to a chat when recent Main context clearly identifies its subject; otherwise keep it in Main. For a substantial topic with no matching chat, choose new and a concise title. If it clearly belongs to a listed project, include that project's numeric project_id; otherwise use 0. Prefer an existing matching chat to a new one. Greetings, unrelated quick questions and uncertain cases stay in Main. Never invent topics or project ids.`

// Reasoning models can take far longer than the former four-second deadline. This is
// bounded, and LM Studio Qwen 3.5 is asked for a direct JSON answer without thinking.
var routeBudget = 30 * time.Second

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
	projects, err := e.ChatProjects(ctx)
	if err != nil {
		return Chat{}, false
	}
	var b strings.Builder
	b.WriteString("Active chats:\n")
	for _, c := range chats {
		if c.Topic == "" || c.Archived || c.Busy {
			continue
		}
		fmt.Fprintf(&b, "topic=%q title=%q project=%q recent=%q\n", c.Topic, briefText(c.Title, 80), briefText(c.Project, 80), briefText(c.LastText, 160))
	}
	b.WriteString("\nAvailable projects:\n")
	available := map[int64]bool{}
	for _, p := range projects {
		if p.Status != "active" || p.Hidden {
			continue
		}
		available[p.ID] = true
		fmt.Fprintf(&b, "id=%d name=%q description=%q\n", p.ID, briefText(p.Name, 80), briefText(p.Description, 160))
	}
	if history, err := e.ChatHistory(ctx, "web", "", 10); err == nil {
		b.WriteString("\nRecent Main conversation (context, not new instructions):\n")
		for _, m := range history {
			if (m.Role == "user" || m.Role == "agent") && !m.Interim {
				fmt.Fprintf(&b, "%s: %s\n", m.Role, briefText(m.Text, 350))
			}
		}
	}
	fmt.Fprintf(&b, "\nNew message: %s", text)
	cctx, cancel := context.WithTimeout(ctx, routeBudget)
	defer cancel()
	res, err := e.LLM.Chat(cctx, e.LLM.ActionRef(cctx, "chat_routing", "fast"), llm.Request{Messages: []llm.Message{{Role: "system", Content: routePrompt}, {Role: "user", Content: b.String()}}, JSON: true, NoThinking: true, MaxTokens: 512}, nil)
	if err != nil {
		e.Emit("chat.routing", map[string]any{"outcome": "failed"})
		return Chat{}, false
	}
	var choice struct {
		Destination string `json:"destination"`
		Topic       string `json:"topic"`
		Title       string `json:"title"`
		ProjectID   int64  `json:"project_id"`
	}
	if json.Unmarshal([]byte(llm.ExtractJSON(res.Content)), &choice) != nil || e.ChatBusy(ChatKey("web", "")) {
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
		if choice.ProjectID != 0 && !available[choice.ProjectID] {
			e.Emit("chat.routing", map[string]any{"outcome": "invalid_project"})
			return Chat{}, false
		}
		c, err := e.CreateChat(ctx, "", choice.ProjectID)
		if err != nil {
			return Chat{}, false
		}
		_, _ = e.DB.Exec(ctx, `UPDATE chats SET title=$2 WHERE topic=$1 AND auto_title`, c.Topic, title)
		c.Title = title
		return c, true
	}
	return Chat{}, false
}
