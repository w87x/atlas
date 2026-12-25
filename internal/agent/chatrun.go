package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"strings"
	"time"

	"atlas/internal/llm"
	"atlas/internal/memory"
	"atlas/internal/settings"
	"atlas/internal/tasks"
	"atlas/internal/textutil"
)

// UserMessage is the entry point for everything the user types. If Atlas is
// already working on this conversation the message steers the running turn
// instead of being queued or failing.
func (e *Engine) UserMessage(ctx context.Context, m UserMsg) error {
	m.Text = strings.TrimSpace(m.Text)
	if m.Text == "" && len(m.Images) == 0 {
		return nil
	}
	if m.Channel == "" {
		m.Channel = "web"
	}
	if m.Channel == "web" && m.Topic == BackgroundTopic {
		e.ensureChatRow(ctx, m.Topic, "Background") // the chore chat: exists from its first use
	}
	if m.Channel == "web" && m.Topic == "" {
		e.routeMu.Lock()
		defer e.routeMu.Unlock()
	}
	var mimes []string
	if len(m.Images) > 0 {
		if e.SaveImage == nil {
			return errors.New("image input is not available")
		}
		var err error
		mimes, err = checkUploads(m.Images)
		if err != nil {
			return err
		}
	}
	key := ChatKey(m.Channel, m.Topic)
	d := e.dedupe()
	fp := chatFingerprint(m.Channel, m.Topic, m.Text, m.Images)
	if d.seenFingerprint(fp) {
		// a reconnect replay or an accidental re-send inside the window: ingested once already. A run
		// that has not heard these exact words still hears them — as a steer, once; anything else stays
		// silent: no second row, raw note or run.
		e.mu.Lock()
		ar := e.chatRun[key]
		if ar != nil && !d.foldedInto(key, fp) {
			steerText := m.Text
			if steerText == "" {
				steerText = "(the user sent an image)"
			}
			select {
			case ar.steer <- steerText:
				d.noteFolded(key, fp)
				e.mu.Unlock()
				e.Emit("chat.steered", map[string]any{"key": key})
				return nil
			default:
				e.mu.Unlock()
				return errors.New("too many pending messages; wait for Atlas")
			}
		}
		e.mu.Unlock()
		return nil
	}
	var routedTitle string
	if m.Channel == "web" && m.Topic == "" {
		routing := !e.ChatBusy(key) && !settings.Load(ctx, e.Settings, settings.KeyGeneral, settings.General{}).RoutingOff && strings.TrimSpace(m.Text) != ""
		if routing {
			e.Emit("chat.preparing", map[string]any{"topic": "", "busy": true})
		}
		dest, ok := e.routeMain(ctx, m.Text)
		if routing {
			e.Emit("chat.preparing", map[string]any{"topic": "", "busy": false})
		}
		if ok {
			m.Topic = dest.Topic
			key = ChatKey(m.Channel, m.Topic)
			routedTitle = dest.Title
		}
	}
	var imageIDs []int64
	for i, u := range m.Images {
		name := strings.TrimSpace(u.Name)
		if name == "" {
			name = fmt.Sprintf("image-%d", i+1)
		}
		id, err := e.SaveImage(ctx, name, mimes[i], u.Data)
		if err != nil {
			return err
		}
		imageIDs = append(imageIDs, id)
	}
	if routedTitle != "" {
		e.Emit("chat.routed", map[string]any{"from": "", "to": m.Topic, "project": routedTitle})
	}
	e.mu.Lock()
	working := e.chatRun[key] != nil
	e.mu.Unlock()
	// the user row is never tainted (their own words begin a turn of their own — logChatImages)
	userMsg := e.logChatFull(ctx, "user", "", m.Text, m.Channel, m.Topic, 0, imageIDs, working, false, nil, false)
	e.touchChat(ctx, m.Channel, m.Topic)
	if m.Channel == "web" && m.Topic != "" && m.Text != "" { // a provisional title straight from the first message; a model refines it later
		if r, err := e.DB.Exec(ctx, `UPDATE chats SET title=$2 WHERE topic=$1 AND auto_title AND title=''`, m.Topic, briefText(m.Text, 40)); err == nil && r.RowsAffected() > 0 {
			e.Emit("chats.update", map[string]any{"topic": m.Topic})
		}
	}
	if e.Memory != nil && e.ChatRemembers(ctx, m.Channel, m.Topic) {
		note := m.Text
		if len(imageIDs) > 0 {
			note = strings.TrimSpace(note + fmt.Sprintf(" [%d image(s) attached]", len(imageIDs)))
		}
		_ = e.Memory.AddRaw(ctx, memory.RawMsg{From: "user", To: "Atlas", Channel: m.Channel, Topic: m.Topic, Text: note, Agent: "Atlas"})
	}
	e.mu.Lock()
	if ar := e.chatRun[key]; ar != nil {
		steerText := m.Text
		if steerText == "" {
			steerText = "(the user sent an image)"
		}
		ar.addImages(imageIDs)
		select {
		case ar.steer <- steerText:
			d.noteFolded(key, fp)
			e.mu.Unlock()
			e.Emit("chat.steered", map[string]any{"key": key})
			return nil
		default:
			e.mu.Unlock()
			return errors.New("too many pending messages; wait for Atlas")
		}
	}
	atlas := e.profile(ctx)
	sess, err := e.Sessions.Chat(ctx, atlas.Name, key)
	if err != nil {
		e.mu.Unlock()
		return err
	}
	steer := make(chan string, 32)
	chatCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	ar := &activeRun{steer: steer, started: time.Now(), cancel: cancel}
	ar.Info = RunInfo{ID: e.runSeq.Add(1), Agent: atlas.Name, SessionID: sess.ID, IsChat: true, ChatTopic: m.Topic, ChatChannel: m.Channel}
	e.chatRun[key] = ar
	d.beginFolded(key, fp)
	e.mu.Unlock()
	if m.Channel == "web" {
		e.Emit("chat.preparing", map[string]any{"topic": m.Topic, "busy": true})
	}
	go func() {
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				// a panic must not leave a dead run registered: every later message of this chat
				// would steer into it forever and never be answered
				log.Printf("chat %s panic: %v\n%s", key, r, debug.Stack())
				bg := context.WithoutCancel(chatCtx)
				if taskID := ar.Info.TaskID; taskID != 0 {
					_ = e.Tasks.Finish(bg, taskID, tasks.Failed, "", fmt.Sprintf("panic: %v", r), "", false)
				}
				e.logChat(bg, "system", "", "The assistant hit an internal error and stopped. Your next message starts fresh.", m.Channel, m.Topic, ar.Info.TaskID)
				e.parkSteers(bg, key, ar, sess, m, drain(ar.steer), false)
				e.Emit("chat.preparing", map[string]any{"topic": m.Topic, "busy": false})
			}
		}()
		e.chatLoop(chatCtx, m, imageIDs, key, atlas, sess, ar, userMsg.ID)
	}()
	return nil
}

func (e *Engine) chatLoop(ctx context.Context, m UserMsg, images []int64, key string, atlas *Profile, sess *Session, ar *activeRun, msgID int64) {
	if e.LLM != nil {
		var finish func()
		ctx, finish = e.LLM.BeginInteractive(ctx, atlas.Model, "role:fast")
		defer finish()
	}
	input := m.Text
	if m.Channel == "web" {
		e.Emit("chat.preparing", map[string]any{"topic": m.Topic, "busy": false})
	}
	for {
		// the planner pre-step (see plan.go): one cheap, bounded classification of the message ahead of
		// the main run — talk is noted and forgotten, work gets a plan card before anything has happened.
		var plan Plan
		var planned bool
		if !settings.Load(ctx, e.Settings, settings.KeyGeneral, settings.General{}).PlannerOff {
			plan, planned = e.classify(ctx, input)
		}
		if planned {
			e.Emit("run.plan", map[string]any{"run": ar.Info.ID, "kind": plan.Kind, "title": plan.Title, "steps": plan.Steps})
		}
		task, terr := e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: atlas.Name, Input: input, SessionID: &sess.ID}, true)
		ar.Info.TaskID = task.ID
		ar.Info.Title = task.Title
		if planned && plan.Kind == "task" && plan.Title != "" {
			ar.Info.Title = plan.Title // a task's plan names the run for the activity feeds; run.start carries it below
		}
		ar.task.Store(textutil.Brief(input, 90))
		spec := RunSpec{Profile: atlas, Session: sess, Input: input, InputImages: images, Provenance: "user", Channel: m.Channel, Topic: m.Topic,
			Interactive: true, Steer: ar.steer, Narrate: m.Narrate, Run: ar}
		if planned && plan.Kind == "task" {
			// the plan card the user saw is also the skeleton the model works from: it seeds the
			// step ledger (ledger.go), so the two can never drift apart
			spec.Plan = plan
		}
		if terr == nil {
			spec.Task = &task
		}
		res, err := e.Run(ctx, spec)
		switch {
		case err != nil && errors.Is(err, context.Canceled):
			e.logChat(ctx, "system", "", "Stopped.", m.Channel, m.Topic, task.ID)
			_ = e.Tasks.Finish(ctx, task.ID, tasks.Cancelled, "", "stopped by user", "", false)
		case err != nil:
			e.logChat(ctx, "system", "", "Error: "+err.Error(), m.Channel, m.Topic, task.ID)
			_ = e.Tasks.Finish(ctx, task.ID, tasks.Failed, "", err.Error(), "", false)
		default:
			text := res.Text
			if res.NeedsInput != "" {
				text = res.NeedsInput
			}
			if text == "" {
				text = "(no answer)"
			}
			text = e.embedWebImages(ctx, text, res.Sources, atlas.Name)
			// The "what I remembered" footer rides on the reply row itself, from RunResult.Remembered — the
			// post-budget set of the recall pack, fixed before the iteration loop. Because recall is
			// turn-scoped (computed once, before the loop), this set naturally survives any compaction of
			// the session history that happened mid-run: compaction rewrites what the NEXT turns see, while
			// the pack was already in this turn's prompt — so the footer stays an honest report of what this
			// reply actually leaned on. A turn that recalled nothing logs no footer at all.
			// the reply row carries the run's taint so the merge path can attribute the merged-chat
			// note honestly (chatlog.go, Tainted) — the one chat-log row where it matters.
			e.logChatRemembered(ctx, "agent", atlas.Name, text, m.Channel, m.Topic, task.ID, res.Remembered, res.Tainted)
			e.touchChat(ctx, m.Channel, m.Topic)
			if m.Channel == "web" && m.Topic != "" {
				go e.nameChat(llm.WithBackground(context.WithoutCancel(ctx)), m.Topic) // a title and a project suggestion after the first exchange
			}
			if e.Memory != nil && e.ChatRemembers(ctx, m.Channel, m.Topic) {
				_ = e.Memory.AddRaw(ctx, memory.RawMsg{From: atlas.Name, To: "user", Channel: m.Channel, Topic: m.Topic, Text: text, TaskID: task.ID, Agent: atlas.Name, Tainted: res.Tainted})
			}
			status, reason, question := tasks.Done, "", ""
			if res.NeedsInput != "" {
				status, question = tasks.WaitingInput, res.NeedsInput
			}
			if res.Aborted != "" {
				status, reason = tasks.Partial, res.Aborted
			}
			_ = e.Tasks.Finish(ctx, task.ID, status, text, reason, question, res.Tainted)
			if m.Reply != nil {
				// No footer on Telegram, by choice: Reply carries only the answer text (extending its
				// signature for a dimmed fact list is not worth it), and pushing the recall trail as a
				// second message per turn would be noise on a phone. The footer stays in the chat log —
				// the web view of the very same conversation — where it can be inspected at leisure.
				m.Reply(atlas.Name, text)
			}
		}
		// messages that raced in after the last drain start another turn
		e.mu.Lock()
		left := drain(ar.steer)
		if len(left) == 0 {
			delete(e.chatRun, key)
			e.dedupe().clearFolded(key)
			e.mu.Unlock()
			return
		}
		e.mu.Unlock()
		if ctx.Err() != nil {
			// the run was stopped with messages still queued. They are the user's words and must not
			// vanish with the cancelled context — but a stopped chat stays stopped, so they are
			// parked in the session for the next turn to answer (with the run's taint: the
			// untrusted content the run read is still in scope) instead of restarting it.
			e.parkSteers(context.WithoutCancel(ctx), key, ar, sess, m, left, res.Tainted)
			return
		}
		input = strings.Join(left, "\n\n")
		images = ar.takeImages()
		// the run entry stays registered; a new activeRun id is not needed for steering
	}
}

// parkSteers puts steering messages that can no longer be answered in this turn into the session
// history — the next turn of the conversation sees them — and leaves a line in the chat saying
// where they went, so a message the user watched disappear into the running turn is never silently
// dropped when that turn stops or dies.
func (e *Engine) parkSteers(ctx context.Context, key string, ar *activeRun, sess *Session, m UserMsg, left []string, tainted bool) {
	if len(left) > 0 { // merged into one message: the next turn answers the combined intent
		_, _ = e.Sessions.Append(ctx, sess.ID, Msg{Message: llm.Message{Role: "user", Content: strings.Join(left, "\n\n")}, Provenance: "user", Tainted: tainted})
		noun := "message"
		if len(left) > 1 {
			noun = "messages"
		}
		e.logChat(ctx, "system", "", fmt.Sprintf("(%d %s arrived as this run was stopped — kept for your next message)", len(left), noun), m.Channel, m.Topic, ar.Info.TaskID)
	}
	e.mu.Lock()
	if e.chatRun[key] == ar {
		delete(e.chatRun, key)
		e.dedupe().clearFolded(key)
	}
	e.mu.Unlock()
}

// QuickAsk runs one minimal-context turn: a fresh, never-reused session and no automatic memory recall —
// for a small, self-contained request that doesn't need the conversational/recall overhead of a normal
// chat turn. Unlike UserMessage this is synchronous (blocks until the run finishes) and never steers an
// already-running turn, and it is not interactive: a clarifying question the run can't answer on its own
// surfaces as an error inside that tool call, same as any other non-interactive/background run
// (crons, intents), not a hang. A confirm-required action still raises a normal ask notification (the bell).
func (e *Engine) QuickAsk(ctx context.Context, text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", errors.New("empty request")
	}
	atlas := e.profile(ctx)
	sess, err := e.Sessions.Create(ctx, atlas.Name, "quick", "", 0)
	if err != nil {
		return "", err
	}
	task, terr := e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: atlas.Name, Input: text, SessionID: &sess.ID}, true)
	spec := RunSpec{Profile: atlas, Session: sess, Input: text, Provenance: "user", NoRecall: true, Kind: "quick"}
	if terr == nil {
		spec.Task = &task
	}
	res, err := e.Run(ctx, spec)
	if err != nil {
		if terr == nil {
			_ = e.Tasks.Finish(ctx, task.ID, tasks.Failed, "", err.Error(), "", false)
		}
		return "", err
	}
	out := res.Text
	if res.NeedsInput != "" {
		out = res.NeedsInput
	}
	if out == "" {
		out = "(no answer)"
	}
	if terr == nil {
		_ = e.Tasks.Finish(ctx, task.ID, tasks.Done, out, "", "", res.Tainted)
	}
	return out, nil
}
