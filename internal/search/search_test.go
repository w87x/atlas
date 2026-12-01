package search

import (
	"context"
	"strings"
	"testing"

	"atlas/internal/testutil"
)

// TestAllSearchesEveryCategoryAndExcludesNonMatches seeds one row of each kind (memory fact, knowledge
// page, task, chat message) sharing a distinctive token, plus a decoy row per table that must NOT match,
// and checks Search finds exactly the four matches and none of the decoys — a fan-out query like this can
// easily have one leg silently return nothing (wrong column, wrong table) without the other revealing it.
func TestAllSearchesEveryCategoryAndExcludesNonMatches(t *testing.T) {
	ctx := context.Background()
	d := testutil.DB(t)
	s := New(d.Pool)

	const token = "zephyrion"

	var bankID int64
	if err := d.Pool.QueryRow(ctx, `INSERT INTO memory_banks(kind,name) VALUES('user','user') ON CONFLICT (kind,name,owner) DO UPDATE SET name=EXCLUDED.name RETURNING id`).Scan(&bankID); err != nil {
		t.Fatal(err)
	}
	var factID int64
	if err := d.Pool.QueryRow(ctx, `INSERT INTO memory_facts(bank_id,text) VALUES($1,$2) RETURNING id`, bankID, "User's favourite project is called "+token).Scan(&factID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx, `INSERT INTO memory_facts(bank_id,text) VALUES($1,'User likes plain tea')`, bankID); err != nil {
		t.Fatal(err)
	}

	var pageID int64
	if err := d.Pool.QueryRow(ctx, `INSERT INTO kb_pages(title,query,body) VALUES($1,'notes about the project','All notes on '||$1||' in one place.') RETURNING id`, "The "+token+" notes").Scan(&pageID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx, `INSERT INTO kb_pages(title,query) VALUES('Unrelated page','nothing here')`); err != nil {
		t.Fatal(err)
	}

	var taskID int64
	if err := d.Pool.QueryRow(ctx, `INSERT INTO tasks(from_kind,to_agent,title,input) VALUES('user','Atlas',$1,'do it') RETURNING id`, "Look into "+token).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx, `INSERT INTO tasks(from_kind,to_agent,title,input) VALUES('user','Atlas','Unrelated task','do it')`); err != nil {
		t.Fatal(err)
	}

	var chatID int64
	var topic string
	if err := d.Pool.QueryRow(ctx, `WITH new_chat AS (SELECT nextval(pg_get_serial_sequence('chats','id')) AS id)
		INSERT INTO chats(id,topic,title) SELECT id,'c'||id,$1 FROM new_chat RETURNING id, topic`, "The "+token+" decision").Scan(&chatID, &topic); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx, `INSERT INTO chat_messages(role,agent,text,channel,topic) VALUES
		('user','','We decided to name the boat '||$1,'web',$2),
		('user','','Just saying hello','web','')`, token, topic); err != nil {
		t.Fatal(err)
	}

	results, err := s.All(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, r := range results {
		got[r.Kind] = r.ID
	}
	if got["memory"] != factID {
		t.Errorf("memory result = %v, want fact %d", got["memory"], factID)
	}
	if got["kb"] != pageID {
		t.Errorf("kb result = %v, want page %d", got["kb"], pageID)
	}
	if got["task"] != taskID {
		t.Errorf("task result = %v, want task %d", got["task"], taskID)
	}
	if got["chat"] != chatID {
		t.Errorf("chat result = %v, want chat %d", got["chat"], chatID)
	}
	if len(results) != 4 {
		t.Fatalf("got %d results, want exactly 4 (decoys must not match): %+v", len(results), results)
	}

	if empty, err := s.All(ctx, "   "); err != nil || len(empty) != 0 {
		t.Fatalf("blank query should return no results, got %+v err=%v", empty, err)
	}
}

// TestChatHitsLinkTheConversation checks the chat leg beyond plain matching: a hit carries what the
// palette needs to open the conversation (its topic — ” for main — and its archived flag, since
// archived chats stay searchable), the snippet is the chat's best-ranked message rather than just any
// hit, and messages from other channels never surface — they have no web chat to open, even when they
// share its topic.
func TestChatHitsLinkTheConversation(t *testing.T) {
	ctx := context.Background()
	d := testutil.DB(t)
	s := New(d.Pool)

	const token = "moonlily"

	var chatID int64
	var topic string
	if err := d.Pool.QueryRow(ctx, `WITH new_chat AS (SELECT nextval(pg_get_serial_sequence('chats','id')) AS id)
		INSERT INTO chats(id,topic,title,archived) SELECT id,'c'||id,'Old flower chat',true FROM new_chat RETURNING id, topic`).Scan(&chatID, &topic); err != nil {
		t.Fatal(err)
	}
	msgs := []struct{ role, agent, text, channel, topic string }{
		// inserted first so a rank tie would lose to the weaker hit on id: only real relevance picks this one
		{"agent", "Atlas", "The " + token + " opens at night and the " + token + " closes by noon", "web", topic},
		{"user", "", "We agreed the " + token + " blooms in June", "web", topic},
		{"user", "", "telegram loves the " + token + " and the " + token + " loves telegram", "telegram", topic},
		{"user", "", "What about the " + token + " in the front garden", "web", ""},
	}
	for _, m := range msgs {
		if _, err := d.Pool.Exec(ctx, `INSERT INTO chat_messages(role,agent,text,channel,topic) VALUES($1,$2,$3,$4,$5)`,
			m.role, m.agent, m.text, m.channel, m.topic); err != nil {
			t.Fatal(err)
		}
	}
	var mainID int64
	if err := d.Pool.QueryRow(ctx, `SELECT id FROM chats WHERE topic=''`).Scan(&mainID); err != nil {
		t.Fatal(err)
	}

	results, err := s.All(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	chats := map[string]Result{}
	for _, r := range results {
		if r.Kind != "chat" {
			t.Fatalf("unexpected non-chat result: %+v", r)
		}
		chats[r.Topic] = r
	}
	if len(chats) != 2 {
		t.Fatalf("got %d chat results, want 2 (the archived chat and main): %+v", len(chats), results)
	}
	c := chats[topic]
	if c.ID != chatID || !c.Archived || c.Title != "Old flower chat" {
		t.Errorf("archived chat hit = id %d archived %v title %q, want id %d archived true %q", c.ID, c.Archived, c.Title, chatID, "Old flower chat")
	}
	if !strings.Contains(c.Snippet, "opens at night") {
		t.Errorf("snippet = %q, want the best-ranked (twice-matching) message", c.Snippet)
	}
	if !strings.HasPrefix(c.Extra, "Atlas · ") {
		t.Errorf("extra = %q, want the speaker and date of the matched message", c.Extra)
	}
	m := chats[""]
	if m.ID != mainID || m.Archived || !strings.Contains(m.Snippet, token) {
		t.Errorf("main chat hit = %+v, want main chat %d, not archived, snippet with the token", m, mainID)
	}
}
