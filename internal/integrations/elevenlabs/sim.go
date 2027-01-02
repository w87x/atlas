package elevenlabs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The sim lane: a simulated atlas still speaks, still scores, still paints —
// with fixture media instead of the API. The artifacts are real (store() is
// local), deterministic, and free: no key, no credits, no voice library. The
// voice resolution still runs the real path — it answers from the fixture
// voice list below, so an unknown voice gets the same suggestion the API would.

// simCredits is what the simulated plan has left, for the Media.Left figure.
const simCredits = int64(98_000)

var simVoices = []Voice{
	{ID: "simJBRk", Name: "Atlas", Category: "simulated"},
	{ID: "simEcho", Name: "Echo", Category: "simulated"},
	{ID: "simNova", Name: "Nova", Category: "simulated"},
}

func (s *Service) simSubscription() *Subscription {
	return &Subscription{
		Tier:      "simulated",
		Used:      2_000,
		Limit:     100_000,
		Status:    "active",
		ResetUnix: time.Now().Add(30 * 24 * time.Hour).Unix(),
	}
}

func (s *Service) simSpeak(ctx context.Context, text, voice, by string) (*Media, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errors.New("nothing to say")
	}
	if n := len([]rune(text)); n > 5000 {
		return nil, fmt.Errorf("text is %d characters; keep it under 5000 per call (split it up)", n)
	}
	cost := int64(float64(len([]rune(text))) * costPerChar(s.cfg(ctx).ModelID))
	_, vname, err := s.resolveVoice(ctx, voice) // answered by the fixture voice list
	if err != nil {
		return nil, err
	}
	audio := simAudio(32_000)
	name := "speech-" + slug(text, 32) + ".mp3"
	id, err := s.store(ctx, name, "audio/mpeg", audio, by)
	if err != nil {
		return nil, err
	}
	return &Media{ID: id, Name: name, MIME: "audio/mpeg", Bytes: len(audio), Credit: cost, Left: simCredits - cost, Voice: vname}, nil
}

func (s *Service) simSoundEffect(ctx context.Context, prompt string, durationS float64, by string) (*Media, error) {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return nil, errors.New("describe the sound")
	}
	cost := int64(200)
	if durationS > 0 {
		durationS = min(max(durationS, 0.5), 22)
		cost = int64(durationS * 40)
	}
	audio := simAudio(16_000)
	name := "sfx-" + slug(prompt, 32) + ".mp3"
	id, err := s.store(ctx, name, "audio/mpeg", audio, by)
	if err != nil {
		return nil, err
	}
	return &Media{ID: id, Name: name, MIME: "audio/mpeg", Bytes: len(audio), Credit: cost, Left: simCredits - cost}, nil
}

func (s *Service) simImage(ctx context.Context, prompt, by string) (*Media, error) {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return nil, errors.New("describe the image")
	}
	img := simImageBytes()
	name := "image-" + slug(prompt, 32) + ".png"
	id, err := s.store(ctx, name, "image/png", img, by)
	if err != nil {
		return nil, err
	}
	return &Media{ID: id, Name: name, MIME: "image/png", Bytes: len(img)}, nil
}

// simAudio is a deterministic stand-in for generated audio: an ID3v2 header
// followed by MPEG frame syncs and filler. Real enough to be an artifact,
// identical every run so the simulated world never drifts.
func simAudio(n int) []byte {
	b := []byte("ID3\x03\x00\x00\x00\x00\x00\x00")
	for len(b) < n {
		b = append(b, 0xFF, 0xFB, 0x90, 0x00)
	}
	return b[:n]
}

// simImageBytes is a fake PNG: the magic and an IHDR, then filler. An
// artifact, not a decodable picture.
func simImageBytes() []byte {
	b := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x02\x00\x00\x00\x90wS\xde")
	for len(b) < 2048 {
		b = append(b, byte(len(b)%251))
	}
	return b
}
