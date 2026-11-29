package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"atlas/internal/settings"
	"atlas/internal/testutil"
)

func TestMainRoutingUsesExistingChatBeforeSaving(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c, err := h.e.CreateChat(ctx, "Garden project", 0)
	if err != nil {
		t.Fatal(err)
	}
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		_, sys, _ := msgAt(req, 0)
		if sys == routePrompt {
			return testutil.Reply{Content: fmt.Sprintf(`{"destination":"existing","topic":%q}`, c.Topic)}
		}
		return testutil.Reply{Content: "done"}
	}
	if err := h.e.UserMessage(ctx, UserMsg{Text: "Plan the garden irrigation"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, func() bool { return !h.e.ChatBusy(ChatKey("web", c.Topic)) })
	main, _ := h.e.ChatHistory(ctx, "web", "", 20)
	other, _ := h.e.ChatHistory(ctx, "web", c.Topic, 20)
	if len(main) != 0 || len(other) != 2 || other[0].Text != "Plan the garden irrigation" {
		t.Fatalf("main=%+v routed=%+v", main, other)
	}
	var topic string
	if err := h.e.DB.QueryRow(ctx, `SELECT topic FROM memory_raw WHERE text=$1`, "Plan the garden irrigation").Scan(&topic); err != nil || topic != c.Topic {
		t.Fatalf("memory topic %q, %v", topic, err)
	}
}

func TestRoutingValidatesAndHonorsSettings(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c, _ := h.e.CreateChat(ctx, "Garden", 0)
	reply := fmt.Sprintf(`{"destination":"existing","topic":%q}`, c.Topic)
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply { return testutil.Reply{Content: reply} }
	if got, ok := h.e.routeMain(ctx, "garden"); !ok || got.Topic != c.Topic {
		t.Fatalf("existing %+v %v", got, ok)
	}
	reply = `{"destination":"existing","topic":"unknown"}`
	if _, ok := h.e.routeMain(ctx, "garden"); ok {
		t.Fatal("unknown destination accepted")
	}
	reply = `{"destination":"new","title":"Garden irrigation"}`
	if got, ok := h.e.routeMain(ctx, "garden"); !ok || got.Title != "Garden irrigation" {
		t.Fatalf("new %+v %v", got, ok)
	}
	if err := h.st.Set(ctx, settings.KeyGeneral, settings.General{RoutingOff: true}); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.e.routeMain(ctx, "garden"); ok {
		t.Fatal("routing disabled")
	}
}

func TestNoticeDoesNotEnterMainOrSession(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	var kind, text, ref string
	h.e.NoticeBell = func(k, _, _, body, r string) { kind, text, ref = k, body, r }
	h.e.Notify(ctx, Notice{Kind: "cron", Text: "scheduled report", Ref: "task:42"})
	if kind != "cron" || text != "scheduled report" || ref != "task:42" {
		t.Fatalf("notice %q %q %q", kind, text, ref)
	}
	history, _ := h.e.ChatHistory(ctx, "web", "", 10)
	if len(history) != 0 {
		t.Fatalf("notice in chat: %+v", history)
	}
	var n int
	if err := h.e.DB.QueryRow(ctx, `SELECT count(*) FROM sessions WHERE kind='chat' AND key='web'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("notice created session: %d %v", n, err)
	}
}

func TestShortRequestsReachClassifier(t *testing.T) {
	for _, text := range []string{"проверь сервер", "restart nginx", "help me", "status of server"} {
		if obviouslyConvo(text) {
			t.Errorf("request treated as small talk: %s", text)
		}
	}
	if !strings.Contains(routePrompt, "follow-ups") {
		t.Fatal("routing must account for follow-ups")
	}
}

func TestPlannerCanBeDisabled(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if err := h.st.Set(ctx, settings.KeyGeneral, settings.General{PlannerOff: true, RoutingOff: true}); err != nil {
		t.Fatal(err)
	}
	var planned bool
	h.e.Emit = func(kind string, _ any) {
		if kind == "run.plan" {
			planned = true
		}
	}
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply { return testutil.Reply{Content: "done"} }
	if err := h.e.UserMessage(ctx, UserMsg{Text: "check this"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, func() bool { return !h.e.ChatBusy(ChatKey("web", "")) })
	if planned {
		t.Fatal("disabled planner emitted a plan")
	}
}

func TestRoutingUsesRecentMainAndCreatesChatInExistingProject(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	project, err := h.e.CreateChatProject(ctx, "TV show tracking")
	if err != nil {
		t.Fatal(err)
	}
	h.e.logChat(ctx, "user", "", "Find SATC seasons on my NAS", "web", "", 0)
	h.e.logChat(ctx, "agent", "Atlas", "Season 1 is missing.", "web", "", 0)
	var prompt string
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		_, _, _ = msgAt(req, 0)
		_, prompt, _ = msgAt(req, 1)
		return testutil.Reply{Content: fmt.Sprintf(`{"destination":"new","title":"TV show downloading","project_id":%d}`, project)}
	}
	c, ok := h.e.routeMain(ctx, "search for it on Jackett")
	if !ok || c.ProjectBankID == nil || *c.ProjectBankID != project || c.Title != "TV show downloading" {
		t.Fatalf("routing: %+v %v", c, ok)
	}
	for _, want := range []string{"TV show tracking", "Find SATC seasons", "Season 1 is missing", "search for it on Jackett"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("missing context %q: %s", want, prompt)
		}
	}
}

func TestRoutingRejectsUnknownOrHiddenProject(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	id, err := h.e.CreateChatProject(ctx, "Hidden")
	if err != nil {
		t.Fatal(err)
	}
	if err = h.e.SetChatProjectHidden(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		return testutil.Reply{Content: fmt.Sprintf(`{"destination":"new","title":"Wrong","project_id":%d}`, id)}
	}
	if _, ok := h.e.routeMain(ctx, "do some work"); ok {
		t.Fatal("hidden project should not be selected")
	}
}
