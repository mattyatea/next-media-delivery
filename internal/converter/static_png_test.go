package converter

import (
	"bytes"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/h2non/bimg"
	"github.com/highemerly/media-delivery/internal/variant"
)

func TestStaticMatchesDefaultPNGCompression(t *testing.T) {
	c := newTestConverter(0)
	jpg, err := os.ReadFile("../../assets/test-large.jpg")
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"small":   solidPNG(t, 64, 36),
		"resized": solidPNG(t, 2304, 300),
		"jpeg":    jpg,
		"gif":     buildAnimatedGIF(t),
		"apng":    buildAPNG(t),
	} {
		t.Run(name, func(t *testing.T) {
			size, err := bimg.NewImage(data).Size()
			if err != nil {
				t.Fatal(err)
			}
			opts := bimg.Options{Type: bimg.PNG, Compression: 6}
			setResize(&opts, size, staticMaxDimension, staticMaxDimension)
			png, err := bimg.NewImage(data).Process(opts)
			if err != nil {
				t.Fatal(err)
			}
			want, err := c.convertWebP(png, bimg.Options{})
			if err != nil {
				t.Fatal(err)
			}
			got, err := c.Convert(t.Context(), Request{Data: data, Variant: variant.Static})
			if err != nil {
				t.Fatal(err)
			}
			if got.ContentType != want.ContentType || !bytes.Equal(got.Data, want.Data) {
				t.Fatal("static response changed")
			}
		})
	}
}

func TestVariantWork(t *testing.T) {
	c := newTestConverter(0)
	c.variants.observe(-1, time.Second)
	c.variants.observe(variant.OGP+1, time.Second)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				c.variants.observe(variant.Static, 5*time.Millisecond)
			}
		})
	}
	var out strings.Builder
	c.WriteVariantMetrics(&out)
	wg.Wait()
	out.Reset()
	if _, err := c.Convert(t.Context(), Request{Data: []byte("invalid"), Variant: variant.Preview}); err == nil {
		t.Fatal("expected invalid input to fail")
	}
	c.WriteVariantMetrics(&out)
	for _, want := range []string{
		`nmd_conversions_total{variant="static"} 400`,
		`nmd_conversion_seconds_total{variant="static"} 2.000000000`,
		`nmd_conversions_total{variant="preview"} 1`,
		`nmd_conversions_total{variant="raw"} 0`,
	} {
		if !strings.Contains(out.String(), want+"\n") {
			t.Errorf("missing %q:\n%s", want, out.String())
		}
	}
}
