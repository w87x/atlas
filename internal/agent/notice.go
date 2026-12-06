package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"atlas/internal/tools"
)

// ReportingSink is a NoticeSink that can say what happened to a notice (used when an agent asks for a topic).
type ReportingSink interface {
	NoticeSink
	Deliver(ctx context.Context, n Notice) (string, error)
}

// ErrSinkInactive is what a ReportingSink returns when its channel is simply switched off or offline — normal, not
// worth alerting about.
var ErrSinkInactive = errors.New("channel not connected")

var (
	alertMu   sync.Mutex
	alertSeen = map[string]time.Time{}
)

// alertDelivery tells the user in the app that a background notice never reached an external channel, at most once
// every ten minutes per distinct reason (a broken channel would otherwise raise one alert per notice).
func (e *Engine) alertDelivery(ctx context.Context, err error) {
	key := err.Error()
	alertMu.Lock()
	if t, ok := alertSeen[key]; ok && time.Since(t) < 10*time.Minute {
		alertMu.Unlock()
		return
	}
	alertSeen[key] = time.Now()
	alertMu.Unlock()
	e.Emit("notice", Notice{Agent: "Atlas", Level: "warning", Text: "A notice could not be delivered: " + key})
}

// NoticeSink delivers notices and asks to an external channel (Telegram, macOS…).
type NoticeSink interface {
	Notice(ctx context.Context, n Notice)
	AskUser(ctx context.Context, id int64, agent string, q tools.Question)
}

type Notice struct {
	Agent string `json:"agent"`
	Text  string `json:"text"`
	Level string `json:"level"` // info | attention | warning | error
	Topic string `json:"topic"` // routing hint for Telegram topics
	Kind  string `json:"-"`
	Title string `json:"-"`
	Ref   string `json:"-"`
	// SkipWebChat leaves this out of the web chat feed / notification bell, so it reaches Telegram only. Only
	// core_notify's own explicit "route to a topic so the main chat stays clean" sets this — an automatic Topic
	// assignment (a cron's or intent's own Telegram organisation) must not also hide the notice from the web UI,
	// since most of what reads notices is that UI, not Telegram.
	SkipWebChat bool `json:"-"`
}

// NotifySinks pushes a notice to the external channels (macOS, Telegram) without touching the chat log.
func (e *Engine) NotifySinks(ctx context.Context, n Notice) {
	for _, s := range e.Sinks {
		go s.Notice(context.WithoutCancel(ctx), n)
	}
}

// Notify delivers an agent-initiated notice to the bell and external sinks.
func (e *Engine) Notify(ctx context.Context, n Notice) {
	if n.Agent == "" {
		n.Agent = "Atlas"
	}
	if !n.SkipWebChat && e.NoticeBell != nil {
		kind, title := n.Kind, n.Title
		if kind == "" {
			kind = "agent"
		}
		if title == "" {
			title = n.Agent
		}
		e.NoticeBell(kind, n.Level, title, n.Text, n.Ref)
	} else if !n.SkipWebChat {
		e.Emit("notice", n)
	}
	for _, s := range e.Sinks {
		if rs, ok := s.(ReportingSink); ok {
			go func() {
				if _, err := rs.Deliver(context.WithoutCancel(ctx), n); err != nil && !errors.Is(err, ErrSinkInactive) {
					e.alertDelivery(ctx, err)
				}
			}()
			continue
		}
		go s.Notice(context.WithoutCancel(ctx), n)
	}
}

// NotifyHousekeeping is for notices about the machinery rather than for the conversation — a stalled task, a paused tool, a rollback.
// They go to the notification bell (and, when sinks is set, to Telegram / macOS), not into the main chat, which stays the place for
// the user's own exchange with Atlas and for results they asked for.
func (e *Engine) NotifyHousekeeping(ctx context.Context, kind, title string, n Notice, sinks bool) {
	if e.Bell == nil {
		if sinks {
			e.NotifySinks(ctx, n)
		}
		return
	}
	e.Bell(kind, n.Level, title, n.Text)
	if sinks {
		e.NotifySinks(ctx, n)
	}
}

// NotifyReport is Notify for callers that must tell the truth about delivery: sinks that can report are called
// in-line and their outcome is returned. Without any such sink the notice still reaches the web UI.
func (e *Engine) NotifyReport(ctx context.Context, n Notice) string {
	if n.Agent == "" {
		n.Agent = "Atlas"
	}
	if !n.SkipWebChat && e.NoticeBell != nil {
		kind, title := n.Kind, n.Title
		if kind == "" {
			kind = "agent"
		}
		if title == "" {
			title = n.Agent
		}
		e.NoticeBell(kind, n.Level, title, n.Text, n.Ref)
	} else if !n.SkipWebChat {
		e.Emit("notice", n)
	}
	var out []string
	for _, s := range e.Sinks {
		if rs, ok := s.(ReportingSink); ok && n.Topic != "" {
			msg, err := rs.Deliver(context.WithoutCancel(ctx), n)
			if err != nil {
				msg = "Error: " + err.Error()
			}
			out = append(out, msg)
			continue
		}
		go s.Notice(context.WithoutCancel(ctx), n)
	}
	if len(out) == 0 {
		return "Delivered."
	}
	return strings.Join(out, " ")
}
