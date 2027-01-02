// Package discord connects atlas to Discord: direct messages with the owner,
// a bound server channel whose threads receive agent notices (replies there
// keep the thread's context), pairing and typing indicators.
package discord

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"atlas/internal/agent"
	"atlas/internal/redact"
	"atlas/internal/settings"
	"atlas/internal/tools"
)

// Config is the settings key "discord" (settings.KeyDiscord). It is defined here
// rather than in the settings package because the store is type-parameterised.
type Config struct {
	Enabled bool   `json:"enabled"`
	Token   string `json:"token"`
	// OwnerID is the single allowed user (a Discord user id); everyone else is refused.
	OwnerID string `json:"owner_id"`
	// ChannelID is the bound server channel: agents open a thread in it for each notice topic.
	ChannelID   string `json:"channel_id"`
	PairCode    string `json:"pair_code"` // one-time code to bind the owner
	PairExpires int64  `json:"pair_expires"`
	// MirrorNotices sends agent notices (background results, briefings) to the DM as well as the UI.
	MirrorNotices bool `json:"mirror_notices"`
}

type Bot struct {
	Settings *settings.Store
	Engine   *agent.Engine
	DB       *pgxpool.Pool
	Logf     func(level, source, format string, args ...any)
	// UploadDir is where files the user sends are saved for the agents (the workspace uploads folder); empty: files are not accepted.
	UploadDir string
	// Connect builds the Discord connection for a token and returns the bot's username
	// (tests swap in a fake so no real token is needed).
	Connect func(ctx context.Context, token string) (Conn, string, error)
	// Sim: the runtime sim lane — notices land in the logs instead of the wire
	// and the connection is never dialed.
	Sim bool

	mu        sync.Mutex
	state     string
	lastErr   string
	username  string
	conn      Conn
	dmChannel string
	asks      map[int64]*pendingAsk
	badPairs  int
}

type pendingAsk struct {
	msgID     string // the message that asked
	channelID string
	kind      string // clarify | confirm
}

func (b *Bot) cfg(ctx context.Context) Config {
	return settings.Load(ctx, b.Settings, settings.KeyDiscord, Config{MirrorNotices: true})
}

func (b *Bot) logf(level, format string, args ...any) {
	if b.Logf != nil {
		b.Logf(level, "discord", format, args...)
	}
}

// State reports the connection for the status bar.
func (b *Bot) State() (state, detail string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == "" {
		return "off", "disabled"
	}
	if b.state == "ok" {
		return "ok", "@" + b.username
	}
	return b.state, b.lastErr
}

func (b *Bot) set(state, err string) {
	b.mu.Lock()
	b.state, b.lastErr = state, err
	b.mu.Unlock()
}

// ── connection ──────────────────────────────────────────────────────────────

// scrub keeps the bot token out of errors (they reach logs and the settings UI).
func scrub(token string, err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, form := range []string{strings.TrimSpace(token), strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(token), "Bot "))} {
		if form != "" {
			msg = strings.ReplaceAll(msg, form, "<token>")
		}
	}
	return errors.New(msg)
}

// dial validates a token and hands back a live connection with the bot's username.
func (b *Bot) dial(ctx context.Context, token string) (Conn, string, error) {
	if b.Connect != nil {
		conn, user, err := b.Connect(ctx, token)
		if err != nil {
			return nil, "", scrub(token, err)
		}
		return conn, user, nil
	}
	conn, err := newGoConn(token)
	if err != nil {
		return nil, "", scrub(token, err)
	}
	user, err := conn.me()
	if err != nil {
		conn.Close()
		return nil, "", scrub(token, err)
	}
	return conn, user, nil
}

// Test validates a token and returns the bot's username.
func (b *Bot) Test(ctx context.Context, token string) (string, error) {
	if b.Sim {
		return "atlas-sim", nil
	}
	conn, user, err := b.dial(ctx, token)
	if err != nil {
		return "", err
	}
	conn.Close()
	return user, nil
}

// Run supervises the bot until ctx ends: it re-reads the configuration continuously.
func (b *Bot) Run(ctx context.Context) {
	b.mu.Lock()
	b.asks = map[int64]*pendingAsk{}
	b.mu.Unlock()
	for ctx.Err() == nil {
		c := b.cfg(ctx)
		if !c.Enabled || c.Token == "" {
			b.set("", "")
			b.setConn(nil)
			sleep(ctx, 4*time.Second)
			continue
		}
		conn, user, err := b.dial(ctx, c.Token)
		if err != nil {
			b.set("error", scrub(c.Token, err).Error())
			sleep(ctx, 15*time.Second)
			continue
		}
		b.mu.Lock()
		b.username, b.conn, b.dmChannel = user, conn, ""
		b.mu.Unlock()
		b.set("ok", "")
		b.logf("info", "connected as @%s", user)
		b.serve(ctx, c, conn)
		conn.Close()
		b.setConn(nil)
	}
}

func (b *Bot) setConn(c Conn) {
	b.mu.Lock()
	if b.conn == nil || c == nil || b.conn == c {
		b.conn = c
	}
	b.mu.Unlock()
}

// serve runs the gateway session until ctx ends or the settings change under it.
func (b *Bot) serve(ctx context.Context, c Config, conn Conn) {
	if err := conn.Open(ctx, func(ev Event) { b.handle(ctx, conn, ev) }); err != nil {
		b.set("error", scrub(c.Token, err).Error())
		sleep(ctx, 15*time.Second) // back off, then let the outer loop re-validate the token
		return
	}
	for ctx.Err() == nil {
		sleep(ctx, 10*time.Second)
		if n := b.cfg(ctx); !n.Enabled || n.Token != c.Token {
			return
		}
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// ── pairing ──────────────────────────────────────────────────────────────────

// pairTTL is how long a pairing code works; maxBadPairs wrong guesses burn the code (6 digits are guessable
// by a determined stranger who knows the bot's username).
const (
	pairTTL     = 10 * time.Minute
	maxBadPairs = 5
)

// NewPairCode generates and stores a one-time pairing code.
func (b *Bot) NewPairCode(ctx context.Context) (string, error) {
	n, _ := rand.Int(rand.Reader, big.NewInt(900000))
	code := strconv.Itoa(int(n.Int64()) + 100000)
	c := b.cfg(ctx)
	c.PairCode, c.PairExpires = code, time.Now().Add(pairTTL).Unix()
	b.mu.Lock()
	b.badPairs = 0
	b.mu.Unlock()
	return code, b.Settings.Set(ctx, settings.KeyDiscord, c)
}

// pairCmd recognises "pair <code>" or "/pair <code>" (Discord has no /start).
// "pair" with no code is a question about pairing, not a guess.
func pairCmd(text string) (code string, hasCode, isPair bool) {
	f := strings.Fields(text)
	if len(f) == 0 || !strings.EqualFold(strings.TrimPrefix(f[0], "/"), "pair") {
		return "", false, false
	}
	if len(f) == 2 {
		return f[1], true, true
	}
	return "", false, true
}

// ── messages ────────────────────────────────────────────────────────────────

// handle is what a Discord message becomes: a pairing, a channel binding, or a
// chat turn (with pictures and files) in the DM or a thread of the bound channel.
func (b *Bot) handle(ctx context.Context, conn Conn, ev Event) {
	c := b.cfg(ctx)
	if ev.Bot || ev.AuthorID == "" || ev.ChannelID == "" {
		return
	}
	text := strings.TrimSpace(ev.Text)
	reply := func(t string) { _, _ = b.send(ctx, conn, ev.ChannelID, t, ev.ID) }

	// pairing: "pair <code>" from anyone while a code is pending
	if code, hasCode, isPair := pairCmd(text); isPair {
		if hasCode && c.PairCode != "" {
			switch {
			case time.Now().Unix() > c.PairExpires:
				c.PairCode = ""
				_ = b.Settings.Set(ctx, settings.KeyDiscord, c)
			case code == c.PairCode:
				c.OwnerID, c.PairCode, c.PairExpires = ev.AuthorID, "", 0
				_ = b.Settings.Set(ctx, settings.KeyDiscord, c)
				reply("Paired ✔ — I'm Atlas. Talk to me here; I'll also drop notices for you.")
				b.logf("info", "paired with Discord user %s", ev.AuthorID)
			default:
				b.mu.Lock()
				b.badPairs++
				burnt := b.badPairs >= maxBadPairs
				b.mu.Unlock()
				if burnt {
					c.PairCode = ""
					_ = b.Settings.Set(ctx, settings.KeyDiscord, c)
					b.logf("warn", "pairing code burnt after %d wrong guesses (last from Discord user %s)", maxBadPairs, ev.AuthorID)
				}
			}
			return
		}
		if c.OwnerID == "" {
			reply("This atlas instance is not paired yet. Generate a pairing code in the web UI (Settings → Discord) and send `pair <code>` here.")
			return
		}
	}
	if c.OwnerID == "" || ev.AuthorID != c.OwnerID {
		return // single-user: everyone else is ignored silently
	}
	// bind the notices channel: "setchannel" sent in the server channel agents should use
	if f := strings.Fields(text); len(f) == 1 && strings.EqualFold(strings.TrimPrefix(f[0], "/"), "setchannel") {
		if ev.GuildID == "" {
			reply("Send that in the server channel agents should use — I open a thread there for each subject.")
			return
		}
		ch := ev.ChannelID
		if ev.ParentID != "" { // sent inside a thread: bind the channel it lives in
			ch = ev.ParentID
		}
		c.ChannelID = ch
		_ = b.Settings.Set(ctx, settings.KeyDiscord, c)
		reply("Channel bound. Agents open a thread per subject here; your replies in a thread keep its context.")
		b.logf("info", "notices channel bound to %s", ch)
		return
	}
	// which chat does this message belong to? (a topic string: the DM channel, the bound channel, or a thread in it)
	var topic string
	switch {
	case ev.DM:
		topic = ev.ChannelID
	case c.ChannelID != "" && (ev.ChannelID == c.ChannelID || ev.ParentID == c.ChannelID):
		topic = ev.ChannelID
	default:
		return // not the configured channel
	}

	if out, ok := b.Engine.RunCommand(ctx, "discord", topic, text); ok {
		reply(out)
		return
	}
	ups, perr := b.pictures(ctx, conn, ev)
	if perr != nil {
		reply("⚠ I could not fetch that picture: " + perr.Error())
		return
	}
	note, isFile, ferr := b.attachments(ctx, conn, ev)
	if ferr != nil {
		reply("⚠ I could not take that file: " + ferr.Error())
		return
	}
	if isFile {
		if text == "" {
			text = "Please have a look at this file."
		}
		text += "\n\n" + note
	}
	if text == "" && len(ups) == 0 {
		reply("I can read text messages, pictures and files (voice messages not yet).")
		return
	}

	// an answer to a pending clarification?
	if id, ok := b.matchAsk(ev); ok {
		if b.Engine.AnswerAsk(id, text) {
			return
		}
	}
	// typing indicator while Atlas works
	go func() {
		for i := 0; i < 150; i++ {
			_ = conn.Typing(ctx, ev.ChannelID)
			sleep(ctx, 4*time.Second)
			if !b.Engine.ChatBusy(agent.ChatKey("discord", topic)) {
				return
			}
		}
	}()
	err := b.Engine.UserMessage(ctx, agent.UserMsg{Text: text, Images: ups, Channel: "discord", Topic: topic, Reply: func(ag, t string) { reply(t) }})
	if err != nil {
		reply("⚠ " + err.Error())
	}
}

func (b *Bot) matchAsk(ev Event) (int64, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var only int64
	n := 0
	for id, a := range b.asks {
		if ev.Reference != "" && ev.Reference == a.msgID && ev.ChannelID == a.channelID {
			return id, true // an explicit reply answers any ask, confirm or clarify (v1 asks are plain text)
		}
		if a.kind == "clarify" && ev.DM && a.channelID == ev.ChannelID { // in the DM one pending clarification is unambiguous
			only, n = id, n+1
		}
	}
	if n == 1 {
		return only, true
	}
	return 0, false
}

// pictures collects the images of a message (Discord sends several attachments per message).
func (b *Bot) pictures(ctx context.Context, conn Conn, ev Event) ([]agent.Upload, error) {
	var ups []agent.Upload
	for _, a := range ev.Attachments {
		if !strings.HasPrefix(a.MIME, "image/") {
			continue
		}
		if a.Size > agent.MaxUploadBytes {
			return nil, fmt.Errorf("that image is larger than %d MB", agent.MaxUploadBytes>>20)
		}
		if len(ups) == agent.MaxUploads {
			return nil, fmt.Errorf("at most %d images per message", agent.MaxUploads)
		}
		data, err := conn.Download(ctx, a.URL, agent.MaxUploadBytes)
		if err != nil {
			return nil, err
		}
		name := a.Name
		if name == "" {
			name = "discord-image.png"
		}
		ups = append(ups, agent.Upload{Name: name, Data: data})
	}
	return ups, nil
}

// maxDiscordFile is what a bot may upload to Discord.
const maxDiscordFile = 25 << 20

// attachments saves a document that is not a picture (PDF, Office file, text, archive…) in the
// workspace and returns the note that tells the agents where it is. ok is false when the message
// carries no such document. Voice messages (audio attachments) are ignored this round.
func (b *Bot) attachments(ctx context.Context, conn Conn, ev Event) (note string, ok bool, err error) {
	var ups []agent.Upload
	for _, a := range ev.Attachments {
		if strings.HasPrefix(a.MIME, "image/") || strings.HasPrefix(a.MIME, "audio/") {
			continue
		}
		if b.UploadDir == "" {
			return "", true, errors.New("files are not enabled here")
		}
		if a.Size > maxDiscordFile {
			return "", true, fmt.Errorf("that file is larger than %d MB, which is all Discord lets a bot upload", maxDiscordFile>>20)
		}
		data, err := conn.Download(ctx, a.URL, maxDiscordFile)
		if err != nil {
			return "", true, err
		}
		ups = append(ups, agent.Upload{Name: a.Name, Data: data})
	}
	if len(ups) == 0 {
		return "", false, nil
	}
	notes, err := agent.WriteUploads(filepath.Join(b.UploadDir, "dc-"+time.Now().Format("20060102-150405.000")), ups)
	if err != nil {
		return "", true, err
	}
	return agent.AttachNote(notes), true, nil
}

// ── sending ──────────────────────────────────────────────────────────────────

// mediaRe finds the markers agents put in replies for generated media ([audio:12], [image:12]).
var mediaRe = regexp.MustCompile(`\[(audio|image):(\d+)\]`)

type mediaRef struct {
	kind string
	id   int64
}

// splitMedia removes media markers from text and returns them in order.
func splitMedia(text string) (string, []mediaRef) {
	var refs []mediaRef
	for _, m := range mediaRe.FindAllStringSubmatch(text, -1) {
		id, _ := strconv.ParseInt(m[2], 10, 64)
		refs = append(refs, mediaRef{m[1], id})
	}
	if refs == nil {
		return text, nil
	}
	return strings.TrimSpace(mediaRe.ReplaceAllString(text, "")), refs
}

// send delivers text to a channel, split Discord-sized, media markers turned into attachments.
func (b *Bot) send(ctx context.Context, conn Conn, channelID, text, replyTo string) (string, error) {
	text, media := splitMedia(text)
	var last string
	if text == "" && len(media) > 0 {
		for _, m := range media {
			if err := b.sendMedia(ctx, conn, channelID, m); err != nil {
				b.logf("warn", "cannot send %s %d: %v", m.kind, m.id, err)
			}
		}
		return "", nil
	}
	defer func() { // the media follows the words
		for _, m := range media {
			if err := b.sendMedia(ctx, conn, channelID, m); err != nil {
				b.logf("warn", "cannot send %s %d: %v", m.kind, m.id, err)
			}
		}
	}()
	for i, part := range Split(ToDiscord(text), 1900) {
		if part == "" {
			continue
		}
		ref := replyTo
		if i > 0 {
			ref = "" // only the first part is a reply
		}
		id, err := conn.Send(ctx, channelID, part, ref)
		if err != nil {
			return last, err
		}
		last = id
	}
	return last, nil
}

// sendMedia delivers a stored artifact as a file attachment.
func (b *Bot) sendMedia(ctx context.Context, conn Conn, channelID string, ref mediaRef) error {
	if b.DB == nil {
		return errors.New("no database")
	}
	var name, mime, path string
	if err := b.DB.QueryRow(ctx, `SELECT name,mime,path FROM artifacts WHERE id=$1`, ref.id).Scan(&name, &mime, &path); err != nil {
		return fmt.Errorf("artifact %d not found", ref.id)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(data) > maxDiscordFile {
		return fmt.Errorf("%s is too large to send (%d MB)", name, len(data)>>20)
	}
	_ = mime // Discord shows the file as-is; only the name matters
	return conn.SendFile(ctx, channelID, name, data, "")
}

// ── sink ────────────────────────────────────────────────────────────────────

func (b *Bot) active(ctx context.Context) (Config, Conn, bool) {
	c := b.cfg(ctx)
	b.mu.Lock()
	conn, state := b.conn, b.state
	b.mu.Unlock()
	return c, conn, c.Enabled && c.Token != "" && c.OwnerID != "" && conn != nil && state == "ok"
}

// Notice delivers an agent-initiated message to the DM or to a named thread.
func (b *Bot) Notice(ctx context.Context, n agent.Notice) { _, _ = b.Deliver(ctx, n) }

// Deliver is Notice that says what actually happened, so an agent asking for a topic is told the truth: where the
// message went, or why it did not go where it was asked to.
func (b *Bot) Deliver(ctx context.Context, n agent.Notice) (string, error) {
	if b.Sim { // the sim lane's channel: the notice lands in the logs
		b.logf("info", "notice (simulated) %s: %s", n.Agent, n.Text)
		return "discord (simulated)", nil
	}
	c, conn, ok := b.active(ctx)
	if !ok {
		return "", fmt.Errorf("%w: Discord is disabled, has no owner set, or the bot is offline", agent.ErrSinkInactive)
	}
	prefix := ""
	if n.Level == "attention" || n.Level == "warning" || n.Level == "error" {
		prefix = map[string]string{"attention": "🟠 ", "warning": "🟡 ", "error": "🔴 "}[n.Level]
	}
	text := fmt.Sprintf("%s**%s:** %s", prefix, n.Agent, n.Text)
	text, _ = redact.Secrets(text) // a message to Discord leaves the machine: no keys or passwords in it
	why := ""
	switch strings.ToLower(strings.TrimSpace(n.Topic)) { // a model writing "None" for "no topic" must not get a thread called None
	case "none", "null", "nil", "n/a", "-":
		n.Topic = ""
	}
	if n.Topic != "" && c.ChannelID != "" {
		threadID, err := b.thread(ctx, conn, c, n.Topic, n.Agent, n.Text)
		if err == nil {
			_, serr := b.send(ctx, conn, threadID, text, "")
			if serr != nil && unknownChannel(serr) {
				// the thread was deleted in Discord behind atlas's back: forget it, make it again, and send once more
				_, _ = b.DB.Exec(ctx, `DELETE FROM discord_topics WHERE thread_id=$1`, threadID)
				if t2, terr := b.thread(ctx, conn, c, n.Topic, n.Agent, n.Text); terr == nil {
					threadID = t2
					_, serr = b.send(ctx, conn, threadID, text, "")
				}
			}
			if serr == nil {
				b.Engine.NoteToChat(ctx, agent.ChatKey("discord", threadID), n.Agent, n.Text)
				return fmt.Sprintf("Delivered to the Discord thread %q.", n.Topic), nil
			}
			why = fmt.Sprintf("could not post in thread %q: %v", n.Topic, serr)
			b.logf("warn", "thread send failed: %v", serr)
		} else {
			why = fmt.Sprintf("could not open thread %q: %v", n.Topic, err)
			b.logf("warn", "cannot open thread %q: %v", n.Topic, err)
		}
		text = fmt.Sprintf("[%s] %s", n.Topic, text) // fall back to the DM
	} else if n.Topic != "" {
		why = "no Discord channel is configured, so threads are unavailable"
		text = fmt.Sprintf("[%s] %s", n.Topic, text)
	}
	if !c.MirrorNotices {
		if why != "" {
			return "", errors.New("NOT delivered: " + why + " (and DM mirroring of notices is off)")
		}
		return "Not sent: mirroring notices to Discord is switched off.", nil
	}
	dm, err := b.dm(ctx, conn, c)
	if err != nil {
		return "", fmt.Errorf("NOT delivered: %s%v", map[bool]string{true: why + "; DM failed too: "}[why != ""], err)
	}
	if _, err := b.send(ctx, conn, dm, text, ""); err != nil {
		return "", fmt.Errorf("NOT delivered: %s%v", map[bool]string{true: why + "; DM failed too: "}[why != ""], err)
	}
	b.Engine.NoteToChat(ctx, agent.ChatKey("discord", dm), n.Agent, n.Text)
	if why != "" {
		return "Sent to the owner's DM instead of the thread, because " + why + ".", nil
	}
	return "Delivered to the Discord DM.", nil
}

// dm resolves (and remembers) the owner's DM channel.
func (b *Bot) dm(ctx context.Context, conn Conn, c Config) (string, error) {
	b.mu.Lock()
	ch := b.dmChannel
	b.mu.Unlock()
	if ch != "" {
		return ch, nil
	}
	ch, err := conn.DM(ctx, c.OwnerID)
	if err != nil {
		return "", err
	}
	b.mu.Lock()
	b.dmChannel = ch
	b.mu.Unlock()
	return ch, nil
}

// Topics lists the threads agents opened in the bound channel (the settings page).
func (b *Bot) Topics(ctx context.Context, limit int) ([]map[string]any, error) {
	rows, err := b.DB.Query(ctx, `SELECT channel_id, thread_id, name, purpose, created_by FROM discord_topics ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var channelID, threadID, name, purpose, by string
		if rows.Scan(&channelID, &threadID, &name, &purpose, &by) == nil {
			out = append(out, map[string]any{"channel_id": channelID, "thread_id": threadID, "name": name, "purpose": purpose, "created_by": by})
		}
	}
	return out, rows.Err()
}

// thread finds or opens a public thread by name in the bound channel.
// RemoveTopic releases one (a scheduler or intent giving up its own thread —
// see how telegram's RemoveTopic is used by the scheduler).
func (b *Bot) thread(ctx context.Context, conn Conn, c Config, name, by, purpose string) (string, error) {
	name = strings.TrimSpace(name)
	if r := []rune(name); len(r) > 90 {
		name = string(r[:90])
	}
	var threadID string
	err := b.DB.QueryRow(ctx, `SELECT thread_id FROM discord_topics WHERE channel_id=$1 AND lower(name)=lower($2)`, c.ChannelID, name).Scan(&threadID)
	if err == nil {
		return threadID, nil
	}
	id, err := conn.Thread(ctx, c.ChannelID, name)
	if err != nil {
		switch m := strings.ToLower(err.Error()); {
		case strings.Contains(m, "missing permissions"):
			err = fmt.Errorf("%w — give the bot the “Create Public Threads” permission in that channel", err)
		case unknownChannel(err):
			err = fmt.Errorf("%w — the bound channel is no longer visible to the bot (rebind it with `setchannel`)", err)
		}
		return "", err
	}
	if len([]rune(purpose)) > 300 {
		purpose = string([]rune(purpose)[:300])
	}
	_, _ = b.DB.Exec(ctx, `INSERT INTO discord_topics(channel_id,thread_id,name,purpose,created_by) VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, c.ChannelID, id, name, purpose, by)
	return id, nil
}

// RemoveTopic deletes a thread in the bound channel and forgets it here. forgetOnly leaves Discord
// alone: for a thread already deleted by hand, or one the bot may no longer delete. A thread Discord
// says does not exist counts as already gone.
func (b *Bot) RemoveTopic(ctx context.Context, threadID string, forgetOnly bool) error {
	if !forgetOnly {
		_, conn, ok := b.active(ctx)
		if !ok || conn == nil {
			return errors.New("the bot is not connected to Discord right now — use “forget” to drop it from the list only")
		}
		if err := conn.DeleteThread(ctx, threadID); err != nil && !unknownChannel(err) {
			if strings.Contains(strings.ToLower(err.Error()), "missing permissions") {
				return fmt.Errorf("%w — the bot needs the “Manage Threads” permission in that channel", err)
			}
			return err
		}
	}
	_, err := b.DB.Exec(ctx, `DELETE FROM discord_topics WHERE thread_id=$1`, threadID)
	return err
}

// AskUser presents a question or confirmation in the DM. v1 is a plain text question:
// the owner replies to the message (or, in the DM, answers the one pending clarification).
func (b *Bot) AskUser(ctx context.Context, id int64, ag string, q tools.Question) {
	c, conn, ok := b.active(ctx)
	if !ok {
		return
	}
	text := fmt.Sprintf("❓ **%s** asks:\n%s", ag, q.Text)
	if q.Args != "" {
		text += "\n`" + q.Args + "`"
	}
	if len(q.Options) > 0 {
		text += "\nOptions: " + strings.Join(q.Options, " · ")
	}
	text += "\n(reply to this message with your answer)"
	dm, err := b.dm(ctx, conn, c)
	if err != nil {
		return
	}
	msgID, err := b.send(ctx, conn, dm, text, "")
	if err != nil {
		return
	}
	kind := "clarify"
	if q.Kind == "confirm" {
		kind = "confirm"
	}
	b.mu.Lock()
	b.asks[id] = &pendingAsk{msgID: msgID, channelID: dm, kind: kind}
	b.mu.Unlock()
	go func() { // forget once resolved
		for i := 0; i < 720; i++ {
			sleep(ctx, 5*time.Second)
			resolved := true
			for _, p := range b.Engine.PendingAsks() {
				if p["id"].(int64) == id {
					resolved = false
				}
			}
			if resolved {
				break
			}
		}
		b.mu.Lock()
		delete(b.asks, id)
		b.mu.Unlock()
	}()
}
