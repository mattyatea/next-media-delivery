package converter

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"math"
	"testing"

	"github.com/h2non/bimg"
	"github.com/highemerly/media-delivery/internal/format"
	"github.com/highemerly/media-delivery/internal/variant"
)

// solidPNG builds a PNG of the given size. A gradient keeps the WebP encoder
// honest; the tests only read the output dimensions.
func solidPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

// emoji and avatar keep Misskey's geometry: the height is capped and the width
// follows the aspect ratio. A wide image must not be squeezed into a square
// box, otherwise its long edge loses pixels (4000x800 was 128x25 before).
func TestConvertEmojiAvatarSize(t *testing.T) {
	c := newTestConverter(0)

	tests := []struct {
		name          string
		srcW, srcH    int
		variant       variant.Variant
		wantW, wantH  int
		wantMaxHeight int
	}{
		{"wide emoji keeps its width", 1000, 200, variant.Emoji, 640, 128, 128},
		{"wide avatar keeps its width", 1000, 800, variant.Avatar, 400, 320, 320},
		{"square emoji", 1000, 1000, variant.Emoji, 128, 128, 128},
		{"tall emoji", 200, 2000, variant.Emoji, 12, 128, 128},
		{"small emoji is not enlarged", 100, 50, variant.Emoji, 100, 50, 50},
		{"wide image shorter than the avatar cap is left alone", 1000, 200, variant.Avatar, 1000, 200, 200},
		{"preview still fits in 200x200", 1000, 200, variant.Preview, 200, 40, 40},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := c.Convert(context.Background(), Request{
				Data:    solidPNG(t, tt.srcW, tt.srcH),
				Variant: tt.variant,
				Format:  format.WebP,
			})
			if err != nil {
				t.Fatalf("Convert: %v", err)
			}
			size, err := bimg.NewImage(res.Data).Size()
			if err != nil {
				t.Fatalf("size: %v", err)
			}
			if size.Width != tt.wantW || size.Height != tt.wantH {
				t.Errorf("dimensions = %dx%d, want %dx%d", size.Width, size.Height, tt.wantW, tt.wantH)
			}
			if size.Height > tt.wantMaxHeight {
				t.Errorf("height = %d, want <= %d", size.Height, tt.wantMaxHeight)
			}
			// Rounded output may be off by one pixel, not more.
			wantW := int(math.Round(float64(tt.srcW) * float64(size.Height) / float64(tt.srcH)))
			if diff := size.Width - wantW; diff < -1 || diff > 1 {
				t.Errorf("width = %d, want %d (+-1) for %dx%d", size.Width, wantW, tt.srcW, tt.srcH)
			}
		})
	}
}

// Resizing still needs the original dimensions when the pixel limit is off.
// Exactly MaxPixels is allowed; one pixel over must fail before conversion.
func TestPreviewSizeWithPixelLimit(t *testing.T) {
	const pixels = 400 * 240
	src := solidPNG(t, 400, 240)
	for _, tc := range []struct {
		mime   string
		format format.OutputFormat
	}{
		{"image/webp", format.WebP},
		{"image/avif", format.AVIF},
	} {
		t.Run(tc.mime, func(t *testing.T) {
			if tc.format == format.AVIF && (!bimg.IsTypeSupportedSave(bimg.AVIF) || !bimg.IsTypeSupported(bimg.AVIF)) {
				t.Skip("libvips has no AVIF support")
			}
			req := Request{Data: src, Variant: variant.Preview, Format: tc.format}
			for _, limit := range []int64{0, pixels} {
				res, err := newInputTestConverter(limit).Convert(t.Context(), req)
				if err != nil {
					t.Fatalf("limit=%d: %v", limit, err)
				}
				size, err := bimg.NewImage(res.Data).Size()
				if err != nil || res.ContentType != tc.mime || size.Width != 200 || size.Height != 120 {
					t.Errorf("limit=%d: got %s %v, err=%v; want %s 200x120", limit, res.ContentType, size, err, tc.mime)
				}
			}
			if _, err := newInputTestConverter(pixels-1).Convert(t.Context(), req); !errors.Is(err, ErrTooManyPixels) {
				t.Errorf("over limit: got %v, want ErrTooManyPixels", err)
			}
		})
	}
}

// An image that already fits is only re-encoded: no Width/Height reaches bimg,
// so its Force path (vips_affine) does not resample the pixels.
func TestConvertNoResizeWhenFits(t *testing.T) {
	c := newTestConverter(0)
	src := solidPNG(t, 100, 50)

	for _, v := range []variant.Variant{variant.Emoji, variant.Avatar, variant.Preview, variant.OGP} {
		res, err := c.Convert(context.Background(), Request{Data: src, Variant: v, Format: format.WebP})
		if err != nil {
			t.Fatalf("%v: Convert: %v", v, err)
		}
		size, err := bimg.NewImage(res.Data).Size()
		if err != nil {
			t.Fatalf("%v: size: %v", v, err)
		}
		if size.Width != 100 || size.Height != 50 {
			t.Errorf("%v: dimensions = %dx%d, want 100x50", v, size.Width, size.Height)
		}
	}
}

// static is the thumbnail URL for remote files, so its long edge is capped at
// 2048 (the old proxy's max_pixels). Smaller images are not enlarged.
func TestConvertStaticSize(t *testing.T) {
	c := newTestConverter(0)
	tests := []struct {
		srcW, srcH   int
		wantW, wantH int
	}{
		{2400, 1600, 2048, 1365},
		{4000, 800, 2048, 409},
		{640, 480, 640, 480},
		{800, 3000, 546, 2048},
	}
	for _, tt := range tests {
		res, err := c.Convert(context.Background(), Request{
			Data: solidPNG(t, tt.srcW, tt.srcH), Variant: variant.Static, Format: format.WebP,
		})
		if err != nil {
			t.Fatalf("%dx%d: Convert: %v", tt.srcW, tt.srcH, err)
		}
		size, err := bimg.NewImage(res.Data).Size()
		if err != nil {
			t.Fatalf("%dx%d: size: %v", tt.srcW, tt.srcH, err)
		}
		if size.Width != tt.wantW || size.Height != tt.wantH {
			t.Errorf("%dx%d: dimensions = %dx%d, want %dx%d", tt.srcW, tt.srcH, size.Width, size.Height, tt.wantW, tt.wantH)
		}
	}
}

// The OGP cap stays width-first: a 2400x1600 image becomes 1200x800.
func TestConvertOGPSize(t *testing.T) {
	c := newTestConverter(0)
	res, err := c.Convert(context.Background(), Request{
		Data: solidPNG(t, 2400, 1600), Variant: variant.OGP, Format: format.WebP,
	})
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	size, err := bimg.NewImage(res.Data).Size()
	if err != nil {
		t.Fatalf("size: %v", err)
	}
	if size.Width != 1200 || size.Height != 800 {
		t.Errorf("dimensions = %dx%d, want 1200x800", size.Width, size.Height)
	}
}
