package builtin

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"strconv"
	"strings"
	"testing"

	"atlas/internal/tools"
)

// zoomPNG builds a deterministic picture: a w×h canvas, red left half, blue right half, so a
// crop knows exactly which colour it must contain and where the seam falls.
func zoomPNG(t *testing.T, w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if x < w/2 {
				img.Set(x, y, color.RGBA{R: 255, A: 255})
			} else {
				img.Set(x, y, color.RGBA{B: 255, A: 255})
			}
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func cropMarkerID(t *testing.T, out string) int64 {
	i := strings.Index(out, "[image:")
	if i < 0 {
		t.Fatalf("no [image:N] marker in tool output: %q", out)
	}
	j := strings.Index(out[i:], "]")
	n, err := strconv.ParseInt(out[i+7:i+j], 10, 64)
	if err != nil {
		t.Fatalf("bad marker in tool output: %q", out)
	}
	return n
}

func decodeArtifactPNG(t *testing.T, path string) image.Image {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// image_zoom crops a saved picture, enlarges the crop into the range the model sees well, saves
// it as an artifact, and queues it for the model through the attach hook. The pixels are
// checked, not just the marker: a crop that silently grabbed the wrong region, or a rescale
// that crushed it back to mush, would pass a text-only assertion.
func TestImageZoomCropsEnlargesAndAttaches(t *testing.T) {
	reg, deps, _, _ := setup(t)
	ctx := context.Background()
	src, err := SaveArtifact(ctx, deps, "deck photo.png", "image/png", zoomPNG(t, 200, 100), "t")
	if err != nil {
		t.Fatal(err)
	}
	var attached []int64
	env := &tools.Env{Agent: "t", AttachImage: func(id int64) { attached = append(attached, id) }}
	tool, ok := reg.Get("image_zoom")
	if !ok {
		t.Fatal("image_zoom is not registered")
	}
	out, err := tool.Run(ctx, env, []byte(`{"id":`+strconv.FormatInt(src.ID, 10)+`,"x":0,"y":0,"w":0.5,"h":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(attached) != 1 {
		t.Fatalf("the crop must be queued for the model exactly once, got %v", attached)
	}
	if id := cropMarkerID(t, out); id != attached[0] {
		t.Fatalf("marker and attached id must agree: marker=%d attached=%v", id, attached)
	}
	art, err := GetArtifact(ctx, deps.DB, attached[0])
	if err != nil {
		t.Fatal(err)
	}
	if art.Mime != "image/png" {
		t.Fatalf("the crop must be PNG (what every vision server accepts), got %s", art.Mime)
	}
	img := decodeArtifactPNG(t, art.Path)
	// the left half of a 200×100 picture is a 100×100 crop: below zoomMinSide, so the long
	// side must be upscaled to exactly zoomMinSide
	if got := img.Bounds().Dx(); got != zoomMinSide || img.Bounds().Dy() != zoomMinSide {
		t.Fatalf("a small crop must be enlarged to zoomMinSide on its long side, got %dx%d", got, img.Bounds().Dy())
	}
	// the crop is the all-red half: pixels sampled across the whole output must be red, never
	// blue — a bilinear that reads outside the crop region would bleed the seam in
	for _, p := range []image.Point{{0, 0}, {img.Bounds().Dx() / 2, 0}, {img.Bounds().Dx() - 1, img.Bounds().Dy() - 1}, {0, img.Bounds().Dy() / 2}} {
		r, _, b, _ := img.At(p.X, p.Y).RGBA()
		if r < 60000 || b > 1000 {
			t.Fatalf("pixel %v must be pure red (the crop never left the red half): r=%d b=%d", p, r, b)
		}
	}
}

// The seam test: cropping a region that straddles the red/blue boundary must produce a genuine
// blend at the seam — nearest-neighbour jaggedness is what image_zoom exists to remove.
func TestImageZoomBlendsAcrossTheSeam(t *testing.T) {
	reg, deps, _, _ := setup(t)
	ctx := context.Background()
	src, err := SaveArtifact(ctx, deps, "seam.png", "image/png", zoomPNG(t, 200, 100), "t")
	if err != nil {
		t.Fatal(err)
	}
	env := &tools.Env{Agent: "t", AttachImage: func(int64) {}}
	tool, _ := reg.Get("image_zoom")
	// x=0.4..0.6: the seam (x=100px of 200) sits exactly at the crop's centre
	out, err := tool.Run(ctx, env, []byte(`{"id":`+strconv.FormatInt(src.ID, 10)+`,"x":0.4,"y":0,"w":0.2,"h":1}`))
	if err != nil {
		t.Fatal(err)
	}
	art, err := GetArtifact(ctx, deps.DB, cropMarkerID(t, out))
	if err != nil {
		t.Fatal(err)
	}
	img := decodeArtifactPNG(t, art.Path)
	r, _, b, _ := img.At(img.Bounds().Dx()/2, img.Bounds().Dy()/2).RGBA()
	// a genuine ~50/50 blend: neither colour may dominate, and both must be substantial —
	// nearest-neighbour would show pure red or pure blue here depending on the rounding
	if r < 15000 || b < 15000 || r > 50000 || b > 50000 {
		t.Fatalf("the crop centre sits on the red/blue seam and must blend both roughly half-half, got r=%d b=%d", r, b)
	}
}

// An oversized crop is brought DOWN to zoomMaxSide: the model downsamples anything larger
// anyway, so extra pixels would only spend context, not attention.
func TestImageZoomCapsOversizedCrops(t *testing.T) {
	reg, deps, _, _ := setup(t)
	ctx := context.Background()
	src, err := SaveArtifact(ctx, deps, "wide.png", "image/png", zoomPNG(t, 3000, 2000), "t")
	if err != nil {
		t.Fatal(err)
	}
	env := &tools.Env{Agent: "t", AttachImage: func(int64) {}}
	tool, _ := reg.Get("image_zoom")
	out, err := tool.Run(ctx, env, []byte(`{"id":`+strconv.FormatInt(src.ID, 10)+`,"x":0,"y":0,"w":1,"h":1}`))
	if err != nil {
		t.Fatal(err)
	}
	art, err := GetArtifact(ctx, deps.DB, cropMarkerID(t, out))
	if err != nil {
		t.Fatal(err)
	}
	img := decodeArtifactPNG(t, art.Path)
	if got := img.Bounds().Dx(); got != zoomMaxSide {
		t.Fatalf("a 3000px-wide crop must be capped to zoomMaxSide, got %d", got)
	}
}

// Guards: the fractions are a contract (0..1, w/h positive), the artifact must exist and be a
// decodable raster, and without an attach hook (a script-internal or harness call) the tool
// still saves the crop and says so instead of crashing.
func TestImageZoomGuards(t *testing.T) {
	reg, deps, _, _ := setup(t)
	ctx := context.Background()
	src, err := SaveArtifact(ctx, deps, "photo.png", "image/png", zoomPNG(t, 64, 64), "t")
	if err != nil {
		t.Fatal(err)
	}
	notImage, err := SaveArtifact(ctx, deps, "notes.txt", "text/plain", []byte("just text"), "t")
	if err != nil {
		t.Fatal(err)
	}
	tool, _ := reg.Get("image_zoom")
	for _, c := range []struct {
		name, args string
	}{
		{"width zero", `{"id":` + strconv.FormatInt(src.ID, 10) + `,"x":0,"y":0,"w":0,"h":1}`},
		{"height over one", `{"id":` + strconv.FormatInt(src.ID, 10) + `,"x":0,"y":0,"w":0.5,"h":1.5}`},
		{"x negative", `{"id":` + strconv.FormatInt(src.ID, 10) + `,"x":-0.1,"y":0,"w":0.5,"h":1}`},
		{"x at one", `{"id":` + strconv.FormatInt(src.ID, 10) + `,"x":1,"y":0,"w":0.5,"h":1}`},
		{"missing artifact", `{"id":9999,"x":0,"y":0,"w":0.5,"h":1}`},
		{"not a picture", `{"id":` + strconv.FormatInt(notImage.ID, 10) + `,"x":0,"y":0,"w":0.5,"h":1}`},
	} {
		if _, err := tool.Run(ctx, &tools.Env{Agent: "t"}, []byte(c.args)); err == nil {
			t.Fatalf("%s: expected an error", c.name)
		}
	}
	// no attach hook: the crop is still saved and the output explains why no picture follows
	out, err := run(t, reg, "image_zoom", map[string]any{"id": src.ID, "x": 0, "y": 0, "w": 0.5, "h": 1})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "No picture can be attached") {
		t.Fatalf("without a hook the output must say no picture follows, got %q", out)
	}
}
