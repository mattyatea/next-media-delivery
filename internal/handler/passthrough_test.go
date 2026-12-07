package handler

// Tests for the fork's passthrough of small ICO / BMP that the converter does
// not accept (URL-preview favicons).

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"testing"

	"github.com/highemerly/media-delivery/internal/converter"
	"github.com/highemerly/media-delivery/internal/fetcher"
)

// tinyICO builds a 1x1 32-bit BMP-in-ICO favicon.
func tinyICO() []byte {
	var b bytes.Buffer
	le := binary.LittleEndian
	// ICONDIR
	binary.Write(&b, le, uint16(0)) //nolint:errcheck
	binary.Write(&b, le, uint16(1)) //nolint:errcheck // type: icon
	binary.Write(&b, le, uint16(1)) //nolint:errcheck // count
	dib := new(bytes.Buffer)
	// BITMAPINFOHEADER (height is doubled for the AND mask)
	for _, v := range []any{uint32(40), int32(1), int32(2), uint16(1), uint16(32), uint32(0), uint32(0), int32(0), int32(0), uint32(0), uint32(0)} {
		binary.Write(dib, le, v) //nolint:errcheck
	}
	dib.Write([]byte{0, 0, 255, 255}) // one BGRA pixel
	dib.Write([]byte{0, 0, 0, 0})     // AND mask row (padded to 4 bytes)
	// ICONDIRENTRY
	b.Write([]byte{1, 1, 0, 0})
	binary.Write(&b, le, uint16(1))         //nolint:errcheck // planes
	binary.Write(&b, le, uint16(32))        //nolint:errcheck // bpp
	binary.Write(&b, le, uint32(dib.Len())) //nolint:errcheck
	binary.Write(&b, le, uint32(6+16))      //nolint:errcheck // offset
	b.Write(dib.Bytes())
	return b.Bytes()
}

type bodyFetcher struct {
	body []byte
	ct   string
}

func (f *bodyFetcher) Fetch(_ context.Context, _ string) (*fetcher.Result, error) {
	return &fetcher.Result{
		Body:        io.NopCloser(bytes.NewReader(f.body)),
		ContentType: f.ct,
		Size:        int64(len(f.body)),
		StatusCode:  http.StatusOK,
	}, nil
}

func TestUnsupportedFaviconPassedThrough(t *testing.T) {
	ico := tinyICO()
	fh := newForkHandler(t, &bodyFetcher{body: ico, ct: "image/vnd.microsoft.icon"}, "")
	// The real converter: ICO is not an allowed libvips input.
	fh.h.deps.Converter = converter.New(converter.Config{Concurrency: 1, WebPQuality: 80, MaxPixels: 1 << 20})

	rec := fh.get("https://site.example/favicon.ico", "preview=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (Nmd-Cache %q), want 200", rec.Code, rec.Header().Get("Nmd-Cache"))
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/x-icon" {
		t.Errorf("Content-Type = %q, want image/x-icon", ct)
	}
	if !bytes.Equal(rec.Body.Bytes(), ico) {
		t.Error("body is not the original favicon")
	}
	if ck := rec.Header().Get("Nmd-Cache-Key"); len(ck) < 3 || ck[len(ck)-3:] != "c=y" {
		t.Errorf("Nmd-Cache-Key = %q, want cacheable", ck)
	}

	// Badge needs a real PNG: still an error.
	rec = fh.get("https://site.example/favicon2.ico", "badge=1")
	if rec.Code != http.StatusBadGateway {
		t.Errorf("badge: status = %d, want 502", rec.Code)
	}
}

func TestLargeUnsupportedNotPassedThrough(t *testing.T) {
	big := append([]byte("BM"), make([]byte, passthroughMaxSize)...)
	fh := newForkHandler(t, &bodyFetcher{body: big, ct: "image/bmp"}, "")
	fh.h.deps.Converter = converter.New(converter.Config{Concurrency: 1, WebPQuality: 80, MaxPixels: 1 << 20})
	rec := fh.get("https://site.example/big.bmp", "preview=1")
	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502 (over the passthrough size)", rec.Code)
	}
}
