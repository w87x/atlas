package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif" // gif registers its decoder only; image.Decode picks by magic bytes
	_ "image/jpeg"
	"image/png"
	"math"
	"os"

	"atlas/internal/tools"
)

// A vision model sees a whole photo downsampled to its encoder resolution, so small detail — the
// total on a receipt, the text on a label, a licence plate across the street — arrives as a handful
// of pixels and the model guesses. image_zoom crops a rectangle out of a picture the run already
// holds (an [image:N] artifact: an upload or an image_fetch download) and hands the crop back as a
// NEW picture on the next model message, enlarged to a size the encoder samples well. The model
// cannot rescale pictures itself, and it cannot look twice: without this the only options are
// guessing or asking the user to describe the region.

const (
	// zoomMinSide upscales a small crop to this long side: fine detail the model would otherwise
	// never see at full-photo resolution gets real pixel budget. Vision encoders roughly tile the
	// image into ~28px patches, so 1024px on the long side is detail-rich without waste.
	zoomMinSide = 1024
	// zoomMaxSide caps a crop that was already big: the model downsamples anything larger anyway,
	// so more pixels would only spend context, not attention.
	zoomMaxSide = 1536
)

type zoomDims struct {
	srcW, srcH int // the crop as it sat in the source picture
	outW, outH int // the rescaled size that reaches the model
}

// zoomCrop extracts the rectangle (fractions of the source, x/y = top-left, w/h = size) and
// rescales it bilinearly so its long side lands between zoomMinSide and zoomMaxSide. Fractions,
// not pixels, so the model needs no dimensions and a slightly-too-big guess is simply clamped to
// the picture edge rather than rejected.
func zoomCrop(src image.Image, x, y, w, h float64) (*image.RGBA, zoomDims) {
	b := src.Bounds()
	x0 := b.Min.X + int(math.Round(x*float64(b.Dx())))
	y0 := b.Min.Y + int(math.Round(y*float64(b.Dy())))
	x1 := b.Min.X + int(math.Round(math.Min(1, x+w)*float64(b.Dx())))
	y1 := b.Min.Y + int(math.Round(math.Min(1, y+h)*float64(b.Dy())))
	if x1 <= x0 {
		x1 = x0 + 1 // rounding at the very edge: still a one-pixel column, not a crash
	}
	if y1 <= y0 {
		y1 = y0 + 1
	}
	if x1 > b.Max.X {
		x1 = b.Max.X
	}
	if y1 > b.Max.Y {
		y1 = b.Max.Y
	}
	cw, ch := x1-x0, y1-y0
	long := cw
	if ch > long {
		long = ch
	}
	outW, outH := cw, ch
	if long < zoomMinSide {
		s := float64(zoomMinSide) / float64(long)
		outW, outH = int(math.Round(s*float64(cw))), int(math.Round(s*float64(ch)))
	} else if long > zoomMaxSide {
		s := float64(zoomMaxSide) / float64(long)
		outW, outH = int(math.Round(s*float64(cw))), int(math.Round(s*float64(ch)))
	}
	return bilinear(src, image.Rect(x0, y0, x1, y1), outW, outH), zoomDims{srcW: cw, srcH: ch, outW: outW, outH: outH}
}

// bilinear rescales a region of src to outW×outH, sampling destination pixel centers back into the
// source (so the whole region is covered, no off-by-one column) and blending the four neighbours
// around each sample point. stdlib-only on purpose (x/image is not otherwise a dependency), and
// nearest-neighbour — the only thing stdlib offers — turns text into jagged grey mush exactly
// where the zoom was supposed to make it readable.
func bilinear(src image.Image, r image.Rectangle, outW, outH int) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, outW, outH))
	if outW <= 0 || outH <= 0 {
		return dst
	}
	for dy := 0; dy < outH; dy++ {
		sy := (float64(dy)+0.5)/float64(outH)*float64(r.Dy()) + float64(r.Min.Y) - 0.5
		y0 := int(math.Floor(sy))
		fy := sy - float64(y0)
		if y0 < r.Min.Y {
			y0, fy = r.Min.Y, 0 // clamp: the half-pixel beyond the edge repeats it
		}
		if y0+1 > r.Max.Y-1 {
			if y0 > r.Max.Y-1 {
				y0, fy = r.Max.Y-1, 0
			} else {
				fy = 0
			}
		}
		for dx := 0; dx < outW; dx++ {
			sx := (float64(dx)+0.5)/float64(outW)*float64(r.Dx()) + float64(r.Min.X) - 0.5
			x0 := int(math.Floor(sx))
			fx := sx - float64(x0)
			if x0 < r.Min.X {
				x0, fx = r.Min.X, 0
			}
			if x0+1 > r.Max.X-1 {
				if x0 > r.Max.X-1 {
					x0, fx = r.Max.X-1, 0
				} else {
					fx = 0
				}
			}
			p00, p01 := src.At(x0, y0), src.At(x0+1, y0)
			p10, p11 := src.At(x0, y0+1), src.At(x0+1, y0+1)
			r0, g0, b0, a0 := p00.RGBA()
			r1, g1, b1, _ := p01.RGBA()
			r2, g2, b2, _ := p10.RGBA()
			r3, g3, b3, _ := p11.RGBA()
			// the alpha of the four is shared below; per-pixel alpha blending would skew
			// semi-transparent overlays toward whatever sits behind them
			blend := func(v0, v1, v2, v3 uint32) uint8 {
				top := float64(v0)*(1-fx)*(1-fy) + float64(v1)*fx*(1-fy)
				bot := float64(v2)*(1-fx)*fy + float64(v3)*fx*fy
				return uint8(uint32(top+bot) >> 8)
			}
			i := dst.PixOffset(dx, dy)
			dst.Pix[i] = blend(r0, r1, r2, r3)
			dst.Pix[i+1] = blend(g0, g1, g2, g3)
			dst.Pix[i+2] = blend(b0, b1, b2, b3)
			dst.Pix[i+3] = uint8(a0 >> 8)
		}
	}
	return dst
}

func registerImageZoom(reg *tools.Registry, d Deps) {
	reg.Register(&tools.Tool{
		Name: "image_zoom", Category: "files", Base: true, Risk: tools.RiskWrite, Auto: true,
		Description: "Look closely at part of a picture. Crops a rectangle out of an image you were already shown or downloaded (the [image:N] artifact) and attaches the crop to your next message as a new, enlarged picture. Use it whenever something in an image is too small to read — a total on a receipt, text on a label, a detail in a diagram. x,y is the top-left corner of the crop and w,h its size, all fractions of the whole picture (0..1), so x=0.2,y=0.3,w=0.5,h=0.4 is a middle patch. Erring too big is safe: the crop is clamped to the picture.",
		Params: tools.Obj("id,x,y,w,h",
			tools.Int("id", "the picture: the N of an [image:N] marker, or the id of a picture the user attached"),
			tools.Num("x", "left edge of the crop, 0..1"),
			tools.Num("y", "top edge of the crop, 0..1"),
			tools.Num("w", "width of the crop, 0..1"),
			tools.Num("h", "height of the crop, 0..1")),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[struct {
				ID int64   `json:"id"`
				X  float64 `json:"x"`
				Y  float64 `json:"y"`
				W  float64 `json:"w"`
				H  float64 `json:"h"`
			}](raw)
			if err != nil {
				return "", err
			}
			if a.W <= 0 || a.H <= 0 || a.W > 1 || a.H > 1 || a.X < 0 || a.X >= 1 || a.Y < 0 || a.Y >= 1 {
				return "", fmt.Errorf("x, y, w and h are fractions of the whole picture: 0 <= x,y < 1 and 0 < w,h <= 1 (got x=%.2f y=%.2f w=%.2f h=%.2f)", a.X, a.Y, a.W, a.H)
			}
			art, err := GetArtifact(ctx, d.DB, a.ID)
			if err != nil {
				return "", err
			}
			b, err := os.ReadFile(art.Path)
			if err != nil {
				return "", err
			}
			src, _, err := image.Decode(bytes.NewReader(b))
			if err != nil {
				return "", fmt.Errorf("artifact #%d is not a decodable raster image (PNG, JPEG or GIF): %v", a.ID, err)
			}
			crop, dims := zoomCrop(src, a.X, a.Y, a.W, a.H)
			var buf bytes.Buffer
			if err := png.Encode(&buf, crop); err != nil {
				return "", err
			}
			// a crop inherits the taint of the picture it came from (and of the run): fetched
			// from web content, it is web content — the derived picture must not launder that
			o := ArtifactOpts{Tainted: art.Tainted || env.Tainted, SessionID: env.SessionID, TTL: MaxArtifactTTL}
			out, err := SaveArtifactOpts(ctx, d, fmt.Sprintf("crop of image #%d", art.ID), "image/png", buf.Bytes(), env.Agent, o)
			if err != nil {
				return "", err
			}
			if env.AttachImage == nil { // a script-internal or harness call: no model turn follows
				return fmt.Sprintf("[image:%d] Crop saved (%dx%d). No picture can be attached in this context; read the artifact if the pixels matter.", out.ID, dims.outW, dims.outH), nil
			}
			env.AttachImage(out.ID)
			return fmt.Sprintf("[image:%d] Crop of [image:%d] — %dx%d from a %dx%d region, upscaled — is attached to your next message as a picture: look at it there. Put the marker in your reply only if the user should also see the crop.", out.ID, art.ID, dims.outW, dims.outH, dims.srcW, dims.srcH), nil
		},
	})
}
