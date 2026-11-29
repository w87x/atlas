package agent

import (
	"context"
	"testing"

	"atlas/internal/memory"
)

func TestChatProjectVisibilityAndCleanup(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	old, err := h.e.CreateChatProject(ctx, "Old project")
	if err != nil {
		t.Fatal(err)
	}
	used, err := h.e.CreateChatProject(ctx, "Active project")
	if err != nil {
		t.Fatal(err)
	}
	archived, err := h.e.CreateChatProject(ctx, "Archived chat project")
	if err != nil {
		t.Fatal(err)
	}
	oldFact, err := h.e.Memory.Store(ctx, memory.StoreReq{Bank: "project:Old project", Text: "Important historical project fact."})
	if err != nil {
		t.Fatal(err)
	}
	shared, err := h.e.Memory.Store(ctx, memory.StoreReq{Bank: "project:Active project", Text: "A shared fact belonging to the active project."})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.e.DB.Exec(ctx, `INSERT INTO memory_fact_banks(fact_id,bank_id) VALUES($1,$2)`, shared.Fact.ID, old); err != nil {
		t.Fatal(err)
	}
	chat, err := h.e.CreateChat(ctx, "Work", used)
	if err != nil {
		t.Fatal(err)
	}
	ac, err := h.e.CreateChat(ctx, "Old chat", archived)
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	if _, err = h.e.UpdateChat(ctx, ac.ID, ChatPatch{Archived: &yes}); err != nil {
		t.Fatal(err)
	}
	n, err := h.e.HideUnusedChatProjects(ctx)
	if err != nil || n != 1 {
		t.Fatalf("hide unused: %d %v", n, err)
	}
	projects, err := h.e.ChatProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range projects {
		switch p.ID {
		case old:
			if !p.Hidden || p.Status != "active" || p.Facts != 1 {
				t.Fatalf("hidden project: %+v", p)
			}
		case used:
			if p.Hidden || p.ActiveChats != 1 {
				t.Fatalf("active: %+v", p)
			}
		case archived:
			if p.Hidden || p.ArchivedChats != 1 {
				t.Fatalf("archived: %+v", p)
			}
		}
	}
	b, err := h.e.Memory.BankBySpec(ctx, "project:Old project", "", false)
	if err != nil || b.Status != "active" {
		t.Fatalf("memory changed: %+v %v", b, err)
	}
	if err = h.e.SetChatProjectHidden(ctx, old, false); err != nil {
		t.Fatal(err)
	}
	if err = h.e.DeleteChatProject(ctx, old); err != nil {
		t.Fatal(err)
	}
	var nold, nshared int
	if err = h.e.DB.QueryRow(ctx, `SELECT count(*) FROM memory_facts WHERE id=$1`, oldFact.Fact.ID).Scan(&nold); err != nil {
		t.Fatal(err)
	}
	if err = h.e.DB.QueryRow(ctx, `SELECT count(*) FROM memory_facts WHERE id=$1`, shared.Fact.ID).Scan(&nshared); err != nil {
		t.Fatal(err)
	}
	if nold != 0 || nshared != 1 {
		t.Fatalf("delete ownership: old=%d shared=%d", nold, nshared)
	}
	if err = h.e.RenameChatProject(ctx, used, "Renamed project"); err != nil {
		t.Fatal(err)
	}
	c, err := h.e.GetChat(ctx, chat.Topic)
	if err != nil || c.Project != "project:Renamed project" {
		t.Fatalf("renamed chat: %+v %v", c, err)
	}
	if err = h.e.DeleteChatProject(ctx, used); err != nil {
		t.Fatal(err)
	}
	c, err = h.e.GetChat(ctx, chat.Topic)
	if err != nil || c.ProjectBankID != nil {
		t.Fatalf("chat should remain unassigned: %+v %v", c, err)
	}
}

func TestChatProjectDeletionRespectsRunningChats(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	id, err := h.e.CreateChatProject(ctx, "Busy project")
	if err != nil {
		t.Fatal(err)
	}
	c, err := h.e.CreateChat(ctx, "Working", id)
	if err != nil {
		t.Fatal(err)
	}
	key := ChatKey("web", c.Topic)
	h.e.mu.Lock()
	h.e.chatRun[key] = &activeRun{}
	h.e.mu.Unlock()
	if err = h.e.DeleteChatProject(ctx, id); err == nil {
		t.Fatal("deleted project with a running chat")
	}
	h.e.mu.Lock()
	delete(h.e.chatRun, key)
	h.e.mu.Unlock()
	if _, err = h.e.GetChat(ctx, c.Topic); err != nil {
		t.Fatal(err)
	}
}

func TestChatProjectAssignmentRejectsOtherAndHiddenBanks(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	chat, err := h.e.CreateChat(ctx, "Chat", 0)
	if err != nil {
		t.Fatal(err)
	}
	domain, err := h.e.Memory.EnsureBank(ctx, "domain", "Not a project", "", "")
	if err != nil {
		t.Fatal(err)
	}
	title := "must not be saved"
	if _, err = h.e.UpdateChat(ctx, chat.ID, ChatPatch{Title: &title, ProjectBankID: &domain.ID}); err == nil {
		t.Fatal("domain accepted as project")
	}
	c, err := h.e.GetChat(ctx, chat.Topic)
	if err != nil || c.Title != "Chat" {
		t.Fatalf("partial update: %+v %v", c, err)
	}
	id, err := h.e.CreateChatProject(ctx, "Hidden")
	if err != nil {
		t.Fatal(err)
	}
	if err = h.e.SetChatProjectHidden(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	if _, err = h.e.CreateChat(ctx, "hidden chat", id); err == nil {
		t.Fatal("created chat in hidden project")
	}
	if _, err = h.e.UpdateChat(ctx, chat.ID, ChatPatch{ProjectBankID: &id}); err == nil {
		t.Fatal("assigned hidden project")
	}
}
