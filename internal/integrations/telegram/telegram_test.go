package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"atlas/internal/agent"
	"atlas/internal/llm"
	"atlas/internal/memory"
	"atlas/internal/settings"
	"atlas/internal/tasks"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

type fakeTG struct {
	mu      sync.Mutex
	updates []map[string]any
	sent    []map[string]any
	methods []string
	nextMsg int
	file    []byte // what /file/bot…/<path> serves (a photo the user "sent")
	seen    [][]byte
	uploads []string // "<method>|<chat>|<thread>|<filename>|<bytes>" for multipart uploads (sendAudio/sendPhoto…)
}

func (f *fakeTG) push(u map[string]any) { f.mu.Lock(); f.updates = append(f.updates, u); f.mu.Unlock() }
func (f *fakeTG) sentTexts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, s := range f.sent {
		out = append(out, fmt.Sprintf("%v|%v|%v", s["chat_id"], s["message_thread_id"], s["text"]))
	}
	return out
}
func (f *fakeTG) sawSent(sub string) bool {
	for _, s := range f.sentTexts() {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func (f *fakeTG) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/file/bot") { // file download
			f.mu.Lock()
			b := f.file
			f.mu.Unlock()
			w.Write(b)
			return
		}
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
			_ = r.ParseMultipartForm(32 << 20)
			var name string
			var size int
			for _, fhs := range r.MultipartForm.File {
				name, size = fhs[0].Filename, int(fhs[0].Size)
			}
			f.mu.Lock()
			f.uploads = append(f.uploads, fmt.Sprintf("%s|%s|%s|%s|%d", method, r.FormValue("chat_id"), r.FormValue("message_thread_id"), name, size))
			f.mu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": 9}})
			return
		}
		var params map[string]any
		_ = json.NewDecoder(r.Body).Decode(&params)
		f.mu.Lock()
		f.methods = append(f.methods, method)
		var result any = true
		switch method {
		case "getMe":
			result = map[string]any{"username": "assistant_bot"}
		case "getFile":
			result = map[string]any{"file_path": "photos/file_1.jpg"}
		case "getUpdates":
			ups := f.updates
			f.updates = nil
			f.mu.Unlock()
			if len(ups) == 0 {
				time.Sleep(150 * time.Millisecond)
			}
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": append([]map[string]any{}, ups...)})
			return
		case "sendMessage":
			f.nextMsg++
			f.sent = append(f.sent, params)
			result = map[string]any{"message_id": f.nextMsg}
		case "createForumTopic":
			result = map[string]any{"message_thread_id": 77}
		}
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
	})
}

// mkMsg builds a private-chat message update for handle().
func mkMsg(from int64, text string) *message {
	var m update
	b, _ := json.Marshal(msg(1, from, "private", 0, from, text))
	_ = json.Unmarshal(b, &m)
	return m.Message
}

func msg(id int64, chat int64, chatType string, thread int64, from int64, text string) map[string]any {
	// Telegram ids a message uniquely inside its chat: the update id works as its message id here
	m := map[string]any{"message_id": id, "from": map[string]any{"id": from}, "chat": map[string]any{"id": chat, "type": chatType}, "text": text}
	if thread != 0 {
		m["message_thread_id"] = thread
		m["is_topic_message"] = true
	}
	return map[string]any{"update_id": id, "message": m}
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

func TestPairingChatAndTopics(t *testing.T) {
	d := testutil.DB(t)
	fakeLLM := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fakeLLM)
	reg := tools.NewRegistry(d.Pool)
	e := agent.NewEngine(agent.Deps{DB: d.Pool, LLM: r, Tools: reg, Sessions: agent.NewSessionStore(d.Pool),
		Tasks: tasks.NewStore(d.Pool), Memory: memory.New(d.Pool, r, st), Settings: st})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tg := &fakeTG{}
	srv := httptest.NewServer(tg.handler())
	defer srv.Close()
	_ = st.Set(ctx, settings.KeyTelegram, settings.Telegram{Enabled: true, Token: "TOKEN", PairCode: "123456", PairExpires: time.Now().Add(time.Minute).Unix(), GroupID: -100, MirrorNotices: true})
	bot := &Bot{Settings: st, Engine: e, DB: d.Pool, APIBase: srv.URL}
	e.Sinks = append(e.Sinks, bot)
	go bot.Run(ctx)

	waitFor(t, "connection", func() bool { s, _ := bot.State(); return s == "ok" })

	// a stranger is ignored; the right code pairs the owner
	tg.push(msg(1, 999, "private", 0, 999, "hello?"))
	tg.push(msg(2, 5, "private", 0, 5, "/pair 123456"))
	waitFor(t, "pairing", func() bool { return tg.sawSent("Paired") })
	if c := bot.cfg(ctx); c.OwnerID != 5 || c.PairCode != "" {
		t.Fatalf("pairing state: %+v", c)
	}
	if tg.sawSent("999|") {
		t.Fatal("must not talk to strangers")
	}

	// DM → Atlas → reply
	fakeLLM.Handler = func(req map[string]any, call int) testutil.Reply {
		return testutil.Reply{Content: "Hi **there**, friend"}
	}
	tg.push(msg(3, 5, "private", 0, 5, "hello Atlas"))
	waitFor(t, "DM reply", func() bool { return tg.sawSent("5|<nil>|Hi <b>there</b>, friend") })

	// an agent drops a message into a named topic: the topic is created and remembered
	e.Notify(ctx, agent.Notice{Agent: "Scout", Text: "Milk dropped to 0.99 at ShopB", Topic: "Price watch"})
	waitFor(t, "topic message", func() bool { return tg.sawSent("-100|77|") })
	var name, by string
	if err := d.QueryRow(ctx, `SELECT name, created_by FROM telegram_topics WHERE thread_id=77`).Scan(&name, &by); err != nil || name != "Price watch" || by != "Scout" {
		t.Fatalf("topic row: %q %q %v", name, by, err)
	}

	// replying inside the topic reaches Atlas with the notice as context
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
	tg.push(msg(4, -100, "supergroup", 77, 5, "where was that cheap milk?"))
	waitFor(t, "topic reply", func() bool { return tg.sawSent("-100|77|Yes — ShopB now has milk at 0.99.") })
}

func TestToHTML(t *testing.T) {
	got := ToHTML("# Title\n**bold** and *it* with `a<b` and [link](https://x.y/z?a=1&b=2)\n- item\n```go\nx := 1 < 2\n```")
	for _, want := range []string{"<b>Title</b>", "<b>bold</b>", "<i>it</i>", "<code>a&lt;b</code>", `<a href="https://x.y/z?a=1&amp;b=2">link</a>`, "• item", "<pre>x := 1 &lt; 2</pre>"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	long := strings.Repeat("line of text\n", 500)
	for _, p := range Split(long, 3800) {
		if len([]rune(p)) > 3800 {
			t.Fatal("split too long")
		}
	}
}

// A pairing code is short-lived and burns after a handful of wrong guesses, so a stranger who knows the
// bot's username cannot walk through the 6-digit space.
func TestPairingCodeExpiresAndBurns(t *testing.T) {
	d := testutil.DB(t)
	r, st := testutil.Setup(t, d, testutil.NewFakeLLM(t))
	e := agent.NewEngine(agent.Deps{DB: d.Pool, LLM: r, Tools: tools.NewRegistry(d.Pool), Sessions: agent.NewSessionStore(d.Pool),
		Tasks: tasks.NewStore(d.Pool), Memory: memory.New(d.Pool, r, st), Settings: st})
	ctx := context.Background()
	tg := &fakeTG{}
	srv := httptest.NewServer(tg.handler())
	defer srv.Close()
	bot := &Bot{Settings: st, Engine: e, DB: d.Pool, APIBase: srv.URL}
	handle := func(from int64, text string) {
		bot.handle(ctx, "TOKEN", update{UpdateID: 1, Message: mkMsg(from, text)})
	}

	// expired code: refused even when correct
	_ = st.Set(ctx, settings.KeyTelegram, settings.Telegram{Enabled: true, Token: "TOKEN", PairCode: "123456", PairExpires: time.Now().Add(-time.Minute).Unix()})
	handle(5, "/pair 123456")
	if c := bot.cfg(ctx); c.OwnerID != 0 || c.PairCode != "" {
		t.Fatalf("an expired code must not pair (and is cleared): %+v", c)
	}
	// wrong guesses burn a live code
	code, _ := bot.NewPairCode(ctx)
	for i := 0; i < maxBadPairs; i++ {
		handle(999, "/pair 000000")
	}
	handle(999, "/pair "+code)
	if c := bot.cfg(ctx); c.OwnerID != 0 {
		t.Fatalf("a burnt code must not pair, even with the right digits afterwards: %+v", c)
	}
	// a fresh code still works for the real owner
	code, _ = bot.NewPairCode(ctx)
	handle(5, "/pair "+code)
	if c := bot.cfg(ctx); c.OwnerID != 5 {
		t.Fatalf("a fresh code must pair: %+v", c)
	}
}

func TestErrorsNeverContainTheBotToken(t *testing.T) {
	bot := &Bot{APIBase: "http://127.0.0.1:1", http: &http.Client{Timeout: time.Second}}
	err := bot.call(context.Background(), "123:SECRET-TOKEN", "getMe", map[string]any{}, nil)
	if err == nil || strings.Contains(err.Error(), "SECRET-TOKEN") {
		t.Fatalf("token leaked into the error: %v", err)
	}
}

// A photo sent to the bot reaches Atlas as a picture (the caption is the text), and a bad download is reported
// to the user instead of being dropped.
func TestTelegramPhotoReachesAtlas(t *testing.T) {
	d := testutil.DB(t)
	fakeLLM := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fakeLLM)
	e := agent.NewEngine(agent.Deps{DB: d.Pool, LLM: r, Tools: tools.NewRegistry(d.Pool), Sessions: agent.NewSessionStore(d.Pool),
		Tasks: tasks.NewStore(d.Pool), Memory: memory.New(d.Pool, r, st), Settings: st})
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
	tg := &fakeTG{file: append([]byte("\xff\xd8\xff\xe0"), []byte("jpeg-ish bytes")...)}
	srv := httptest.NewServer(tg.handler())
	defer srv.Close()
	_ = st.Set(ctx, settings.KeyTelegram, settings.Telegram{Enabled: true, Token: "TOKEN", OwnerID: 5})
	bot := &Bot{Settings: st, Engine: e, DB: d.Pool, APIBase: srv.URL}
	go bot.Run(ctx)
	waitFor(t, "connection", func() bool { s, _ := bot.State(); return s == "ok" })

	photo := msg(1, 5, "private", 0, 5, "")
	m := photo["message"].(map[string]any)
	delete(m, "text")
	m["caption"] = "what is this?"
	m["photo"] = []map[string]any{{"file_id": "small", "width": 90, "height": 90, "file_size": 1000}, {"file_id": "big", "width": 1280, "height": 960, "file_size": 90000}}
	tg.push(photo)
	waitFor(t, "reply to the photo", func() bool { return tg.sawSent("Nice photo") })
	if imageParts != 1 {
		t.Fatalf("Atlas must have received the picture, image parts seen: %d", imageParts)
	}
	if len(stored) != 1 {
		t.Fatalf("the picture must be stored once: %d", len(stored))
	}
	hist, _ := e.ChatHistory(ctx, "telegram", "", 10)
	if len(hist) == 0 || hist[0].Text != "what is this?" || len(hist[0].Images) != 1 {
		t.Fatalf("chat log: %+v", hist)
	}

	// a document that is not an image is not a picture: it lands in the workspace and Atlas is told where
	upl := t.TempDir()
	bot.UploadDir = upl
	tg.file = []byte("%PDF-1.4 fake")
	doc := msg(2, 5, "private", 0, 5, "")
	dm := doc["message"].(map[string]any)
	delete(dm, "text")
	dm["caption"] = "summarise this"
	dm["document"] = map[string]any{"file_id": "d", "file_name": "../notes.pdf", "mime_type": "application/pdf", "file_size": 13}
	tg.push(doc)
	waitFor(t, "the file reaches Atlas", func() bool {
		h, _ := e.ChatHistory(ctx, "telegram", "", 10)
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
	_ = filepath.Walk(upl, func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			saved = p
		}
		return nil
	})
	if got, _ := os.ReadFile(saved); !strings.HasSuffix(saved, "/notes.pdf") || string(got) != "%PDF-1.4 fake" || !strings.Contains(saved, "/tg-") {
		t.Fatalf("saved as %q (%q): the client-supplied name must not escape the folder", saved, got)
	}

	// too large for a bot to download: explained, nothing saved
	big := msg(3, 5, "private", 0, 5, "")
	bm := big["message"].(map[string]any)
	delete(bm, "text")
	bm["document"] = map[string]any{"file_id": "big", "file_name": "huge.zip", "mime_type": "application/zip", "file_size": 30 << 20}
	tg.push(big)
	waitFor(t, "size notice", func() bool { return tg.sawSent("larger than 20 MB") })

	// without a folder to put files in they are refused politely
	bot.UploadDir = ""
	nodir := msg(4, 5, "private", 0, 5, "")
	nm := nodir["message"].(map[string]any)
	delete(nm, "text")
	nm["document"] = map[string]any{"file_id": "d", "file_name": "a.txt", "mime_type": "text/plain", "file_size": 3}
	tg.push(nodir)
	waitFor(t, "refusal", func() bool { return tg.sawSent("files are not enabled") })
}

// A voice note (.oga) is downloaded, transcribed by the "transcribe" action's provider, and enters the chat as
// plain text — the same handling path as a typed message. A provider without the endpoint is explained to the
// user as a reply, and a silent recording says so instead of vanishing.
func TestTelegramVoiceNoteReachesAtlasAsText(t *testing.T) {
	d := testutil.DB(t)
	fakeLLM := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fakeLLM)
	e := agent.NewEngine(agent.Deps{DB: d.Pool, LLM: r, Tools: tools.NewRegistry(d.Pool), Sessions: agent.NewSessionStore(d.Pool),
		Tasks: tasks.NewStore(d.Pool), Memory: memory.New(d.Pool, r, st), Settings: st})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// a speech-to-text provider: /audio/transcriptions answering with a transcript
	ogg := []byte("OggS-fake-opus-bytes")
	var mu sync.Mutex
	var gotModel, gotFile, gotMime string
	var gotBytes []byte
	empty := false
	stt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !strings.HasSuffix(req.URL.Path, "/v1/audio/transcriptions") {
			http.NotFound(w, req)
			return
		}
		_ = req.ParseMultipartForm(4 << 20)
		fh := req.MultipartForm.File["file"][0]
		f, _ := fh.Open()
		b, _ := io.ReadAll(f)
		_ = f.Close()
		mu.Lock()
		gotModel, gotFile, gotMime, gotBytes = req.FormValue("model"), fh.Filename, fh.Header.Get("Content-Type"), b
		emptyReply := empty
		mu.Unlock()
		if emptyReply {
			_ = json.NewEncoder(w).Encode(map[string]any{"text": "   "})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "  remind me to water the plants  "})
	}))
	defer stt.Close()
	pid, err := r.Store().SaveProvider(ctx, llm.Provider{Name: "stt", Kind: "custom", BaseURL: stt.URL + "/v1", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Store().SaveModel(ctx, llm.Model{Name: "whisper", ProviderID: pid, ModelID: "whisper-large-v3", Kind: "chat", ContextWindow: 8000}); err != nil {
		t.Fatal(err)
	}
	if err := st.Set(ctx, settings.KeyModelActions, settings.ModelActions{Choice: map[string]string{"transcribe": "whisper"}}); err != nil {
		t.Fatal(err)
	}

	fakeLLM.Handler = func(req map[string]any, call int) testutil.Reply {
		for _, m := range req["messages"].([]any) {
			if mm := m.(map[string]any); mm["role"] == "user" {
				if c, _ := mm["content"].(string); strings.Contains(c, "remind me to water the plants") {
					return testutil.Reply{Content: "On it — watering reminder set."}
				}
			}
		}
		return testutil.Reply{Content: "I never heard anything."}
	}

	tg := &fakeTG{file: ogg}
	srv := httptest.NewServer(tg.handler())
	defer srv.Close()
	_ = st.Set(ctx, settings.KeyTelegram, settings.Telegram{Enabled: true, Token: "TOKEN", OwnerID: 5})
	bot := &Bot{Settings: st, Engine: e, DB: d.Pool, APIBase: srv.URL}
	go bot.Run(ctx)
	waitFor(t, "connection", func() bool { s, _ := bot.State(); return s == "ok" })

	voice := msg(1, 5, "private", 0, 5, "")
	vm := voice["message"].(map[string]any)
	delete(vm, "text")
	vm["voice"] = map[string]any{"file_id": "v", "duration": 3, "mime_type": "audio/ogg", "file_size": len(ogg)}
	tg.push(voice)
	waitFor(t, "reply to the voice note", func() bool { return tg.sawSent("watering reminder set") })

	mu.Lock()
	model, name, mime, sent := gotModel, gotFile, gotMime, append([]byte(nil), gotBytes...)
	mu.Unlock()
	if model != "whisper-large-v3" || name != "voice.oga" || mime != "audio/ogg" || string(sent) != string(ogg) {
		t.Fatalf("the STT request: model=%q filename=%q mime=%q bytes=%q", model, name, mime, sent)
	}
	hist, _ := e.ChatHistory(ctx, "telegram", "", 10)
	if len(hist) == 0 || hist[0].Text != "remind me to water the plants" {
		t.Fatalf("the transcript must be the user's message, chat log: %+v", hist)
	}

	// a recording with no words in it says so, instead of being dropped silently
	mu.Lock()
	empty = true
	mu.Unlock()
	silent := msg(2, 5, "private", 0, 5, "")
	sm := silent["message"].(map[string]any)
	delete(sm, "text")
	sm["voice"] = map[string]any{"file_id": "v", "duration": 1, "mime_type": "audio/ogg", "file_size": 50}
	tg.push(silent)
	waitFor(t, "the empty transcript is reported", func() bool { return tg.sawSent("came back empty") })

	// a provider without /audio/transcriptions: the failure reaches the user as a reply that names the fix
	if err := st.Set(ctx, settings.KeyModelActions, settings.ModelActions{Choice: map[string]string{"transcribe": "chat"}}); err != nil {
		t.Fatal(err)
	}
	broken := msg(3, 5, "private", 0, 5, "")
	bm := broken["message"].(map[string]any)
	delete(bm, "text")
	bm["voice"] = map[string]any{"file_id": "v", "duration": 2, "mime_type": "audio/ogg", "file_size": 50}
	tg.push(broken)
	waitFor(t, "the transcription failure is explained", func() bool {
		return tg.sawSent("could not transcribe that voice note") && tg.sawSent("whisper-1")
	})
	if tg.sawSent("I never heard anything") {
		t.Fatal("a voice note that cannot be transcribed must not reach the chat")
	}
}

// Generated audio/pictures (markers like [audio:12]) are sent as real attachments after the words.
func TestTelegramSendsGeneratedMedia(t *testing.T) {
	d := testutil.DB(t)
	tg := &fakeTG{}
	srv := httptest.NewServer(tg.handler())
	defer srv.Close()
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
	bot := &Bot{DB: d.Pool, APIBase: srv.URL}

	if _, err := bot.send(ctx, "TOKEN", 5, 0, fmt.Sprintf("Here you go: [audio:%d] and [image:%d]", audio, img), nil); err != nil {
		t.Fatal(err)
	}
	if !tg.sawSent("Here you go:") || tg.sawSent("[audio:") {
		t.Fatalf("the words are sent without the raw markers: %v", tg.sentTexts())
	}
	if len(tg.uploads) != 2 || !strings.HasPrefix(tg.uploads[0], "sendAudio|5||speech-hello.mp3|15") || !strings.HasPrefix(tg.uploads[1], "sendPhoto|5||lighthouse.png|") {
		t.Fatalf("uploads: %v", tg.uploads)
	}
	// media only: no empty text message, thread preserved
	before := len(tg.sentTexts())
	if _, err := bot.send(ctx, "TOKEN", -100, 77, fmt.Sprintf("[audio:%d]", audio), nil); err != nil {
		t.Fatal(err)
	}
	if len(tg.sentTexts()) != before || len(tg.uploads) != 3 || !strings.HasPrefix(tg.uploads[2], "sendAudio|-100|77|") {
		t.Fatalf("audio-only reply: texts=%d uploads=%v", len(tg.sentTexts()), tg.uploads)
	}
	// a marker that points nowhere must not break the message
	if _, err := bot.send(ctx, "TOKEN", 5, 0, "still readable [audio:99999]", nil); err != nil || !tg.sawSent("still readable") {
		t.Fatalf("dangling marker: %v", err)
	}
}

func TestRemoveTopicDeletesForgetsAndExplainsRefusals(t *testing.T) {
	d := testutil.DB(t)
	fakeLLM := testutil.NewFakeLLM(t)
	_, st := testutil.Setup(t, d, fakeLLM)
	ctx := context.Background()
	var mu sync.Mutex
	var deleted []int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		var p map[string]any
		_ = json.NewDecoder(r.Body).Decode(&p)
		w.Header().Set("Content-Type", "application/json")
		switch method {
		case "getMe":
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"username": "assistant_bot"}})
		case "getUpdates":
			time.Sleep(100 * time.Millisecond)
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": []any{}})
		case "deleteForumTopic":
			th := int64(p["message_thread_id"].(float64))
			switch th {
			case 2: // already deleted by hand
				json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: TOPIC_ID_INVALID"})
			case 3: // the bot lost its admin right
				json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: not enough rights to manage topics"})
			default:
				mu.Lock()
				deleted = append(deleted, th)
				mu.Unlock()
				json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": true})
			}
		default:
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": true})
		}
	}))
	defer srv.Close()
	_ = st.Set(ctx, settings.KeyTelegram, settings.Telegram{Enabled: true, Token: "TOKEN", OwnerID: 5, GroupID: -100})
	bot := &Bot{Settings: st, DB: d.Pool, APIBase: srv.URL}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go bot.Run(rctx)
	waitFor(t, "connection", func() bool { s, _ := bot.State(); return s == "ok" })
	for i, n := range []string{"Old watch", "Gone already", "No rights", "Other group"} {
		chat := int64(-100)
		if n == "Other group" {
			chat = -200
		}
		if _, err := d.Exec(ctx, `INSERT INTO telegram_topics(chat_id,thread_id,name,purpose,created_by) VALUES($1,$2,$3,'','Scout')`, chat, i+1, n); err != nil {
			t.Fatal(err)
		}
	}
	count := func() (n int) { _ = d.QueryRow(ctx, `SELECT count(*) FROM telegram_topics`).Scan(&n); return }
	if err := bot.RemoveTopic(ctx, -100, 1, false); err != nil || count() != 3 || len(deleted) != 1 || deleted[0] != 1 {
		t.Fatalf("a topic is deleted in Telegram and forgotten: %v count=%d deleted=%v", err, count(), deleted)
	}
	if err := bot.RemoveTopic(ctx, -100, 2, false); err != nil || count() != 2 {
		t.Fatalf("a topic Telegram says is gone is simply forgotten: %v count=%d", err, count())
	}
	err := bot.RemoveTopic(ctx, -100, 3, false)
	if err == nil || !strings.Contains(err.Error(), "Manage Topics") || count() != 2 {
		t.Fatalf("a refusal is explained and the row stays: %v count=%d", err, count())
	}
	if err := bot.RemoveTopic(ctx, -100, 3, true); err != nil || count() != 1 || len(deleted) != 1 {
		t.Fatalf("forget-only never calls Telegram: %v count=%d deleted=%v", err, count(), deleted)
	}
	if err := bot.RemoveTopic(ctx, -300, 4, false); err == nil {
		t.Fatal("a group the bot is not set up for is refused, not guessed at")
	}
}

// A topic deleted in Telegram behind atlas's back: the send fails with "thread not found" every morning and the message fell back to the
// DM. It is forgotten, made again and the message sent once more; and a model's "None" is no topic at all.
func TestDeliverRecoversFromADeletedTopicAndIgnoresNone(t *testing.T) {
	d := testutil.DB(t)
	fakeLLM := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fakeLLM)
	_ = r
	ctx := context.Background()
	var mu sync.Mutex
	var created []string
	var sent []int64 // thread ids that got a message
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		var p map[string]any
		_ = json.NewDecoder(r.Body).Decode(&p)
		w.Header().Set("Content-Type", "application/json")
		switch method {
		case "getMe":
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"username": "assistant_bot"}})
		case "getUpdates":
			time.Sleep(100 * time.Millisecond)
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": []any{}})
		case "createForumTopic":
			mu.Lock()
			created = append(created, p["name"].(string))
			id := 500 + len(created)
			mu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_thread_id": id}})
		case "sendMessage":
			th := int64(0)
			if v, ok := p["message_thread_id"].(float64); ok {
				th = int64(v)
			}
			if th == 7 { // the stale topic
				json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: message thread not found"})
				return
			}
			mu.Lock()
			sent = append(sent, th)
			mu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": 1}})
		default:
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": true})
		}
	}))
	defer srv.Close()
	_ = st.Set(ctx, settings.KeyTelegram, settings.Telegram{Enabled: true, Token: "TOKEN", OwnerID: 5, GroupID: -100})
	bot := &Bot{Settings: st, DB: d.Pool, APIBase: srv.URL, Engine: agent.NewEngine(agent.Deps{DB: d.Pool, LLM: r, Tools: tools.NewRegistry(d.Pool), Sessions: agent.NewSessionStore(d.Pool), Tasks: tasks.NewStore(d.Pool), Settings: st})}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go bot.Run(rctx)
	waitFor(t, "connection", func() bool { s, _ := bot.State(); return s == "ok" })
	if _, err := d.Exec(ctx, `INSERT INTO telegram_topics(chat_id,thread_id,name,purpose,created_by) VALUES(-100,7,'Briefings','','Oneiros')`); err != nil {
		t.Fatal(err)
	}
	out, err := bot.Deliver(ctx, agent.Notice{Agent: "Oneiros", Text: "good morning", Topic: "Briefings"})
	if err != nil || !strings.Contains(out, "Delivered to the Telegram topic") {
		t.Fatalf("the message must reach a re-created topic, not the DM: %q %v", out, err)
	}
	mu.Lock()
	got, made := append([]int64(nil), sent...), append([]string(nil), created...)
	mu.Unlock()
	if len(made) != 1 || made[0] != "Briefings" || len(got) != 1 || got[0] != 501 {
		t.Fatalf("topic made again (%v) and the message sent there once (%v)", made, got)
	}
	var stale int
	_ = d.QueryRow(ctx, `SELECT count(*) FROM telegram_topics WHERE thread_id=7`).Scan(&stale)
	if stale != 0 {
		t.Fatal("the dead topic must be forgotten")
	}
	_, _ = bot.Deliver(ctx, agent.Notice{Agent: "Oneiros", Text: "no topic wanted", Topic: "None"})
	mu.Lock()
	made = append([]string(nil), created...)
	mu.Unlock()
	if len(made) != 1 {
		t.Fatalf("a topic called None must never be made: %v", made)
	}
}

// Telegram retries a delivery when the answer to its poll was lost — minutes later, even: a message is
// ingested once per (bot chat, message id), a fresh id goes straight through, and the window ends.
func TestTelegramDropsRedeliveredMessages(t *testing.T) {
	d := testutil.DB(t)
	fakeLLM := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fakeLLM)
	e := agent.NewEngine(agent.Deps{DB: d.Pool, LLM: r, Tools: tools.NewRegistry(d.Pool), Sessions: agent.NewSessionStore(d.Pool),
		Tasks: tasks.NewStore(d.Pool), Memory: memory.New(d.Pool, r, st), Settings: st})
	ctx := context.Background()
	tg := &fakeTG{}
	srv := httptest.NewServer(tg.handler())
	defer srv.Close()
	_ = st.Set(ctx, settings.KeyTelegram, settings.Telegram{Enabled: true, Token: "TOKEN", OwnerID: 5, MirrorNotices: true})
	bot := &Bot{Settings: st, Engine: e, DB: d.Pool, APIBase: srv.URL}
	fakeLLM.Handler = func(map[string]any, int) testutil.Reply { return testutil.Reply{Content: "On it.", DelayMS: 200} }
	var offset time.Duration
	bot.dedupNow = func() time.Time { return time.Now().Add(offset) }
	send := func(updateID, msgID int64, text string) {
		t.Helper()
		u := msg(updateID, 5, "private", 0, 5, text)
		u["message"].(map[string]any)["message_id"] = msgID
		var up update
		b, _ := json.Marshal(u)
		_ = json.Unmarshal(b, &up)
		bot.handle(ctx, "TOKEN", up)
	}
	rows := func(text string) (n int) {
		_ = d.QueryRow(ctx, `SELECT count(*) FROM chat_messages WHERE role='user' AND channel='telegram' AND text=$1`, text).Scan(&n)
		return
	}
	replies := func() int {
		n := 0
		for _, s := range tg.sentTexts() {
			if strings.Contains(s, "On it.") {
				n++
			}
		}
		return n
	}

	send(1, 100, "deliver this exactly once")
	send(1, 100, "deliver this exactly once") // the redelivered update: dropped before the engine
	waitFor(t, "one answer only", func() bool { return replies() == 1 && !e.ChatBusy(agent.ChatKey("telegram", "")) })
	if n := rows("deliver this exactly once"); n != 1 {
		t.Fatalf("a redelivery must not be ingested twice: %d rows", n)
	}

	send(2, 101, "and this fresh one too") // a new message id, typed for real
	waitFor(t, "the second answer", func() bool { return replies() == 2 && rows("and this fresh one too") == 1 })

	// past the window even the same id is taken again (a retry can arrive minutes later)
	offset += tgDedupeWindow + time.Minute
	send(3, 100, "the same id after the window")
	waitFor(t, "the third answer", func() bool { return replies() == 3 && rows("the same id after the window") == 1 })
}

// The interim pusher throttles: the first progress line goes out, a second inside the window does
// not, and the window passing opens the next slot. Without the throttle a browser traversal's
// narration would buzz a pocket every few seconds.
func TestInterimPusherThrottles(t *testing.T) {
	d := testutil.DB(t)
	fakeLLM := testutil.NewFakeLLM(t)
	_, st := testutil.Setup(t, d, fakeLLM)
	tg := &fakeTG{}
	srv := httptest.NewServer(tg.handler())
	defer srv.Close()
	bot := &Bot{Settings: st, APIBase: srv.URL}
	old := interimEvery
	interimEvery = 60 * time.Millisecond
	defer func() { interimEvery = old }()
	push := bot.interimPusher(context.Background(), "TOKEN", 5, 0)
	push("Atlas", "Opening the page.")
	push("Atlas", "Clicking through.")
	if n := len(tg.sentTexts()); n != 1 {
		t.Fatalf("the second line inside the window must be held back, sent %v", tg.sentTexts())
	}
	time.Sleep(80 * time.Millisecond)
	push("Atlas", "Downloading now.")
	if n := len(tg.sentTexts()); n != 2 {
		t.Fatalf("a line after the window must go out, sent %v", tg.sentTexts())
	}
}

// End to end: a Telegram DM whose run narrates before a tool call pushes that line to the phone
// while the run is still working, and the final answer follows as its own message. The stored
// config has no "interims" field — the default must be on.
func TestTelegramPushesInterimProgress(t *testing.T) {
	d := testutil.DB(t)
	fakeLLM := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fakeLLM)
	reg := tools.NewRegistry(d.Pool)
	reg.Register(&tools.Tool{Name: "ping_step", Category: "test", Risk: tools.RiskRead, Base: true,
		Description: "test fixture: returns ok", Params: tools.Obj("x", tools.Str("x", "ignored")),
		Run: func(_ context.Context, _ *tools.Env, _ json.RawMessage) (string, error) { return "ok", nil }})
	e := agent.NewEngine(agent.Deps{DB: d.Pool, LLM: r, Tools: reg, Sessions: agent.NewSessionStore(d.Pool),
		Tasks: tasks.NewStore(d.Pool), Memory: memory.New(d.Pool, r, st), Settings: st})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tg := &fakeTG{}
	srv := httptest.NewServer(tg.handler())
	defer srv.Close()
	// an old config saved before the feature existed: no "interims" key — the load default must
	// turn it on (a map, not the struct, so the key is genuinely absent from the stored JSON)
	_ = st.Set(ctx, settings.KeyTelegram, map[string]any{"enabled": true, "token": "TOKEN", "owner_id": 5})
	_ = st.Set(ctx, settings.KeyGeneral, settings.General{PlannerOff: true}) // else classify eats the fake LLM's first reply
	bot := &Bot{Settings: st, Engine: e, DB: d.Pool, APIBase: srv.URL}
	go bot.Run(ctx)
	waitFor(t, "connection", func() bool { s, _ := bot.State(); return s == "ok" })

	fakeLLM.Handler = func(req map[string]any, call int) testutil.Reply {
		if call == 0 {
			return testutil.Reply{Content: "Opening the site.", Tools: []llm.ToolCall{{ID: "c1", Name: "ping_step", Arguments: "{}"}}}
		}
		return testutil.Reply{Content: "Here is the file."}
	}
	tg.push(msg(7, 5, "private", 0, 5, "grab that file"))
	waitFor(t, "interim pushed", func() bool { return tg.sawSent("5|<nil>|Opening the site.") })
	waitFor(t, "final answer", func() bool { return tg.sawSent("5|<nil>|Here is the file.") })
}
