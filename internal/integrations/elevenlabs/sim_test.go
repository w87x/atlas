package elevenlabs

import (
	"context"
	"testing"

	"atlas/internal/settings"
	"atlas/internal/testutil"
)

func TestSimGeneration(t *testing.T) {
	d := testutil.DB(t)
	svc := &Service{
		Settings: settings.New(d.Pool),
		Sim:      true,
		Save:     func(ctx context.Context, name, mime string, data []byte, by string) (int64, error) { return 7, nil },
	}
	ctx := context.Background()

	// The simulated plan.
	sub := svc.simSubscription()
	if sub.Tier != "simulated" || sub.Status != "active" {
		t.Fatalf("subscription = %+v", sub)
	}

	// Speech: a real artifact through the real store, the fixture voice list
	// resolving the default voice.
	m, err := svc.simSpeak(ctx, "hello world", "", "sim")
	if err != nil {
		t.Fatal(err)
	}
	if m.ID != 7 || m.Bytes != 32_000 || m.MIME != "audio/mpeg" {
		t.Fatalf("speech = %+v", m)
	}
	if m.Voice != "Atlas" {
		t.Fatalf("voice = %q, want the fixture default", m.Voice)
	}
	if m.Left != simCredits-m.Credit {
		t.Fatalf("credits: left %d, used %d, plan %d", m.Left, m.Credit, simCredits)
	}

	// Sound effects and images.
	sfx, err := svc.simSoundEffect(ctx, "boom", 2, "sim")
	if err != nil {
		t.Fatal(err)
	}
	if sfx.Bytes != 16_000 || sfx.Credit != 80 {
		t.Fatalf("sfx = %+v", sfx)
	}
	img, err := svc.simImage(ctx, "a lake at dawn", "sim")
	if err != nil {
		t.Fatal(err)
	}
	if img.MIME != "image/png" || img.Bytes != len(simImageBytes()) {
		t.Fatalf("image = %+v", img)
	}

	// Empty input is still rejected.
	if _, err := svc.simSpeak(ctx, "   ", "", "sim"); err == nil {
		t.Fatal("empty speech should be refused")
	}
}
