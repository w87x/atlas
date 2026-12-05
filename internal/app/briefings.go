package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"atlas/internal/tasks"
	"atlas/internal/tools"
)

// Briefing is a note an unattended job left for the user: the memory digest, a question memory analysis
// raised, and the like. The scheduler package that owned them is gone with the multi-agent machinery;
// what survives is the briefing itself, kept in the same briefings table as before.
type Briefing struct {
	ID         int64         `json:"id"`
	Agent      string        `json:"agent"`
	Title      string        `json:"title"`
	Body       string        `json:"body"`
	Importance int           `json:"importance"`
	Status     string        `json:"status"` // new | delivered | dismissed | superseded
	Kind       string        `json:"kind"`
	Reply      string        `json:"reply"`
	RepliedAt  *time.Time    `json:"replied_at,omitempty"`
	CreatedAt  time.Time     `json:"created_at"`
	Questions  []tools.QItem `json:"questions"`
	// Subject is what this briefing reports on (a watch, a tracker alert) as a stable key: filing a
	// new briefing with the same subject supersedes the still-unread older ones, so a change reported
	// again never nags twice. Empty means it never takes part in supersession.
	Subject string `json:"subject"`
	// SupersededBy names the newer briefing that replaced this one, when Status is 'superseded'.
	SupersededBy int64 `json:"superseded_by,omitempty"`
	// ParentCronID links a briefing to the schedule whose run produced it (the scheduler's sweep,
	// internal/scheduler/jobs.go): its reply is an instruction to act, so the UI offers a "go".
	ParentCronID int64 `json:"parent_cron_id"`
	Runnable     bool  `json:"runnable"`
}

const briefingsCols = `id, agent, title, body, importance, status, kind, reply, replied_at, created_at, questions, COALESCE(parent_cron_id,0), subject, COALESCE(superseded_by,0)`

// ListBriefings returns briefings ordered oldest first, optionally filtered by status.
func (a *App) ListBriefings(ctx context.Context, status string) ([]Briefing, error) {
	a.closeSettledQuestions(ctx)
	q := `SELECT ` + briefingsCols + ` FROM briefings`
	args := []any{}
	if status != "" {
		q += ` WHERE status=$1`
		args = append(args, status)
	}
	q += ` ORDER BY id`
	rows, err := a.DB.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Briefing
	for rows.Next() {
		b, err := scanBriefing(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// GetBriefing returns one briefing.
func (a *App) GetBriefing(ctx context.Context, id int64) (Briefing, error) {
	rows, err := a.DB.Query(ctx, `SELECT `+briefingsCols+` FROM briefings WHERE id=$1`, id)
	if err != nil {
		return Briefing{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		return Briefing{}, errors.New("no such briefing")
	}
	return scanBriefing(rows)
}

type rowScanner interface{ Scan(dest ...any) error }

func scanBriefing(row rowScanner) (Briefing, error) {
	var b Briefing
	var repliedAt *time.Time
	var questions []byte
	if err := row.Scan(&b.ID, &b.Agent, &b.Title, &b.Body, &b.Importance, &b.Status, &b.Kind, &b.Reply, &repliedAt, &b.CreatedAt, &questions, &b.ParentCronID, &b.Subject, &b.SupersededBy); err != nil {
		return Briefing{}, err
	}
	b.RepliedAt = repliedAt
	b.Runnable = b.ParentCronID != 0 && b.Kind != "question"
	if len(questions) > 0 {
		_ = json.Unmarshal(questions, &b.Questions)
	}
	return b, nil
}

// AddBriefing files a briefing for the user to read. A subject (optional, variadic so existing
// callers read unchanged) is what the briefing reports on as a stable key — "watch:12",
// "tracker:3:price-drop": filing it supersedes the still-UNREAD briefings of the same subject,
// because the new report replaces what they had to say. Already-read ('delivered') and dismissed
// ones keep their place in history: only what still nags is retired.
func (a *App) AddBriefing(ctx context.Context, agent, title, body string, importance int, subject ...string) (Briefing, error) {
	subj := ""
	if len(subject) > 0 {
		subj = subject[0]
	}
	qs, _ := json.Marshal([]tools.QItem{})
	var id int64
	err := a.DB.QueryRow(ctx,
		`INSERT INTO briefings(agent, title, body, importance, subject, questions) VALUES($1,$2,$3,$4,$5,$6) RETURNING id`,
		agent, title, body, importance, subj, qs).Scan(&id)
	if err != nil {
		return Briefing{}, err
	}
	if subj != "" {
		if tag, err := a.DB.Exec(ctx,
			`UPDATE briefings SET status='superseded', superseded_by=$1 WHERE subject=$2 AND status='new' AND id<>$1`,
			id, subj); err == nil && tag.RowsAffected() > 0 {
			a.Emit("briefings.changed", nil) // something that was nagging no longer is
		}
	}
	a.Emit("briefing.new", nil)
	return a.GetBriefing(ctx, id)
}

// AddQuestion is AddBriefing for a genuine open question memory analysis needs the user to resolve (see
// internal/memory's AskUser callback): same table, list and reply flow, but kind 'question', so it shows
// its own badge and closeSettledQuestions can dismiss it once memory no longer holds the question.
func (a *App) AddQuestion(ctx context.Context, agent, title, body string, importance int) (Briefing, error) {
	qs, _ := json.Marshal([]tools.QItem{})
	var id int64
	err := a.DB.QueryRow(ctx,
		`INSERT INTO briefings(agent, title, body, importance, kind, questions) VALUES($1,$2,$3,$4,$5,$6) RETURNING id`,
		agent, title, body, importance, "question", qs).Scan(&id)
	if err != nil {
		return Briefing{}, err
	}
	a.Emit("briefing.new", nil)
	return a.GetBriefing(ctx, id)
}

// closeSettledQuestions dismisses question briefings whose question is no longer open in memory: it was
// answered, confirmed or rejected on the Memory page, or analysis retired or revised it. Only a reply
// typed into the briefing itself used to close one, so a question answered anywhere else kept nagging
// from Today for ever.
func (a *App) closeSettledQuestions(ctx context.Context) {
	_, _ = a.DB.Exec(ctx, `UPDATE briefings b SET status='dismissed'
		WHERE b.kind='question' AND b.status<>'dismissed' AND b.reply=''
		  AND NOT EXISTS (SELECT 1 FROM memory_facts f WHERE f.kind='conclusion' AND f.valid_to IS NULL
		                  AND f.text = split_part(b.body, E'\n\nBased on:', 1))`)
}

// SetBriefingStatus marks a briefing new, delivered or dismissed.
func (a *App) SetBriefingStatus(ctx context.Context, id int64, status string) error {
	switch status {
	case "new", "delivered", "dismissed":
	default:
		return fmt.Errorf("unknown briefing status %q", status)
	}
	_, err := a.DB.Exec(ctx, `UPDATE briefings SET status=$2 WHERE id=$1`, id, status)
	if err == nil {
		a.Emit("briefings.changed", nil)
	}
	return err
}

// PruneBriefings deletes the briefings nobody needs to see again — dismissed and superseded
// ones. They keep their place in history while they sit there (a dismissed briefing can be
// restored, a superseded one still names what replaced it), but nothing reads them again once
// the user has moved on, and they accumulate for ever: today.go filters them out, the list only
// shows them behind the "show dismissed" toggle. This is the broom. Returns how many went.
func (a *App) PruneBriefings(ctx context.Context) (int64, error) {
	tag, err := a.DB.Exec(ctx, `DELETE FROM briefings WHERE status IN ('dismissed','superseded')`)
	if err != nil {
		return 0, err
	}
	if n := tag.RowsAffected(); n > 0 {
		a.Emit("briefings.changed", nil)
	}
	return tag.RowsAffected(), nil
}

// ReplyBriefing records the user's answer on the briefing and hands it to the agent that wrote it. A reply
// to a briefing that a schedule produced (parent_cron_id) is an instruction to act: it dispatches a fresh
// user task built from the schedule's standing prompt plus the reply ("go", any other instruction, or a
// bare send), the same enqueue path the auto-review loop uses; a question briefing keeps the plain
// hand-it-to-the-agent flow.
func (a *App) ReplyBriefing(ctx context.Context, id int64, text string) (Briefing, error) {
	b, err := a.GetBriefing(ctx, id)
	if err != nil {
		return Briefing{}, err
	}
	if _, err := a.DB.Exec(ctx, `UPDATE briefings SET reply=$2, replied_at=now(), status='delivered' WHERE id=$1`,
		id, text); err != nil {
		return Briefing{}, err
	}
	a.Emit("briefings.changed", nil)
	if b.Kind != "question" && b.ParentCronID != 0 {
		var name, prompt string
		if err := a.DB.QueryRow(ctx, `SELECT name, prompt FROM crons WHERE id=$1`, b.ParentCronID).Scan(&name, &prompt); err == nil && strings.TrimSpace(prompt) != "" {
			reply := strings.TrimSpace(text)
			if reply == "" { // sending a runnable briefing's reply empty is a plain "go"
				reply = "go"
			}
			if _, err := a.Engine.Enqueue(ctx, tasks.Task{FromKind: "user", FromName: "briefing", ToAgent: "Atlas",
				Title: b.Title,
				Input: prompt + "\n\nThe user replied to this schedule's briefing: " + reply + ". Act accordingly."}); err == nil {
				a.Notify("cron", "info", "Reply dispatched", fmt.Sprintf("“%s” is running with your reply.", name))
			}
			return a.GetBriefing(ctx, id)
		}
	}
	if text != "" {
		_, _ = a.Engine.Enqueue(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: "Atlas",
			Title: "Reply to “" + b.Title + "”",
			Input: "The user replied to your briefing “" + b.Title + "” with:\n" + text})
	}
	return a.GetBriefing(ctx, id)
}
