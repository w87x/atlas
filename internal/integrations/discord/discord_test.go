package discord

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"atlas/internal/agent"
	"atlas/internal/db"
	"atlas/internal/memory"
	"atlas/internal/settings"
	"atlas/internal/tasks"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// fakeConn is a scriptable Discord connection: tests push Events, the fake
// records what the bot sent. No token, no network.
type fakeConn struct {
	mu       sync.Mutex
	handle   func(Event)
	sent     []string // "channel|text|replyTo"
	files    []string // "channel|name|bytes|text"
	threads  []string // "channel|name|id"
	dms      []string
	typed    []string
	download map[string][]byte
	failSend map[string]error // channel → error
}

func (f *fakeConn) Open(ctx context.Context, handle func(Event)) error {
	f.mu.Lock()
	f.handle = handle
	f.mu.Unlock()
	return nil
}

func (f *fakeConn) Close() {}

// push delivers a message to the bot as the gateway would.
func (f *fakeConn) push(ev Event) {
	f.mu.Lock()
	h := f.handle
	f.mu.Unlock()
	if h != nil {
		h(ev)
	}
}

func (f *fakeConn) Send(ctx context.Context, channelID, text, replyTo string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failSend[channelID]; err != nil {
		return "", err
	}
	f.sent = append(f.sent, channelID+"|"+text+"|"+replyTo)
	return fmt.Sprint(1000 + len(f.sent)), nil
}

func (f *fakeConn) SendFile(ctx context.Context, channelID, name string, data []byte, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files = append(f.files, fmt.Sprintf("%s|%s|%d|%s", channelID, name, len(data), text))
	return nil
}

func (f *fakeConn) Typing(ctx context.Context, channelID string) error {
	f.mu.Lock()
	f.typed = append(f.typed, channelID)
	f.mu.Unlock()
	return nil
}

func (f *fakeConn) Thread(ctx context.Context, channelID, name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := fmt.Sprintf("T%d", 100+len(f.threads)+1)
	f.threads = append(f.threads, channelID+"|"+name+"|"+id)
	return id, nil
}

func (f *fakeConn) DeleteThread(ctx context.Context, threadID string) error {
	if threadID == "T403" {
		return errors.New("HTTP 403 Forbidden, {\"message\": \"Missing Permissions\", \"code\": 50013}")
	}
	return nil
}

func (f *fakeConn) DM(ctx context.Context, userID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dms = append(f.dms, userID)
	return "D" + userID, nil
}

func (f *fakeConn) Download(ctx context.Context, url string, limit int64) ([]byte, error) {
	f.mu.Lock()
	data := f.download[url]
	f.mu.Unlock()
	return data, nil
}

func (f *fakeConn) sentTexts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sent...)
}

func (f *fakeConn) sawSent(sub string) bool {
	for _, s := range f.sentTexts() {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// dm builds a direct-message event from a user.
func dm(id, from, text string, attachments ...Attachment) Event {
	return Event{ID: id, ChannelID: "D" + from, AuthorID: from, DM: true, Text: text, Attachments: attachments}
}

// inThread builds an event for a message in a thread of the bound channel.
func inThread(id, thread, parent, from, text string) Event {
	return Event{ID: id, ChannelID: thread, GuildID: "G1", ParentID: parent, AuthorID: from, Text: text}
}

// inChannel builds an event for a top-level message in the bound channel.
func inChannel(id, channel, from, text string) Event {
	return Event{ID: id, ChannelID: channel, GuildID: "G1", AuthorID: from, Text: text}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 300; i++ {
		if cond() {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// newBot wires a full engine (fake LLM) and a bot served by the fake connection.
func newBot(t *testing.T, d *db.DB, fakeLLM *testutil.FakeLLM, fc *fakeConn) (*agent.Engine, *settings.Store, *Bot) {
	t.Helper()
	r, st := testutil.Setup(t, d, fakeLLM)
	e := agent.NewEngine(agent.Deps{DB: d.Pool, LLM: r, Tools: tools.NewRegistry(d.Pool), Sessions: agent.NewSessionStore(d.Pool),
		Tasks: tasks.NewStore(d.Pool), Memory: memory.New(d.Pool, r, st), Settings: st})
	bot := &Bot{Settings: st, Engine: e, DB: d.Pool,
		Connect: func(ctx context.Context, token string) (Conn, string, error) { return fc, "assistant_bot", nil }}
	return e, st, bot
}

// The whole flow: a stranger is ignored, the pairing code binds the owner, DMs become chat,
// notices open threads in the bound channel, and replies inside a thread keep its context.
func TestPairingChatAndThreads(t *testing.T) {
	d := testutil.DB(t)
	fakeLLM := testutil.NewFakeLLM(t)
	fc := &fakeConn{}
	e, st, bot := newBot(t, d, fakeLLM, fc)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = st.Set(ctx, settings.KeyDiscord, Config{Enabled: true, Token: "TOKEN", PairCode: "123456",
		PairExpires: time.Now().Add(time.Minute).Unix(), ChannelID: "C1", MirrorNotices: true})
	e.Sinks = append(e.Sinks, bot)
	go bot.Run(ctx)

	waitFor(t, "connection", func() bool { s, _ := bot.State(); return s == "ok" })

	// a stranger is ignored; the right code pairs the owner
	fc.push(dm("2", "999", "hello?"))
	fc.push(dm("3", "5", "pair 123456"))
	waitFor(t, "pairing", func() bool { return fc.sawSent("Paired") })
	if c := bot.cfg(ctx); c.OwnerID != "5" || c.PairCode != "" {
		t.Fatalf("pairing state: %+v", c)
	}
	if fc.sawSent("D999|") {
		t.Fatal("must not talk to strangers")
	}

	// DM → Atlas → reply
	fakeLLM.Handler = func(req map[string]any, call int) testutil.Reply {
		return testutil.Reply{Content: "Hi **there**, friend"}
	}
	fc.push(dm("4", "5", "hello Atlas"))
	waitFor(t, "DM reply", func() bool { return fc.sawSent("D5|Hi **there**, friend|4") })

	// an agent drops a message into a named thread: the thread is opened and remembered
	e.Notify(ctx, agent.Notice{Agent: "Scout", Text: "Milk dropped to 0.99 at ShopB", Topic: "Price watch"})
	waitFor(t, "thread message", func() bool { return fc.sawSent("T101|") })
	var name, by string
	if err := d.QueryRow(ctx, `SELECT name, created_by FROM discord_topics WHERE thread_id='T101'`).Scan(&name, &by); err != nil || name != "Price watch" || by != "Scout" {
		t.Fatalf("thread row: %q %q %v", name, by, err)
	}

	// replying inside the thread reaches Atlas with the notice as context
	fakeLLM.Handler = func(req map[string]any, call int) testutil.Reply {
		var all strings.Builder
		for _, m := range req["messages"].([]any) {
			c, _ := m.(map[string]any)["content"].(string)
			all.WriteString(c + "\n")
		}
		if strings.Contains(all.String(), "Milk dropped to 0.99") {
			return testutil.Reply{Content: "Yes — ShopB now has milk at 0.99."}
		}
		return testutil.Reply{Content: "no context!"}
	}
	fc.push(inThread("5", "T101", "C1", "5", "where was that cheap milk?"))
	waitFor(t, "thread reply", func() bool { return fc.sawSent("T101|Yes — ShopB now has milk at 0.99.") })

	// a message in a channel the bot was never bound to is ignored, not guessed at
	before := len(fc.sentTexts())
	fc.push(inChannel("6", "C9", "5", "hello from a random channel"))
	waitFor(t, "silence", func() bool { return !e.ChatBusy(agent.ChatKey("discord", "C9")) })
	if len(fc.sentTexts()) != before {
		t.Fatalf("a foreign channel must be ignored: %v", fc.sentTexts())
	}

	// "setchannel" in a guild channel rebinds the notices channel
	fc.push(inChannel("7", "C9", "5", "setchannel"))
	waitFor(t, "rebind", func() bool { return fc.sawSent("Channel bound") })
	if c := bot.cfg(ctx); c.ChannelID != "C9" {
		t.Fatalf("channel rebinding: %+v", c)
	}
}

func TestFormat(t *testing.T) {
	got := ToDiscord("# Title\n## Sub\nplain `code` and **bold** and [link](https://x.y/z)\n- item")
	for _, want := range []string{"**Title**", "**Sub**", "`code`", "**bold**", "[link](https://x.y/z)", "- item"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	long := strings.Repeat("line of text\n", 500)
	for _, p := range Split(long, 1900) {
		if len([]rune(p)) > 1900 {
			t.Fatal("split too long")
		}
	}
}

// A pairing code is short-lived and burns after a handful of wrong guesses, so a stranger who knows
// the bot's username cannot walk through the 6-digit space. A slash prefix works too.
func TestPairingCodeExpiresAndBurns(t *testing.T) {
	d := testutil.DB(t)
	fc := &fakeConn{}
	_, st, bot := newBot(t, d, testutil.NewFakeLLM(t), fc)
	ctx := context.Background()
	handle := func(from, text string) {
		bot.handle(ctx, fc, dm("1", from, text))
	}

	// expired code: refused even when correct
	_ = st.Set(ctx, settings.KeyDiscord, Config{Enabled: true, Token: "TOKEN", PairCode: "123456", PairExpires: time.Now().Add(-time.Minute).Unix()})
	handle("5", "pair 123456")
	if c := bot.cfg(ctx); c.OwnerID != "" || c.PairCode != "" {
		t.Fatalf("an expired code must not pair (and is cleared): %+v", c)
	}
	// wrong guesses burn a live code
	code, _ := bot.NewPairCode(ctx)
	for i := 0; i < maxBadPairs; i++ {
		handle("999", "pair 000000")
	}
	handle("999", "pair "+code)
	if c := bot.cfg(ctx); c.OwnerID != "" {
		t.Fatalf("a burnt code must not pair, even with the right digits afterwards: %+v", c)
	}
	// "pair" without a code asks about pairing, it is not a guess
	code, _ = bot.NewPairCode(ctx)
	handle("5", "pair")
	if c := bot.cfg(ctx); c.PairCode == "" {
		t.Fatal("a bare “pair” must not burn the live code")
	}
	handle("5", "pair "+code)
	if c := bot.cfg(ctx); c.OwnerID != "5" {
		t.Fatalf("the untouched code must still pair: %+v", c)
	}
	// a fresh code still works for the real owner
	code, _ = bot.NewPairCode(ctx)
	handle("5", "/pair "+code)
	if c := bot.cfg(ctx); c.OwnerID != "5" {
		t.Fatalf("a fresh code must pair (also with a slash): %+v", c)
	}
}

// A stranger asking to pair while no code is pending is told how; once paired, strangers are silent.
func TestStrangersAreRefusedPolitely(t *testing.T) {
	d := testutil.DB(t)
	fc := &fakeConn{}
	_, st, bot := newBot(t, d, testutil.NewFakeLLM(t), fc)
	ctx := context.Background()
	bot.handle(ctx, fc, dm("1", "999", "pair 123456"))
	if !fc.sawSent("not paired yet") {
		t.Fatalf("an unpaired stranger is told how to pair: %v", fc.sentTexts())
	}
	_ = st.Set(ctx, settings.KeyDiscord, Config{Enabled: true, Token: "TOKEN", OwnerID: "5"})
	fc.mu.Lock()
	fc.sent = nil
	fc.mu.Unlock()
	bot.handle(ctx, fc, dm("2", "999", "pair 123456"))
	bot.handle(ctx, fc, dm("3", "999", "hello?"))
	if len(fc.sentTexts()) != 0 {
		t.Fatalf("once paired, strangers are ignored silently: %v", fc.sentTexts())
	}
}

func TestErrorsNeverContainTheBotToken(t *testing.T) {
	bot := &Bot{Connect: func(ctx context.Context, token string) (Conn, string, error) {
		return nil, "", fmt.Errorf("dial wss://gateway/?token=%s: handshake failed", token)
	}}
	_, err := bot.Test(context.Background(), "123:SECRET-TOKEN")
	if err == nil || strings.Contains(err.Error(), "SECRET-TOKEN") {
		t.Fatalf("token leaked into the error: %v", err)
	}
}

// A picture sent to the bot reaches Atlas as a picture (the message text is its caption), a document
// lands in the workspace with a note, and refusals are explained to the user.
func TestAttachmentsReachAtlas(t *testing.T) {
	d := testutil.DB(t)
	fakeLLM := testutil.NewFakeLLM(t)
	fc := &fakeConn{download: map[string][]byte{
		"https://cdn/x.jpg": append([]byte("\xff\xd8\xff\xe0"), []byte("jpeg-ish bytes")...),
		"https://cdn/n.pdf": []byte("%PDF-1.4 fake"),
	}}
	e, st, bot := newBot(t, d, fakeLLM, fc)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stored := map[int64][]byte{}
	e.SaveImage = func(_ context.Context, name, mime string, data []byte) (int64, error) {
		id := int64(len(stored) + 1)
		stored[id] = data
		return id, nil
	}
	e.LoadImage = func(_ context.Context, id int64) (string, []byte, error) { return "image/jpeg", stored[id], nil }
	imageParts := 0
	fakeLLM.Handler = func(req map[string]any, call int) testutil.Reply {
		for _, m := range req["messages"].([]any) {
			if parts, ok := m.(map[string]any)["content"].([]any); ok {
				for _, p := range parts {
					if p.(map[string]any)["type"] == "image_url" {
						imageParts++
					}
				}
			}
		}
		return testutil.Reply{Content: "Nice photo."}
	}
	_ = st.Set(ctx, settings.KeyDiscord, Config{Enabled: true, Token: "TOKEN", OwnerID: "5"})
	bot.UploadDir = t.TempDir()
	go bot.Run(ctx)
	waitFor(t, "connection", func() bool { s, _ := bot.State(); return s == "ok" })

	// a picture with the words as its text
	fc.push(dm("1", "5", "what is this?", Attachment{ID: "a1", URL: "https://cdn/x.jpg", Name: "x.jpg", MIME: "image/jpeg", Size: 15}))
	waitFor(t, "reply to the photo", func() bool { return fc.sawSent("Nice photo") })
	if imageParts != 1 {
		t.Fatalf("Atlas must have received the picture, image parts seen: %d", imageParts)
	}
	hist, _ := e.ChatHistory(ctx, "discord", "D5", 10)
	if len(hist) == 0 || hist[0].Text != "what is this?" || len(hist[0].Images) != 1 {
		t.Fatalf("chat log: %+v", hist)
	}

	// a document that is not an image: it lands in the workspace and Atlas is told where
	fc.push(dm("2", "5", "summarise this", Attachment{ID: "a2", URL: "https://cdn/n.pdf", Name: "../notes.pdf", MIME: "application/pdf", Size: 13}))
	waitFor(t, "the file reaches Atlas", func() bool {
		h, _ := e.ChatHistory(ctx, "discord", "D5", 10)
		for _, m := range h {
			if strings.Contains(m.Text, "summarise this") && strings.Contains(m.Text, "Attached (already on disk") {
				return true
			}
		}
		return false
	})
	if len(stored) != 1 {
		t.Fatal("a PDF must not be stored as a picture")
	}
	var saved string
	_ = filepath.Walk(bot.UploadDir, func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			saved = p
		}
		return nil
	})
	if got, _ := os.ReadFile(saved); !strings.HasSuffix(saved, "/notes.pdf") || string(got) != "%PDF-1.4 fake" || !strings.Contains(saved, "/dc-") {
		t.Fatalf("saved as %q (%q): the client-supplied name must not escape the folder", saved, got)
	}

	// too large to take: explained, nothing saved
	fc.push(dm("3", "5", "big one", Attachment{ID: "a3", URL: "https://cdn/big.zip", Name: "huge.zip", MIME: "application/zip", Size: maxDiscordFile + 1}))
	waitFor(t, "size notice", func() bool { return fc.sawSent("larger than 25 MB") })

	// voice messages are ignored this round: a voice-only message says what the bot can read
	fc.push(dm("4", "5", "", Attachment{ID: "a4", URL: "https://cdn/v.ogg", Name: "voice.ogg", MIME: "audio/ogg", Size: 5000}))
	waitFor(t, "voice notice", func() bool { return fc.sawSent("voice messages not yet") })

	// without a folder to put files in they are refused politely
	bot.UploadDir = ""
	fc.push(dm("5", "5", "a text file", Attachment{ID: "a5", URL: "https://cdn/a.txt", Name: "a.txt", MIME: "text/plain", Size: 3}))
	waitFor(t, "refusal", func() bool { return fc.sawSent("files are not enabled") })
}

// Generated audio/pictures (markers like [audio:12]) are sent as real attachments after the words.
func TestSendsGeneratedMedia(t *testing.T) {
	d := testutil.DB(t)
	fc := &fakeConn{}
	ctx := context.Background()
	dir := t.TempDir()
	mk := func(name, mime, content string) int64 {
		p := filepath.Join(dir, name)
		_ = os.WriteFile(p, []byte(content), 0o644)
		var id int64
		if err := d.QueryRow(ctx, `INSERT INTO artifacts(name,mime,path,size) VALUES($1,$2,$3,$4) RETURNING id`, name, mime, p, len(content)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	audio := mk("speech-hello.mp3", "audio/mpeg", "ID3-audio-bytes")
	img := mk("lighthouse.png", "image/png", "\x89PNG-image-bytes")
	bot := &Bot{DB: d.Pool, Connect: func(ctx context.Context, token string) (Conn, string, error) { return fc, "assistant_bot", nil }}

	if _, err := bot.send(ctx, fc, "C1", fmt.Sprintf("Here you go: [audio:%d] and [image:%d]", audio, img), ""); err != nil {
		t.Fatal(err)
	}
	if !fc.sawSent("Here you go:") || fc.sawSent("[audio:") {
		t.Fatalf("the words are sent without the raw markers: %v", fc.sentTexts())
	}
	if len(fc.files) != 2 || !strings.HasPrefix(fc.files[0], "C1|speech-hello.mp3|15|") || !strings.HasPrefix(fc.files[1], "C1|lighthouse.png|16|") {
		t.Fatalf("files: %v", fc.files)
	}
	// media only: no empty text message
	before := len(fc.sentTexts())
	if _, err := bot.send(ctx, fc, "T101", fmt.Sprintf("[audio:%d]", audio), ""); err != nil {
		t.Fatal(err)
	}
	if len(fc.sentTexts()) != before || len(fc.files) != 3 || !strings.HasPrefix(fc.files[2], "T101|") {
		t.Fatalf("audio-only reply: texts=%d files=%v", len(fc.sentTexts()), fc.files)
	}
	// a marker that points nowhere must not break the message
	if _, err := bot.send(ctx, fc, "D5", "still readable [audio:99999]", ""); err != nil || !fc.sawSent("still readable") {
		t.Fatalf("dangling marker: %v", err)
	}
}

// A thread deleted in Discord behind atlas's back: the send fails with "unknown channel" and the message fell back to the
// DM. It is forgotten, made again and the message sent once more; and a model's "None" is no topic at all.
func TestDeliverRecoversFromADeletedThread(t *testing.T) {
	d := testutil.DB(t)
	fc := &fakeConn{failSend: map[string]error{"T7": errors.New("HTTP 404 Not Found, {\"message\": \"Unknown Channel\", \"code\": 10003}")}}
	_, st, bot := newBot(t, d, testutil.NewFakeLLM(t), fc)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = st.Set(ctx, settings.KeyDiscord, Config{Enabled: true, Token: "TOKEN", OwnerID: "5", ChannelID: "C1"})
	go bot.Run(ctx)
	waitFor(t, "connection", func() bool { s, _ := bot.State(); return s == "ok" })
	if _, err := d.Exec(ctx, `INSERT INTO discord_topics(channel_id,thread_id,name,purpose,created_by) VALUES('C1','T7','Briefings','','Oneiros')`); err != nil {
		t.Fatal(err)
	}
	out, err := bot.Deliver(ctx, agent.Notice{Agent: "Oneiros", Text: "good morning", Topic: "Briefings"})
	if err != nil || !strings.Contains(out, "Delivered to the Discord thread") {
		t.Fatalf("the message must reach a re-opened thread, not the DM: %q %v", out, err)
	}
	if len(fc.threads) != 1 || !strings.HasSuffix(fc.threads[0], "Briefings|T101") {
		t.Fatalf("thread made again once: %v", fc.threads)
	}
	var stale int
	_ = d.QueryRow(ctx, `SELECT count(*) FROM discord_topics WHERE thread_id='T7'`).Scan(&stale)
	if stale != 0 {
		t.Fatal("the dead thread must be forgotten")
	}
	_, _ = bot.Deliver(ctx, agent.Notice{Agent: "Oneiros", Text: "no topic wanted", Topic: "None"})
	if len(fc.threads) != 1 {
		t.Fatalf("a thread called None must never be made: %v", fc.threads)
	}
}

// RemoveTopic deletes a thread in Discord and forgets it; a missing-permissions refusal is explained;
// forget-only never touches Discord.
func TestRemoveTopic(t *testing.T) {
	d := testutil.DB(t)
	fc := &fakeConn{}
	_, st, bot := newBot(t, d, testutil.NewFakeLLM(t), fc)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = st.Set(ctx, settings.KeyDiscord, Config{Enabled: true, Token: "TOKEN", OwnerID: "5", ChannelID: "C1"})
	go bot.Run(ctx)
	waitFor(t, "connection", func() bool { s, _ := bot.State(); return s == "ok" })
	for _, th := range []string{"T1", "T2", "T403"} {
		if _, err := d.Exec(ctx, `INSERT INTO discord_topics(channel_id,thread_id,name,purpose,created_by) VALUES('C1',$1,$2,'','Scout')`, th, th); err != nil {
			t.Fatal(err)
		}
	}
	if err := bot.RemoveTopic(ctx, "T1", false); err != nil {
		t.Fatalf("a thread is deleted and forgotten: %v", err)
	}
	var n int
	_ = d.QueryRow(ctx, `SELECT count(*) FROM discord_topics`).Scan(&n)
	if n != 2 {
		t.Fatalf("one row gone, two left: %d", n)
	}
	err := bot.RemoveTopic(ctx, "T403", false)
	if err == nil || !strings.Contains(err.Error(), "Manage Threads") {
		t.Fatalf("a refusal is explained: %v", err)
	}
	if err := bot.RemoveTopic(ctx, "T2", true); err != nil {
		t.Fatalf("forget-only never calls Discord: %v", err)
	}
}

// AskUser renders a plain text question in the DM; a reply to that message is matched to the ask,
// and in the DM a single pending clarification is matched even without a reply.
func TestAskUserAndReplyMatching(t *testing.T) {
	d := testutil.DB(t)
	fc := &fakeConn{}
	_, st, bot := newBot(t, d, testutil.NewFakeLLM(t), fc)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = st.Set(ctx, settings.KeyDiscord, Config{Enabled: true, Token: "TOKEN", OwnerID: "5"})
	go bot.Run(ctx)
	waitFor(t, "connection", func() bool { s, _ := bot.State(); return s == "ok" })

	bot.AskUser(ctx, 42, "Atlas", tools.Question{Kind: "clarify", Text: "Which milk?", Args: "shop=B"})
	if !fc.sawSent("❓ **Atlas** asks:\nWhich milk?\n`shop=B`\n(reply to this message with your answer)") {
		t.Fatalf("the ask is a plain text question: %v", fc.sentTexts())
	}
	bot.mu.Lock()
	msgID := bot.asks[42].msgID
	bot.mu.Unlock()
	if msgID == "" {
		t.Fatal("the ask is remembered with its message id")
	}

	// a reply to the ask message matches; a bare message in the same DM matches a single clarify
	if id, ok := bot.matchAsk(Event{DM: true, ChannelID: "D5", Reference: msgID}); !ok || id != 42 {
		t.Fatalf("reply to the ask must match: %d %v", id, ok)
	}
	if id, ok := bot.matchAsk(Event{DM: true, ChannelID: "D5"}); !ok || id != 42 {
		t.Fatalf("a lone clarification in the DM must match: %d %v", id, ok)
	}
	// two pending clarifies: without a reply reference, none is picked
	bot.mu.Lock()
	bot.asks[43] = &pendingAsk{msgID: "M43", channelID: "D5", kind: "clarify"}
	bot.mu.Unlock()
	if _, ok := bot.matchAsk(Event{DM: true, ChannelID: "D5"}); ok {
		t.Fatal("two pending clarifies must not be guessed between")
	}
	if id, ok := bot.matchAsk(Event{DM: true, ChannelID: "D5", Reference: msgID}); !ok || id != 42 {
		t.Fatal("a reply still matches its own ask")
	}
	// a message in another channel never matches
	if _, ok := bot.matchAsk(Event{DM: true, ChannelID: "D9", Reference: msgID}); ok {
		t.Fatal("an ask is channel-scoped")
	}
}
