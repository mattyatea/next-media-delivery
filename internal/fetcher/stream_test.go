package fetcher

// Tests for the fork's streaming of video / audio (media probe and Open).

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var mp4Bytes = append([]byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 2, 0, 'i', 's', 'o', '2', 'm', 'p', '4', '1'}, make([]byte, 1000)...)

func TestSniffStreamableMedia(t *testing.T) {
	mov := append([]byte{0, 0, 0, 20, 'f', 't', 'y', 'p', 'q', 't', ' ', ' ', 0, 0, 2, 0, 'q', 't', ' ', ' '}, make([]byte, 100)...)
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	cases := []struct {
		name, declared string
		body           []byte
		want           string
	}{
		{"declared video", "video/mp4", png, "video/mp4"},
		{"declared audio with params", "audio/ogg; codecs=opus", nil, "audio/ogg; codecs=opus"},
		{"declared upper case", "Video/MP4", nil, "Video/MP4"},
		{"declared image is not streamed", "image/png", mp4Bytes, ""},
		{"octet-stream mp4", "application/octet-stream", mp4Bytes, "video/mp4"},
		{"binary/octet-stream mp4", "binary/octet-stream", mp4Bytes, "video/mp4"},
		{"no type mp4", "", mp4Bytes, "video/mp4"},
		{"octet-stream quicktime", "application/octet-stream", mov, "video/quicktime"},
		{"octet-stream png", "application/octet-stream", png, ""},
		{"octet-stream html", "application/octet-stream", []byte("<html><body>x"), ""},
		{"short body", "application/octet-stream", []byte{0, 1}, ""},
	}
	for _, c := range cases {
		br := bufio.NewReaderSize(bytes.NewReader(c.body), sniffLen)
		if got := SniffStreamableMedia(c.declared, br); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
		// Peeking leaves every byte in the reader.
		rest, _ := io.ReadAll(br)
		if !bytes.Equal(rest, c.body) && !(len(rest) == 0 && len(c.body) == 0) {
			t.Errorf("%s: sniffing consumed bytes (%d left of %d)", c.name, len(rest), len(c.body))
		}
	}
}

func TestFetchMediaProbe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v":
			w.Header().Set("Content-Type", "video/mp4")
			w.Write(mp4Bytes) //nolint:errcheck
		case "/o":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write(mp4Bytes) //nolint:errcheck
		case "/big":
			// Over MaxFileSize (1 MiB): the probe must stop before reading it.
			w.Header().Set("Content-Type", "video/mp4")
			w.Write(make([]byte, 2<<20)) //nolint:errcheck
		default:
			w.Header().Set("Content-Type", "image/png")
			w.Write([]byte("\x89PNG\r\n\x1a\nimage")) //nolint:errcheck
		}
	}))
	defer srv.Close()
	f := newLoopbackFetcher("")
	probe := WithMediaProbe(context.Background())

	for path, want := range map[string]string{"/v": "video/mp4", "/o": "video/mp4", "/big": "video/mp4"} {
		_, err := f.Fetch(probe, srv.URL+path)
		var sm *StreamMediaError
		if !errors.As(err, &sm) || sm.ContentType != want {
			t.Errorf("%s with probe: err = %v, want StreamMediaError %q", path, err, want)
		}
	}
	// An image under the probe is fetched as before, all bytes intact.
	res, err := f.Fetch(probe, srv.URL+"/img")
	if err != nil {
		t.Fatal(err)
	}
	if string(res.Body) != "\x89PNG\r\n\x1a\nimage" {
		t.Errorf("image body = %q", res.Body)
	}
	// Without the probe a video is buffered (and MAX_FILE_SIZE applies) as before.
	if res, err := f.Fetch(context.Background(), srv.URL+"/v"); err != nil || !bytes.Equal(res.Body, mp4Bytes) {
		t.Errorf("no probe: res %+v, err %v", res, err)
	}
	if _, err := f.Fetch(context.Background(), srv.URL+"/big"); !errors.Is(err, ErrFileTooLarge) {
		t.Errorf("no probe, big: err = %v, want ErrFileTooLarge", err)
	}
}

func TestBufferedFetchBoundaries(t *testing.T) {
	data := bytes.Repeat([]byte("abcd"), 1<<18)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		if r.URL.Path == "/short" {
			w.Header().Set("Content-Length", "20")
			_, _ = w.Write(data[:10])
			return
		}
		w.(http.Flusher).Flush() // Unknown length, no Content-Length to trust.
		_, _ = w.Write(data)
		if r.URL.Path == "/large" {
			_, _ = w.Write([]byte{1})
		}
	}))
	defer srv.Close()
	f := newLoopbackFetcher("")
	for _, ctx := range []context.Context{t.Context(), WithMediaProbe(t.Context())} {
		res, err := f.Fetch(ctx, srv.URL+"/exact")
		if err != nil || !bytes.Equal(res.Body, data) {
			t.Fatalf("exactly 1 MiB: body mismatch or error: %v", err)
		}
		for path, want := range map[string]error{"/large": ErrFileTooLarge, "/short": io.ErrUnexpectedEOF} {
			if res, err := f.Fetch(ctx, srv.URL+path); res != nil || !errors.Is(err, want) {
				t.Errorf("%s: got body=%t, err=%v, want no body and %v", path, res != nil, err, want)
			}
		}
	}
}

func TestOpenForwardsRangeAndHeaders(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(mp4Bytes))
	}))
	defer srv.Close()
	f := New(Config{Timeout: 2 * time.Second, MaxRedirects: 3, MaxFileSize: 1, AllowedPrivateCIDRs: []string{"127.0.0.1/32"}, CDNName: "proxy.test"})

	hdr := http.Header{}
	hdr.Set("Range", "bytes=10-19")
	hdr.Set("If-Range", `"x"`)
	hdr.Set("Cookie", "secret=1")
	hdr.Set("Authorization", "Bearer t")
	s, err := f.Open(context.Background(), srv.URL+"/a.mp4", hdr)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Body.Close()
	if got.Get("Range") != "bytes=10-19" || got.Get("If-Range") != `"x"` {
		t.Errorf("origin saw Range %q If-Range %q", got.Get("Range"), got.Get("If-Range"))
	}
	if got.Get("Cookie") != "" || got.Get("Authorization") != "" {
		t.Error("client credentials were forwarded to the origin")
	}
	if !strings.HasPrefix(got.Get("CDN-Loop"), "proxy.test") || !strings.HasPrefix(got.Get("User-Agent"), "nanasphere-mediaproxy/") {
		t.Errorf("CDN-Loop %q, User-Agent %q", got.Get("CDN-Loop"), got.Get("User-Agent"))
	}
	// If-Range "x" does not match (no ETag): the whole file, 200. MaxFileSize does not apply.
	if s.StatusCode != http.StatusOK || s.ContentLength != int64(len(mp4Bytes)) {
		t.Errorf("status %d length %d", s.StatusCode, s.ContentLength)
	}
}

// The SSRF guard covers Open: a loopback origin is refused unless allowed.
func TestOpenSSRF(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	f := New(Config{Timeout: 2 * time.Second, MaxRedirects: 3})
	if _, err := f.Open(context.Background(), srv.URL, http.Header{}); err == nil || !strings.Contains(err.Error(), "ssrf") {
		t.Errorf("err = %v, want an ssrf error", err)
	}
}

// FETCH_TIMEOUT bounds the wait for headers and each read, not the whole body.
func TestOpenTimeouts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/no-headers":
			time.Sleep(time.Second)
		case "/stall":
			w.Header().Set("Content-Type", "video/mp4")
			w.Write([]byte("abc")) //nolint:errcheck
			w.(http.Flusher).Flush()
			time.Sleep(time.Second)
		case "/steady":
			// 1.2s in total, but never 300ms without a byte.
			w.Header().Set("Content-Type", "video/mp4")
			for i := 0; i < 12; i++ {
				w.Write([]byte("x")) //nolint:errcheck
				w.(http.Flusher).Flush()
				time.Sleep(100 * time.Millisecond)
			}
		}
	}))
	defer srv.Close()
	f := New(Config{Timeout: 300 * time.Millisecond, MaxRedirects: 3, AllowedPrivateCIDRs: []string{"127.0.0.1/32"}})

	if _, err := f.Open(context.Background(), srv.URL+"/no-headers", http.Header{}); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("no headers: err = %v, want a timeout", err)
	}

	s, err := f.Open(context.Background(), srv.URL+"/stall", http.Header{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(s.Body)
	s.Body.Close()
	var te interface{ Timeout() bool }
	if !errors.As(err, &te) || !te.Timeout() {
		t.Errorf("stalled body: err = %v, want a timeout", err)
	}

	s, err = f.Open(context.Background(), srv.URL+"/steady", http.Header{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(s.Body)
	s.Body.Close()
	if err != nil || len(b) != 12 {
		t.Errorf("steady body: %d bytes, err %v", len(b), err)
	}
}
