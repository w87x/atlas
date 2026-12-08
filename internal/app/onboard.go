package app

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"atlas/internal/memory"
	"atlas/internal/settings"
	"atlas/internal/tasks"
	"atlas/internal/textutil"
)

// The get-to-know-you interview: one short task for Atlas, run once after the setup wizard
// finishes (and re-runnable any time from Settings). Atlas asks the five questions below in a
// single core_ask form; the answers are filed as user-bank facts here when the task finishes,
// never by the model itself — fixed storage to match the fixed wording, and source "user" so
// memory treats them as the user's own word (see Memory.Store). The questions are written for
// an everyday owner first: the tech question welcomes "just this machine" as a full answer, and
// the media question starts at discovery (where to watch), not at a download flow.

const (
	interviewTitle    = "Getting to know you"
	interviewFrom     = "post-setup interview"
	interviewFromKind = "user" // core_ask needs an interactive top-level task; a "system" task may not ask
	interviewFactsTag = "onboarding"
)

var interviewHeaders = map[string]string{ // form header → the lead-in of the fact stored from its answer
	"tech":   "The tech around the user: ",
	"media":  "How the user wants watch-and-listen handled: ",
	"reach":  "How to reach the user when something needs them: ",
	"limits": "Atlas must never, without asking first: ",
	// "name" is recognized so its answer routes out of the follow-up catch-all, but it is not a
	// memory fact: it becomes the personality display name (settings), from which the app takes
	// its title (see Status.Name).
	"name": "",
}

// interviewInput is the standing instruction the interview task runs on. The question set and
// wording are fixed — the model conducts, it does not improvise (the scheduler's wording
// discipline); only the Reach options follow what is actually configured.
func (a *App) interviewInput(ctx context.Context) string {
	reach := []string{"In-app bell (Recommended) — notifications wait in Atlas's bell"}
	if _, extra := a.reachExtras(ctx); extra != nil {
		reach = append(extra, "In-app bell — notifications wait in Atlas's bell")
	}
	var sb strings.Builder
	sb.WriteString("Your user is taking the get-to-know-you interview: a short, five-question chat so you can work well for them. Keep it warm and brief — no research, no analysis, nothing beyond the interview.\n\n")
	fmt.Fprintf(&sb, "Call core_ask ONCE, as a form (the %q argument) of exactly these five items, word for word, and do nothing else first:\n", "questions")
	sb.WriteString(`1. question: "What tech is around you that I should know about — a NAS, other computers, smart-home things — or is it just this machine? One sentence is plenty.", header: "Tech", type: "text"
2. question: "When you want something to watch or listen to, how should I handle it?", header: "Media", type: "single", options: ["Find and tell me (Recommended) — where it streams, what it costs, how well it is rated; I decide from there", "Find, then get it on my go-ahead — show me what you found and download when I say so", "Handle it end to end — once I ask, search and start the download without further check-ins"]
`)
	fmt.Fprintf(&sb, "3. question: %q, header: \"Reach\", type: \"single\", options: [%s]\n", "When something needs you, how should I reach you?",
		`"`+strings.Join(reach, `", "`)+`"`)
	sb.WriteString(`4. question: "Anything I should never do without asking first? Empty is fine.", header: "Limits", type: "text"
5. question: "And what should I call myself? A short name I go by with you — 'Atlas' or an empty answer keeps the default.", header: "Name", type: "text"
`)
	sb.WriteString("After the answers are back you may ask at most one short follow-up — a single plain core_ask question, no form — and only if an answer truly begs a clarification. Then close in no more than two sentences: thank the user and say you noted their answers. Do not store the answers yourself (no memory_store for them): the system files them to memory directly.")
	return sb.String()
}

// reachExtras lists the configured outside channels worth offering as a way to be reached, best
// first. Email does not exist in this build; Telegram is the only integration that qualifies.
func (a *App) reachExtras(ctx context.Context) (recommended bool, opts []string) {
	if tg := settings.Load(ctx, a.Settings, settings.KeyTelegram, settings.Telegram{}); tg.Enabled && tg.Token != "" {
		opts = append(opts, "Telegram (Recommended) — a direct message to your phone")
		if tg.GroupID != 0 {
			opts = append(opts, "Telegram topic — into the forum topic that fits the matter")
		}
	}
	if settings.Load(ctx, a.Settings, settings.KeyMacOS, settings.MacOS{}).Notifications {
		opts = append(opts, "macOS notification — a system pop-up")
	}
	return len(opts) > 0, opts
}

// interviewInFlight reports whether an interview task is queued, running or waiting for an answer.
func (a *App) interviewInFlight(ctx context.Context) bool {
	var n int
	_ = a.DB.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE from_name=$1 AND status IN ('queued','running','waiting_input')`, interviewFrom).Scan(&n)
	return n > 0
}

// QueueInterview starts the get-to-know-you interview as a user-requested task (the Teach button).
// It is the same interview the setup wizard triggers; one may run at a time.
func (a *App) QueueInterview(ctx context.Context) (tasks.Task, error) {
	if a.interviewInFlight(ctx) {
		return tasks.Task{}, errors.New("an interview is already underway — answer it first, or try again once it is done")
	}
	return a.Engine.Enqueue(ctx, tasks.Task{FromKind: interviewFromKind, FromName: interviewFrom, ToAgent: "Atlas",
		Title: interviewTitle, Input: a.interviewInput(ctx)})
}

// MaybeQueuePostSetupInterview runs where the setup wizard is dismissed (setup.finish, the
// "Enter Atlas" click — not setup.connect, which fires while the fullscreen overlay still
// hides every ask surface): the first
// boot of a fresh database gets one interview, once — never a second while one exists anywhere in
// the task history and Onboarding.Done is set. The Teach button is the later path back in.
func (a *App) MaybeQueuePostSetupInterview(ctx context.Context) {
	if settings.Load(ctx, a.Settings, settings.KeyOnboarding, settings.Onboarding{}).Done {
		return
	}
	if a.interviewInFlight(ctx) {
		return
	}
	if _, err := a.QueueInterview(ctx); err != nil {
		a.Logf("warn", "onboarding", "could not queue the post-setup interview: %v", err)
		return
	}
	a.Logf("info", "onboarding", "queued the post-setup interview for Atlas")
}

// taskDone is the engine's task-finished hook: the interview's answers become user-bank facts
// (see saveInterview), everything else falls through to the coding-workspace review as before.
func (a *App) taskDone(ctx context.Context, t tasks.Task) {
	if t.FromName == interviewFrom || t.Title == interviewTitle {
		a.saveInterview(ctx, t)
	}
	a.reviewWorkspaces(ctx, t)
}

// saveInterview files what the interview asked and the user answered: one fact per answer, a
// short summary fact about the setup, and the Onboarding.Done mark so status and idempotency
// read it afterwards. Runs only for a finished interview; a re-run interview reinforces the same
// facts instead of duplicating them (Memory.Store deduplicates).
func (a *App) saveInterview(ctx context.Context, t tasks.Task) {
	if t.Status != tasks.Done {
		return
	}
	rows, err := a.DB.Query(ctx, `SELECT question, answer FROM ask_history WHERE task_id=$1 AND outcome='answered' AND answer<>'' ORDER BY id`, t.ID)
	if err != nil {
		a.Logf("warn", "onboarding", "could not read the interview's answers: %v", err)
		return
	}
	type qa struct{ q, a string }
	var all []qa
	for rows.Next() {
		var x qa
		if err := rows.Scan(&x.q, &x.a); err == nil {
			all = append(all, x)
		}
	}
	rows.Close()

	answers := map[string]string{} // header → answer
	var followups []qa
	for _, x := range all {
		lines := strings.Split(x.a, "\n")
		matched := 0
		for _, ln := range lines {
			label, rest, ok := strings.Cut(strings.TrimSpace(ln), ":")
			if !ok {
				continue
			}
			if _, known := interviewHeaders[strings.ToLower(strings.TrimSpace(label))]; !known {
				continue
			}
			if rest = strings.TrimSpace(rest); rest != "" {
				answers[strings.ToLower(strings.TrimSpace(label))] = strings.Trim(strings.TrimSpace(strings.ReplaceAll(rest, "(Recommended)", "")), " ,")
				matched++
			}
		}
		if matched == 0 { // a point question outside the form (the one allowed follow-up)
			followups = append(followups, x)
		}
	}

	store := func(text string) {
		if _, err := a.Memory.Store(ctx, memory.StoreReq{Bank: "user", Text: text, Tags: []string{interviewFactsTag}, Source: "user", Confidence: 0.95, TaskID: t.ID}); err != nil {
			a.Logf("warn", "onboarding", "could not store an interview fact: %v", err)
		}
	}
	// the chosen name is presentation, not a fact: it becomes the personality display name,
	// from which the app takes its title and brand (Status.Name)
	if n := strings.TrimSpace(answers["name"]); n != "" && !isNothing(n) {
		if r := []rune(n); len(r) > 32 {
			n = string(r[:32])
		}
		pers := settings.Load(ctx, a.Settings, settings.KeyPersonality, settings.Personality{})
		pers.Name = n
		if err := a.Settings.Set(ctx, settings.KeyPersonality, pers); err != nil {
			a.Logf("warn", "onboarding", "could not save the chosen name %q: %v", n, err)
		} else {
			a.Logf("info", "onboarding", "the user named their assistant %q", n)
		}
	}
	stored := 0
	var parts []string
	for _, header := range []string{"tech", "media", "reach", "limits"} {
		ans, ok := answers[header]
		if !ok || isNothing(ans) {
			continue
		}
		store(interviewHeaders[header] + ans)
		stored++
		parts = append(parts, header+" "+ans)
	}
	for _, f := range followups {
		if isNothing(f.a) {
			continue
		}
		store("From the interview — " + strings.TrimSpace(f.q) + " — " + f.a)
		stored++
		parts = append(parts, f.a)
	}
	if len(parts) > 0 { // one short fact about the setup as a whole
		store(textutil.Cut("The user's setup at a glance: "+strings.Join(parts, "; "), 400))
		stored++
	}

	if err := a.Settings.Set(ctx, settings.KeyOnboarding, settings.Onboarding{Done: true}); err != nil {
		a.Logf("warn", "onboarding", "could not mark onboarding done: %v", err)
	}
	if stored > 0 {
		a.Notify("onboarding", "info", "Interview noted", fmt.Sprintf("%d fact(s) from the get-to-know-you interview were saved to memory.", stored))
	}
}

// isNothing drops answers that carry nothing worth remembering ("no", "nothing", a lone dash…).
func isNothing(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "no", "nope", "nothing", "none", "n/a", "not really", "-", "—":
		return true
	}
	return false
}
