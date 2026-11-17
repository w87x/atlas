package agent

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"sync"
	"time"
)

// chatDedupeWindow is how long a message is remembered by fingerprint: reconnect replays and Telegram
// redeliveries arrive seconds apart, while a deliberate repeat of the same words in the same chat inside
// it is indistinguishable from one and treated as such.
const chatDedupeWindow = 30 * time.Second

// chatDedupe guards chat ingestion against accidental double delivery. seen holds fingerprints of
// recently ingested messages; folded holds, per chat key, the fingerprints the active run has already
// taken in — its opening input and the messages steered into it — so a replay steers it at most once.
// The engine lock orders before this one, never the reverse.
type chatDedupe struct {
	mu     sync.Mutex
	now    func() time.Time           // tests move the clock
	seen   map[string]time.Time       // fingerprint → expires at
	folded map[string]map[string]bool // chat key → fingerprints already inside the active run
}

// engineDedupe holds each engine's chatDedupe. The Engine struct itself lives in runner.go, another work
// zone, and cannot grow fields, so the state hangs off the engine pointer instead — per engine all the same.
var engineDedupe sync.Map // *Engine → *chatDedupe

// dedupe returns this engine's chat dedupe state.
func (e *Engine) dedupe() *chatDedupe {
	if v, ok := engineDedupe.Load(e); ok {
		return v.(*chatDedupe)
	}
	v, _ := engineDedupe.LoadOrStore(e, &chatDedupe{now: time.Now, seen: map[string]time.Time{}, folded: map[string]map[string]bool{}})
	return v.(*chatDedupe)
}

// chatFingerprint identifies a message by everything the sender meant: where it went and what it said. A
// picture counts by its content and mime type — artifact ids are minted per delivery and would differ on a
// replay of the very same picture.
func chatFingerprint(channel, topic, text string, images []Upload) string {
	h := sha1.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s", channel, topic, text)
	for _, u := range images {
		fmt.Fprintf(h, "\x00%s\x00%x", u.MIME, sha1.Sum(u.Data))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// seenFingerprint reports whether a message with this fingerprint was ingested inside the window, and
// records this one as seen when not. Entries sweep themselves on access; no cleaner runs.
func (d *chatDedupe) seenFingerprint(fp string) bool {
	at := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	for k, until := range d.seen {
		if at.After(until) {
			delete(d.seen, k)
		}
	}
	if until, ok := d.seen[fp]; ok && at.Before(until) {
		return true
	}
	d.seen[fp] = at.Add(chatDedupeWindow)
	return false
}

// foldedInto reports whether the active run on this chat has already taken this fingerprint in.
func (d *chatDedupe) foldedInto(key, fp string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.folded[key] != nil && d.folded[key][fp]
}

// noteFolded records that the active run on this chat now carries this fingerprint.
func (d *chatDedupe) noteFolded(key, fp string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.folded[key] == nil {
		d.folded[key] = map[string]bool{}
	}
	d.folded[key][fp] = true
}

// beginFolded starts a run's folded set with its opening input, so a replay of that input steers nothing.
// Any earlier set belonged to a run that is gone.
func (d *chatDedupe) beginFolded(key, fp string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.folded[key] = map[string]bool{fp: true}
}

// clearFolded ends the run on a chat, releasing its folded set.
func (d *chatDedupe) clearFolded(key string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.folded, key)
}
