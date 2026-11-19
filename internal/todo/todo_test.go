package todo

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"atlas/internal/db"
	"atlas/internal/testutil"
)

// ── fixture ─────────────────────────────────────────────────────────────────

// fixture wires a service against a fresh, fully migrated database, the way
// every todo test runs: against the real schema and the real queries.
type fixture struct {
	t   *testing.T
	d   *db.DB
	svc *Service
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	d := testutil.DB(t)
	return &fixture{t: t, d: d, svc: New(d.Pool)}
}

func (f *fixture) mustAdd(text, note string) Todo {
	f.t.Helper()
	td, err := f.svc.Add(context.Background(), text, note)
	if err != nil {
		f.t.Fatal(err)
	}
	return td
}

func (f *fixture) mustDone(id int64) Todo {
	f.t.Helper()
	td, err := f.svc.Done(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return td
}

func (f *fixture) mustList(all bool) []Todo {
	f.t.Helper()
	ts, err := f.svc.List(context.Background(), all)
	if err != nil {
		f.t.Fatal(err)
	}
	return ts
}

// gauge counts with direct SQL, for what List's 100-row window cannot show.
func (f *fixture) gauge(query string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.d.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// wantErrExact pins the error strings the tool layer codes against.
func wantErrExact(t *testing.T, err error, exact string) {
	t.Helper()
	if err == nil {
		t.Fatalf("want error %q, got nil", exact)
	}
	if err.Error() != exact {
		t.Fatalf("error = %q, want exactly %q", err.Error(), exact)
	}
}

// pause lets the database clock tick over so successive steps get distinct
// created_at values — the ordering tests pin created_at order, not clock luck.
func pause() { time.Sleep(2 * time.Millisecond) }

func texts(ts []Todo) string {
	parts := make([]string, len(ts))
	for i, t := range ts {
		parts[i] = t.Text
	}
	return strings.Join(parts, ",")
}

// ── add ──────────────────────────────────────────────────────────────────────

func TestAddRoundTrip(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	td, err := f.svc.Add(ctx, "  ship the fix  ", "  cherry-pick onto the release branch  ")
	if err != nil {
		t.Fatal(err)
	}
	if td.ID == 0 || td.Text != "ship the fix" || td.Note != "cherry-pick onto the release branch" {
		t.Fatalf("todo = %+v, want trimmed text and note", td)
	}
	if td.Done || td.DoneAt != nil {
		t.Fatalf("fresh todo = %+v, want open with no done_at", td)
	}
	if td.CreatedAt.IsZero() || td.UpdatedAt.IsZero() {
		t.Fatalf("todo = %+v, want timestamps from the database", td)
	}

	plain, err := f.svc.Add(ctx, "second", "")
	if err != nil {
		t.Fatal(err)
	}
	if plain.Note != "" {
		t.Fatalf("note = %q, want the empty default", plain.Note)
	}

	// The stored row comes back through List exactly as Add returned it.
	stored := f.mustList(true)
	if len(stored) != 2 {
		t.Fatalf("stored %d todos, want 2", len(stored))
	}
	if stored[0].ID != td.ID || stored[0].Text != td.Text || stored[0].Note != td.Note ||
		!stored[0].CreatedAt.Equal(td.CreatedAt) || !stored[0].UpdatedAt.Equal(td.UpdatedAt) {
		t.Fatalf("round trip: Add gave %+v, List returned %+v", td, stored[0])
	}
	if stored[0].Done || stored[0].DoneAt != nil {
		t.Fatalf("round-tripped todo = %+v, want open", stored[0])
	}
	if stored[1].ID != plain.ID || stored[1].Text != "second" {
		t.Fatalf("round trip: want the second step after the first, got %+v", stored[1])
	}
}

// TestAddRejectsEmptyText: the text is the step; after trimming there is
// nothing else to clamp (clamping only shortens), so an empty text can never
// become a stored one.
func TestAddRejectsEmptyText(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for _, text := range []string{"", "   ", "\t\n "} {
		_, err := f.svc.Add(ctx, text, "note")
		wantErrExact(t, err, "todo text is empty")
	}
	if got := f.mustList(true); len(got) != 0 {
		t.Fatalf("store = %+v, want nothing accepted", got)
	}
}

// TestClampRuneSafe: the byte caps may cut mid-rune; the clamp backs up to a
// rune boundary, so a run of multi-byte runes comes back whole and under the
// cap — and survives the database round trip as the same bytes.
func TestClampRuneSafe(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// 171 × 3-byte € = 513 bytes: one past the text cap, and 512 is not
	// divisible by 3, so the blind cut would tear a rune in half.
	euros := strings.Repeat("€", 171)
	td, err := f.svc.Add(ctx, euros, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := len(td.Text); got > textCap || got%3 != 0 {
		t.Fatalf("clamped text is %d bytes, want ≤ %d and whole 3-byte runes", got, textCap)
	}
	if !utf8.ValidString(td.Text) {
		t.Fatalf("clamped text is not valid UTF-8: %q", td.Text)
	}
	if n := utf8.RuneCountInString(td.Text); n != len(td.Text)/3 {
		t.Fatalf("%d runes over %d bytes, want nothing but whole €s", n, len(td.Text))
	}
	if stored := f.mustList(true)[0]; stored.Text != td.Text {
		t.Fatalf("stored text = %q, want the clamped %q", stored.Text, td.Text)
	}

	// ASCII needs no rune surgery: the clamp lands exactly on the cap.
	td, err = f.svc.Add(ctx, strings.Repeat("x", 600), strings.Repeat("y", 3000))
	if err != nil {
		t.Fatal(err)
	}
	if len(td.Text) != textCap || len(td.Note) != noteCap {
		t.Fatalf("ascii clamp = %d/%d bytes, want %d/%d exact", len(td.Text), len(td.Note), textCap, noteCap)
	}

	// Under the cap: both fields pass through untouched, multi-byte and all.
	short := "🚀 ship it: déjà vu"
	td, err = f.svc.Add(ctx, short, "note 📌")
	if err != nil {
		t.Fatal(err)
	}
	if td.Text != short || td.Note != "note 📌" {
		t.Fatalf("under-cap fields were changed: %q / %q", td.Text, td.Note)
	}

	// The note cap behaves like the text cap: 700 × 3-byte 日 = 2100 bytes
	// clamps to whole runes only.
	td, err = f.svc.Add(ctx, "note clamp", strings.Repeat("日", 700))
	if err != nil {
		t.Fatal(err)
	}
	if got := len(td.Note); got > noteCap || got%3 != 0 || !utf8.ValidString(td.Note) {
		t.Fatalf("clamped note = %d bytes, want ≤ %d, whole runes, valid UTF-8", got, noteCap)
	}
}

// ── list ─────────────────────────────────────────────────────────────────────

// TestListEmptyNeverNil: callers marshal List straight into tool output, so
// the empty store must read "[]" — a nil slice would marshal as null.
func TestListEmptyNeverNil(t *testing.T) {
	f := newFixture(t)
	for _, all := range []bool{false, true} {
		got, err := f.svc.List(context.Background(), all)
		if err != nil {
			t.Fatal(err)
		}
		if got == nil {
			t.Fatalf("List(all=%v) = nil, want a non-nil empty slice", all)
		}
		if len(got) != 0 {
			t.Fatalf("List(all=%v) = %+v, want empty", all, got)
		}
		b, _ := json.Marshal(got)
		if string(b) != "[]" {
			t.Fatalf("List(all=%v) marshals as %s, want []", all, b)
		}
	}
}

// TestListOrderingAndFilters pins the working-set order: open steps only by
// default (oldest first), all=true appending the done tail behind the open
// ones — every section by created order, never done order, so steps finished
// out of order do not jump the queue.
func TestListOrderingAndFilters(t *testing.T) {
	f := newFixture(t)
	f.mustAdd("a", "")
	pause()
	b := f.mustAdd("b", "")
	pause()
	f.mustAdd("c", "")
	pause()
	d := f.mustAdd("d", "")

	// Finish the newest first, then b: done order (d before b) is
	// deliberately the opposite of created order.
	f.mustDone(d.ID)
	f.mustDone(b.ID)

	if got := texts(f.mustList(false)); got != "a,c" {
		t.Fatalf("open list = %q, want a,c (open only, oldest first)", got)
	}
	all := f.mustList(true)
	if got := texts(all); got != "a,c,b,d" {
		t.Fatalf("all list = %q, want a,c (open) then b,d (done, created order)", got)
	}
	for i, td := range all {
		if td.Done != (i >= 2) {
			t.Fatalf("all[%d] = %+v, done flag out of place", i, td)
		}
	}
	if td := all[3]; td.DoneAt == nil || !td.Done {
		t.Fatalf("all[3] = %+v, want d done with done_at", td)
	}
}

// TestListLimit: the list is a working set, not an archive — it stops at 100
// rows, keeping the oldest (id breaks created_at ties and preserves insertion
// order). Steps past the window still exist and stay addressable by id.
func TestListLimit(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for i := 0; i < 105; i++ {
		f.mustAdd(fmt.Sprintf("step %d", i), "")
	}
	if n := f.gauge(`SELECT count(*) FROM todos`); n != 105 {
		t.Fatalf("%d rows stored, want 105", n)
	}
	all := f.mustList(true)
	if len(all) != 100 {
		t.Fatalf("all list holds %d, want 100", len(all))
	}
	if all[0].Text != "step 0" || all[len(all)-1].Text != "step 99" {
		t.Fatalf("window keeps %q … %q, want step 0 … step 99 (the oldest 100)", all[0].Text, all[len(all)-1].Text)
	}

	// A step the window hides is still deletable by its id — the agent may
	// hold one from an earlier Add.
	var ghost int64
	if err := f.d.QueryRow(ctx, `SELECT id FROM todos WHERE text = 'step 104'`).Scan(&ghost); err != nil {
		t.Fatal(err)
	}
	gone, err := f.svc.Remove(ctx, ghost)
	if err != nil || !gone {
		t.Fatalf("remove of an out-of-window step = %v, %v, want true, nil", gone, err)
	}
}

// ── done ─────────────────────────────────────────────────────────────────────

// TestDoneIdempotentAndNotFound: the first Done stamps done_at and moves
// updated_at; the second returns the row unchanged with no error — done_at
// keeps the original finish — and the step drops out of the open list. An
// unknown id is the exact error the tool layer forwards.
func TestDoneIdempotentAndNotFound(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	td := f.mustAdd("finish me", "the note")

	first, err := f.svc.Done(ctx, td.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Done || first.DoneAt == nil {
		t.Fatalf("done = %+v, want done with done_at set", first)
	}
	if first.ID != td.ID || first.Text != "finish me" || first.Note != "the note" {
		t.Fatalf("done = %+v, want the same step back", first)
	}

	again, err := f.svc.Done(ctx, td.ID)
	if err != nil {
		t.Fatalf("second done errored: %v, want the idempotent no-error", err)
	}
	if !again.Done || again.DoneAt == nil {
		t.Fatalf("second done = %+v, want it still done", again)
	}
	if !again.DoneAt.Equal(*first.DoneAt) {
		t.Fatalf("done_at moved: first %v, then %v", first.DoneAt, again.DoneAt)
	}
	if !again.UpdatedAt.Equal(first.UpdatedAt) {
		t.Fatalf("updated_at moved on the idempotent done: %v → %v", first.UpdatedAt, again.UpdatedAt)
	}

	if got := texts(f.mustList(false)); got != "" {
		t.Fatalf("open list = %q, want the finished step gone", got)
	}
	if got := texts(f.mustList(true)); got != "finish me" {
		t.Fatalf("all list = %q, want the finished step behind all=true", got)
	}

	ghost := int64(1) << 40
	_, err = f.svc.Done(ctx, ghost)
	wantErrExact(t, err, fmt.Sprintf("todo %d not found", ghost))
}

// ── remove ───────────────────────────────────────────────────────────────────

// TestRemove: a removal is a hard delete, done steps delete the same as open
// ones, and an id that is already gone is false — not an error.
func TestRemove(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := f.mustAdd("a", "")
	b := f.mustAdd("b", "")
	f.mustDone(b.ID)

	gone, err := f.svc.Remove(ctx, a.ID)
	if err != nil || !gone {
		t.Fatalf("remove(a) = %v, %v, want true, nil", gone, err)
	}
	gone, err = f.svc.Remove(ctx, a.ID)
	if err != nil || gone {
		t.Fatalf("remove(a) again = %v, %v, want false, nil", gone, err)
	}
	gone, err = f.svc.Remove(ctx, b.ID)
	if err != nil || !gone {
		t.Fatalf("remove(done b) = %v, %v, want true, nil (done steps delete the same)", gone, err)
	}
	ghost := int64(1) << 40
	gone, err = f.svc.Remove(ctx, ghost)
	if err != nil || gone {
		t.Fatalf("remove(ghost) = %v, %v, want false, nil", gone, err)
	}
	if n := f.gauge(`SELECT count(*) FROM todos`); n != 0 {
		t.Fatalf("%d rows left, want a hard delete to leave nothing", n)
	}
	rest := f.mustList(true)
	if rest == nil || len(rest) != 0 {
		t.Fatalf("all list after removals = %+v, want empty and non-nil", rest)
	}
}

// ── wire shape ───────────────────────────────────────────────────────────────

// TestJSONContract pins the wire tags the tool layer marshals, done_at's
// omitempty included.
func TestJSONContract(t *testing.T) {
	b, err := json.Marshal(Todo{})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"id"`, `"text"`, `"note"`, `"done"`, `"created_at"`, `"updated_at"`} {
		if !strings.Contains(string(b), key) {
			t.Errorf("Todo JSON = %s, missing %s", b, key)
		}
	}
	if strings.Contains(string(b), `"done_at"`) {
		t.Errorf("Todo JSON = %s, want done_at omitted while open", b)
	}
	now := time.Now()
	b, err = json.Marshal(Todo{DoneAt: &now})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"done_at"`) {
		t.Errorf("Todo JSON = %s, want done_at present once finished", b)
	}
}
