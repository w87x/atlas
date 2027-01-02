package watchpage

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"atlas/internal/netguard"
)

// One page fetch is bounded the way the web tools are: 30 seconds end to end
// and at most 10 MB of body, under netguard's private-address rules.
const (
	fetchTimeout = 30 * time.Second
	maxPageBytes = 10 << 20
	userAgent    = "Mozilla/5.0 (atlas)"

	// minTextRunes is the least plain text a real page has. Anything shorter
	// is a redirect stub, an SPA shell or a near-empty error page pretending
	// to be content, and becomes an error state rather than a value.
	minTextRunes = 50

	// valueMaxRunes caps what a snapshot stores in last_value. The comparison
	// that decides alerts runs on the full fingerprint, so the clip only
	// bounds display size and never merges two different observations.
	valueMaxRunes = 2000
)

// netguardClient builds the guarded fetch client; tests swap in a
// private-allowing one against local fixtures.
func netguardClient(allowPrivate bool) *http.Client {
	return netguard.Client(allowPrivate, fetchTimeout)
}

// observation is what one fetch produced: the watched value as extracted from
// the page's plain text — fingerprinted in full, stored clipped — or an error
// state: a fetch failure, a too-short page, or an extract regex that stopped
// matching.
type observation struct {
	value string
	hash  string
	err   bool
}

// errorObservation wraps an error as an error-state observation.
func errorObservation(err error) observation {
	v := errPrefix + truncateRunes(err.Error(), valueMaxRunes)
	return observation{value: v, hash: hashOf(v), err: true}
}

// observe fetches one watch's page and pulls the watched value out of it. A
// stored extract that no longer compiles (nothing in the tool path can store
// one, but a hand-edited row can) also lands as an error state: it heals on
// the next watch_read_page edit instead of wedging the row.
func (s *Service) observe(ctx context.Context, w watch) (observation, error) {
	if s.Sim {
		return s.simObserve(w), nil
	}
	text, err := s.fetchText(ctx, w.URL)
	if err != nil {
		return errorObservation(err), nil
	}
	if n := utf8.RuneCountInString(text); n < minTextRunes {
		return errorObservation(fmt.Errorf("page text is only %d characters", n)), nil
	}
	var re *regexp.Regexp
	if w.Extract != "" {
		re, err = regexp.Compile(w.Extract)
		if err != nil {
			return errorObservation(fmt.Errorf("extract pattern no longer compiles: %v", err)), nil
		}
	}
	value, ok := applyExtract(re, text)
	if !ok {
		return errorObservation(errors.New("the page text has no match for the extract pattern")), nil
	}
	return observation{value: value, hash: hashOf(value)}, nil
}

// fetchText GETs one watched page under the web tools' guards — private
// addresses refused unless allowed, redirects re-checked, the read capped —
// and returns its plain text: tags, script and style bodies removed,
// entities unescaped, whitespace collapsed.
func (s *Service) fetchText(ctx context.Context, pageURL string) (string, error) {
	if !s.allowPrivate {
		if err := netguard.CheckURL(ctx, pageURL); err != nil {
			return "", err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
	if err != nil {
		return "", fmt.Errorf("invalid page URL: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "text/html, application/xhtml+xml, text/plain, */*")

	client := s.client
	if client == nil {
		client = netguardClient(s.allowPrivate)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPageBytes))
	if err != nil {
		return "", fmt.Errorf("reading the page body: %w", err)
	}
	return stripTags(string(body)), nil
}

// noiseRe drops script and style bodies: inline JS carries per-deploy
// fingerprints that would flip a whole-page watch on every visit, and no
// user means to watch it.
var noiseRe = regexp.MustCompile(`(?is)<(script|style)\b[^>]*>.*?</(script|style)\b[^>]*>`)

// tagRe is the flat tag stripper applied once the noisy blocks are gone.
var tagRe = regexp.MustCompile(`(?s)<[^>]*>`)

// stripTags reduces a page to single-line plain text: script/style bodies and
// tags go, HTML entities are unescaped, whitespace collapses. The extract
// regex and the whole-page fingerprint both run on this form.
func stripTags(s string) string {
	s = noiseRe.ReplaceAllString(s, " ")
	s = tagRe.ReplaceAllString(s, " ")
	return strings.Join(strings.Fields(html.UnescapeString(s)), " ")
}

// applyExtract pulls the watched value out of a page's plain text: the
// extract regex's first capture group when it has one, else the whole match;
// the whole text when there is no regex. A pattern that does not match, or
// matches nothing but empty space, is a miss.
func applyExtract(re *regexp.Regexp, text string) (string, bool) {
	if re == nil {
		return text, true
	}
	m := re.FindStringSubmatch(text)
	if m == nil {
		return "", false
	}
	v := m[0]
	if len(m) > 1 {
		v = m[1]
	}
	if v = strings.TrimSpace(v); v == "" {
		return "", false
	}
	return v, true
}

// hashOf fingerprints an observation by its full text. The stored last_value
// is a clipped copy for display and diffs, but alerts compare fingerprints,
// so clipping can never make two different observations look alike.
func hashOf(s string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(s)))
}
