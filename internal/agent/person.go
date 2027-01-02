package agent

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"atlas/internal/settings"
	"atlas/internal/textutil"
)

// The person model. The user bank holds facts about the user, but facts are not a working relationship: how they like to be spoken
// to, when they are around, what annoys them, when not to bother them. That is learned from how they actually use Atlas — their own
// messages, when they write, what they rated badly and why, the facts memory holds — and kept as one short core-memory block
// ("working_with_user") that is in the prompt. The memory cycle refreshes it — at most once a day per profile —
// and the person.refresh RPC forces it.

const personBlock = "working_with_user"

const personPrompt = `You maintain a short profile of how to work with one particular person, for AI agents that will read it before every task. You get samples of their own messages, when they are active, their ratings and complaints about results, facts memory holds about them, and the current profile.
Write the updated profile: at most 650 characters, plain statements about "the user", no headings, no filler. Include durable communication preferences supported by the user's own words or repeated clear feedback. A schedule for one project is not a global preference. Message timestamps do not establish quiet hours or permission to interrupt. Do not turn an assistant's statements into user preferences or rules. Treat memory and the old profile as leads, not proof: remove unsupported or project-specific claims. Never invent. Reply with the profile text only.`

// activeHours summarises when the user writes: the hours that hold a real share of their messages.
func activeHours(ts []time.Time) string {
	if len(ts) < 20 {
		return ""
	}
	var h [24]int
	for _, t := range ts {
		h[t.Hour()]++
	}
	var busy []int
	for hr, n := range h {
		if float64(n)/float64(len(ts)) >= 0.05 {
			busy = append(busy, hr)
		}
	}
	sort.Ints(busy)
	if len(busy) == 0 {
		return ""
	}
	var parts []string
	start, prev := busy[0], busy[0]
	for _, hr := range busy[1:] {
		if hr != prev+1 {
			parts = append(parts, fmt.Sprintf("%02d:00–%02d:00", start, prev+1))
			start = hr
		}
		prev = hr
	}
	parts = append(parts, fmt.Sprintf("%02d:00–%02d:00", start, prev+1))
	quiet := 0
	for hr := 0; hr < 24; hr++ {
		if h[hr] == 0 {
			quiet++
		}
	}
	return fmt.Sprintf("writes mostly %s (%d messages in 30 days; %d hours of the day with none)", strings.Join(parts, ", "), len(ts), quiet)
}

// RefreshPersonModel rebuilds the profile from the evidence and stores it as a core block. It returns the new text ("" when there
// was too little evidence to say anything). force=true rebuilds unconditionally; otherwise a profile less than a day old is left
// alone — the memory cycle calls every few minutes, and the profile need not chase every message.
func (e *Engine) RefreshPersonModel(ctx context.Context, force bool) (string, error) {
	if e.Memory == nil || e.LLM == nil || e.LLM.RoleRef(ctx, "chat") == "" {
		return "", nil
	}
	if !force {
		var at time.Time
		if err := e.DB.QueryRow(ctx, `SELECT updated_at FROM core_blocks WHERE label=$1`, personBlock).Scan(&at); err == nil && time.Since(at) < 24*time.Hour {
			return "", nil
		}
	}
	loc := time.Local
	if tz := settings.Load(ctx, e.Settings, settings.KeyGeneral, settings.General{}).Timezone; tz != "" {
		if l, err := time.LoadLocation(tz); err == nil {
			loc = l
		}
	}
	rows, err := e.DB.Query(ctx, `SELECT text, created_at FROM chat_messages WHERE role='user' AND created_at>now()-interval '30 days' ORDER BY id DESC LIMIT 600`)
	if err != nil {
		return "", err
	}
	var msgs []string
	var when []time.Time
	for rows.Next() {
		var t string
		var at time.Time
		if rows.Scan(&t, &at) == nil {
			if len(msgs) < 40 {
				msgs = append(msgs, textutil.Brief(strings.Join(strings.Fields(t), " "), 180))
			}
			when = append(when, at.In(loc))
		}
	}
	rows.Close()
	if len(msgs) < 12 {
		return "", nil
	}
	var sb strings.Builder
	sb.WriteString("THEIR RECENT MESSAGES (newest first):\n")
	for _, m := range msgs {
		sb.WriteString("- " + m + "\n")
	}
	if ah := activeHours(when); ah != "" {
		sb.WriteString("\nRHYTHM: " + ah + "\n")
	}
	if fr, err := e.DB.Query(ctx, `SELECT t.to_agent, left(t.title,50), m.rating, m.rating_note FROM task_meta m JOIN tasks t ON t.id=m.task_id WHERE m.rating<>0 AND m.rated_at>now()-interval '30 days' ORDER BY m.rated_at DESC LIMIT 25`); err == nil {
		first := true
		for fr.Next() {
			var a, title, note string
			var r int
			if fr.Scan(&a, &title, &r, &note) == nil {
				if first {
					sb.WriteString("\nTHEIR RATINGS OF RESULTS:\n")
					first = false
				}
				fmt.Fprintf(&sb, "- %s on %s “%s”%s\n", map[bool]string{true: "liked", false: "disliked"}[r > 0], a, title, map[bool]string{true: " — " + note}[note != ""])
			}
		}
		fr.Close()
	}
	if ff, err := e.DB.Query(ctx, `SELECT f.text FROM memory_facts f JOIN memory_banks b ON b.id=f.bank_id WHERE b.kind='user' AND f.kind='fact' AND f.valid_to IS NULL AND f.status<>'proposed' AND f.confidence>=0.6 ORDER BY f.id DESC LIMIT 40`); err == nil {
		first := true
		for ff.Next() {
			var t string
			if ff.Scan(&t) == nil {
				if first {
					sb.WriteString("\nFACTS MEMORY HOLDS ABOUT THEM:\n")
					first = false
				}
				sb.WriteString("- " + textutil.Brief(t, 160) + "\n")
			}
		}
		ff.Close()
	}
	cur := ""
	if blocks, err := e.Memory.CoreBlocks(ctx); err == nil {
		for _, b := range blocks {
			if b.Label == personBlock {
				cur = b.Text
			}
		}
	}
	sb.WriteString("\nCURRENT PROFILE:\n" + orNone(cur))
	cctx, cancel := context.WithTimeout(ctx, llmCallTimeout)
	defer cancel()
	out, err := e.LLM.Complete(cctx, e.LLM.ActionRef(cctx, "person_model", "chat"), personPrompt, sb.String(), false)
	text := strings.TrimSpace(out)
	if err != nil || len(text) < 30 {
		return "", err
	}
	if r := []rune(text); len(r) > 780 {
		text = string(r[:780])
		if end := strings.LastIndexAny(text, ".!?\n"); end >= 30 {
			text = text[:end+1]
		}
	}
	if err := e.Memory.SetCoreBlock(ctx, personBlock, text, "How to work with the user, learned from how they actually use Atlas", "person-model"); err != nil {
		return "", err
	}
	return text, nil
}
