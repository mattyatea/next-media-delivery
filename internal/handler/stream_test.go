package handler

// Tests for streaming video / audio served without a variant (fork addition):
// a real fetcher against an httptest origin, behind the real middleware chain
// and a real http.Server with short timeouts.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/highemerly/media-delivery/internal/cache/l1"
	"github.com/highemerly/media-delivery/internal/cache/l2"
	"github.com/highemerly/media-delivery/internal/cachekey"
	"github.com/highemerly/media-delivery/internal/config"
	"github.com/highemerly/media-delivery/internal/converter"
	"github.com/highemerly/media-delivery/internal/fetcher"
	"github.com/highemerly/media-delivery/internal/middleware"
	"github.com/highemerly/media-delivery/internal/store"
)

// mp4Head is an ftyp box that net/http sniffs as video/mp4.
var mp4Head = []byte{
	0, 0, 0, 24, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 2, 0,
	'i', 's', 'o', '2', 'm', 'p', '4', '1',
}

func videoByte(i int64) byte {
	if i < int64(len(mp4Head)) {
		return mp4Head[i]
	}
	return byte(i*31 ^ i>>9 ^ i>>17)
}

// synthVideo is a ReadSeeker over a generated "video" of size bytes, so the
// origin serves hundreds of MiB without holding them.
type synthVideo struct{ size, pos int64 }

func (v *synthVideo) Read(p []byte) (int, error) {
	if v.pos >= v.size {
		return 0, io.EOF
	}
	n := int64(len(p))
	if rem := v.size - v.pos; n > rem {
		n = rem
	}
	for k := int64(0); k < n; k++ {
		p[k] = videoByte(v.pos + k)
	}
	v.pos += n
	return int(n), nil
}

func (v *synthVideo) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		v.pos = off
	case io.SeekCurrent:
		v.pos += off
	case io.SeekEnd:
		v.pos = v.size + off
	}
	return v.pos, nil
}

func videoSHA(from, to int64) [32]byte {
	h := sha256.New()
	io.Copy(h, io.NewSectionReader(&readerAtVideo{}, from, to-from)) //nolint:errcheck
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

type readerAtVideo struct{}

func (readerAtVideo) ReadAt(p []byte, off int64) (int, error) {
	for k := range p {
		p[k] = videoByte(off + int64(k))
	}
	return len(p), nil
}

func testPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for i := range img.Pix {
		img.Pix[i] = 0x80
	}
	img.Set(1, 1, color.RGBA{255, 0, 0, 255})
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

const videoSize = 64 << 20 // 64 MiB, far above the test MAX_FILE_SIZE

type streamEnv struct {
	t       *testing.T
	origin  *httptest.Server
	proxy   *httptest.Server
	cache   *l1.Cache
	neg     store.NegativeCache
	circuit *store.MemoryCircuitBreaker
	cfg     *config.Config
	// stopStreams cancels Deps.StreamCtx (the start of a shutdown).
	stopStreams context.CancelFunc

	mu        sync.Mutex
	ranges    map[string][]string // path -> Range headers seen
	slowDone  chan struct{}       // closed when the /slow request context ends
	pngBytes  []byte
	originHit atomic.Int64
}

func newStreamEnv(t *testing.T, streamMax int64) *streamEnv {
	t.Helper()
	e := &streamEnv{t: t, ranges: map[string][]string{}, slowDone: make(chan struct{}), pngBytes: testPNG(t)}
	var slowOnce sync.Once

	e.origin = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.originHit.Add(1)
		e.mu.Lock()
		e.ranges[r.URL.Path] = append(e.ranges[r.URL.Path], r.Header.Get("Range"))
		e.mu.Unlock()
		switch r.URL.Path {
		case "/video.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("ETag", `"v1"`)
			http.ServeContent(w, r, "", time.Unix(1700000000, 0), &synthVideo{size: videoSize})
		case "/octet.bin":
			w.Header().Set("Content-Type", "application/octet-stream")
			http.ServeContent(w, r, "", time.Time{}, &synthVideo{size: videoSize})
		case "/norange.mp4":
			// Ignores Range: always the whole file.
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Length", strconv.Itoa(4<<20))
			io.Copy(w, &synthVideo{size: 4 << 20}) //nolint:errcheck
		case "/chunked.mp4":
			// No Content-Length (chunked), 8 MiB.
			w.Header().Set("Content-Type", "video/mp4")
			w.(http.Flusher).Flush()
			io.Copy(w, &synthVideo{size: 8 << 20}) //nolint:errcheck
		case "/audio.mp3":
			w.Header().Set("Content-Type", "audio/mpeg")
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader([]byte("ID3\x03\x00\x00\x00\x00\x00\x00rest")))
		case "/slow.mp4":
			// 8 KiB every 10ms until the client goes away.
			defer slowOnce.Do(func() { close(e.slowDone) })
			w.Header().Set("Content-Type", "video/mp4")
			chunk := make([]byte, 8<<10)
			for {
				if _, err := w.Write(chunk); err != nil {
					return
				}
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-time.After(10 * time.Millisecond):
				}
			}
		case "/paced.mp4":
			// 2 MiB over ~3s, longer than every server / request timeout.
			const total = 2 << 20
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Length", strconv.Itoa(total))
			v := &synthVideo{size: total}
			buf := make([]byte, total/30)
			for {
				n, err := v.Read(buf)
				if n > 0 {
					w.Write(buf[:n]) //nolint:errcheck
					w.(http.Flusher).Flush()
					time.Sleep(100 * time.Millisecond)
				}
				if err != nil {
					return
				}
			}
		case "/stall.mp4":
			// Headers and a little body, then nothing for longer than FETCH_TIMEOUT.
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Length", strconv.Itoa(1<<20))
			w.Write(make([]byte, 64<<10)) //nolint:errcheck
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		case "/image.png":
			w.Header().Set("Content-Type", "image/png")
			w.Write(e.pngBytes) //nolint:errcheck
		case "/page.html":
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte("<html>not media</html>")) //nolint:errcheck
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(e.origin.Close)

	cfg := &config.Config{}
	cfg.Server.RequestTimeout = 1 * time.Second
	cfg.Server.WriteTimeout = 1500 * time.Millisecond
	cfg.Cache.ControlSuccess = "max-age=31536000, immutable"
	cfg.Cache.Control4XX = "max-age=300"
	cfg.Cache.Control5XX = "max-age=120, must-revalidate"
	cfg.Cache.ControlDeny = "max-age=300"
	cfg.Cache.AsyncWriteTimeout = 5 * time.Second
	cfg.Security.NegativeCache.TTL40X = time.Hour
	cfg.Security.NegativeCache.TTL5XX = time.Minute
	cfg.RateLimit.Default = time.Minute
	cfg.Fetch.MaxFileSize = 1 << 20
	cfg.Fetch.Timeout = 2 * time.Second
	cfg.Fetch.StreamMaxFileSize = streamMax
	e.cfg = cfg

	f := fetcher.New(fetcher.Config{
		Timeout:             cfg.Fetch.Timeout,
		MaxRedirects:        3,
		MaxFileSize:         cfg.Fetch.MaxFileSize,
		AllowedPrivateCIDRs: []string{"127.0.0.1/32"},
		CDNName:             "proxy.test",
	})
	e.cache = l1.New(t.TempDir())
	e.neg = store.NewMemoryNegativeCache()
	// Threshold 1: a single counted failure opens the circuit.
	e.circuit = store.NewMemoryCircuitBreaker(1, time.Minute)
	wg := &sync.WaitGroup{}
	t.Cleanup(wg.Wait)
	streamCtx, stopStreams := context.WithCancel(context.Background())
	t.Cleanup(stopStreams)
	e.stopStreams = stopStreams
	h := NewProxyHandler(Deps{
		L1:          e.cache,
		L2:          l2.NewNoopStore(),
		Tracker:     store.NewMemoryTracker(),
		NegCache:    e.neg,
		Circuit:     e.circuit,
		Fetcher:     f,
		Converter:   converter.New(converter.Config{Concurrency: 1, WebPQuality: 80, MaxPixels: 1 << 24}),
		WG:          wg,
		Cfg:         cfg,
		StreamCtx:   streamCtx,
		ShutdownCtx: context.Background(),
	})
	var chain http.Handler = h
	chain = middleware.CDNLoop("proxy.test")(chain)
	chain = middleware.Timeout(cfg.Server.RequestTimeout)(chain)
	chain = middleware.Recovery(chain)
	e.proxy = httptest.NewUnstartedServer(chain)
	e.proxy.Config.ReadHeaderTimeout = time.Second
	e.proxy.Config.ReadTimeout = time.Second
	e.proxy.Config.WriteTimeout = cfg.Server.WriteTimeout
	e.proxy.Start()
	t.Cleanup(e.proxy.Close)
	return e
}

func (e *streamEnv) url(path string, flags ...string) string {
	u := e.proxy.URL + "/proxy/image.webp?url=" + url.QueryEscape(e.origin.URL+path)
	for _, f := range flags {
		u += "&" + f
	}
	return u
}

func (e *streamEnv) do(method, u string, hdr ...string) *http.Response {
	e.t.Helper()
	req, err := http.NewRequest(method, u, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func (e *streamEnv) rangesSeen(path string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.ranges[path]...)
}

func wantHeader(t *testing.T, resp *http.Response, name, want string) {
	t.Helper()
	if got := resp.Header.Get(name); got != want {
		t.Errorf("%s = %q, want %q", name, got, want)
	}
}

// A video far larger than MAX_FILE_SIZE streams in full, with the bytes
// intact, without being cached and without allocating anything near its size.
func TestStreamLargeVideo(t *testing.T) {
	e := newStreamEnv(t, 4<<30)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	resp := e.do(http.MethodGet, e.url("/video.mp4"))
	h := sha256.New()
	n, err := io.Copy(h, resp.Body)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d (Nmd-Cache %q)", resp.StatusCode, resp.Header.Get("Nmd-Cache"))
	}
	if n != videoSize {
		t.Fatalf("body = %d bytes, want %d", n, videoSize)
	}
	want := videoSHA(0, videoSize)
	if !bytes.Equal(h.Sum(nil), want[:]) {
		t.Error("body differs from the origin")
	}
	wantHeader(t, resp, "Content-Type", "video/mp4")
	wantHeader(t, resp, "Content-Length", strconv.Itoa(videoSize))
	wantHeader(t, resp, "Accept-Ranges", "bytes")
	wantHeader(t, resp, "ETag", `"v1"`)
	wantHeader(t, resp, "Last-Modified", time.Unix(1700000000, 0).UTC().Format(http.TimeFormat))
	wantHeader(t, resp, "Cache-Control", "max-age=31536000, immutable")
	wantHeader(t, resp, "Nmd-Cache", "L1=MISS, ORI=200, STREAM")
	wantHeader(t, resp, "Access-Control-Allow-Origin", "*")
	if ck := resp.Header.Get("Nmd-Cache-Key"); !strings.HasSuffix(ck, "v=raw, c=n") {
		t.Errorf("Nmd-Cache-Key = %q, want v=raw, c=n", ck)
	}
	// The test process (origin, proxy and client together) allocates a small
	// fraction of the 64 MiB that went through it.
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 24<<20 {
		t.Errorf("allocated %d MiB while streaming %d MiB", alloc>>20, videoSize>>20)
	}

	// Not cached: L1 has nothing, and the next request goes to the origin.
	key := cachekey.Compute(e.origin.URL+"/video.mp4", "raw", "webp")
	if entry, _ := e.cache.Get(key); entry != nil {
		t.Error("streamed video was written to L1")
	}
	hits := e.originHit.Load()
	resp2 := e.do(http.MethodHead, e.url("/video.mp4"))
	if resp2.StatusCode != http.StatusOK || e.originHit.Load() == hits {
		t.Errorf("second request: status %d, origin hits %d -> %d", resp2.StatusCode, hits, e.originHit.Load())
	}
}

// Range goes to the origin and its 206 comes back with the right bytes.
func TestStreamRange(t *testing.T) {
	e := newStreamEnv(t, 4<<30)
	resp := e.do(http.MethodGet, e.url("/video.mp4"), "Range", "bytes=10000000-10001000")
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("status = %d (Nmd-Cache %q)", resp.StatusCode, resp.Header.Get("Nmd-Cache"))
	}
	wantHeader(t, resp, "Content-Range", fmt.Sprintf("bytes 10000000-10001000/%d", videoSize))
	wantHeader(t, resp, "Content-Length", "1001")
	wantHeader(t, resp, "Content-Type", "video/mp4")
	wantHeader(t, resp, "Nmd-Cache", "L1=MISS, ORI=206, STREAM")
	want := make([]byte, 1001)
	readerAtVideo{}.ReadAt(want, 10000000) //nolint:errcheck
	if !bytes.Equal(body, want) {
		t.Error("range body differs from the origin")
	}
	// A Range request opens the origin directly: one request, with the Range.
	if got := e.rangesSeen("/video.mp4"); len(got) != 1 || got[0] != "bytes=10000000-10001000" {
		t.Errorf("origin saw Range %q, want exactly [bytes=10000000-10001000]", got)
	}

	// If-Range with a stale validator: the origin answers 200 with everything.
	resp = e.do(http.MethodHead, e.url("/video.mp4"), "Range", "bytes=0-99", "If-Range", `"old"`)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("stale If-Range: status = %d, want 200", resp.StatusCode)
	}
	wantHeader(t, resp, "Content-Length", strconv.Itoa(videoSize))
}

func TestStreamHEAD(t *testing.T) {
	e := newStreamEnv(t, 4<<30)
	resp := e.do(http.MethodHead, e.url("/video.mp4"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	wantHeader(t, resp, "Content-Length", strconv.Itoa(videoSize))
	wantHeader(t, resp, "Content-Type", "video/mp4")
	if b, _ := io.ReadAll(resp.Body); len(b) != 0 {
		t.Errorf("HEAD body = %d bytes", len(b))
	}

	resp = e.do(http.MethodHead, e.url("/video.mp4"), "Range", "bytes=100-199")
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("HEAD with Range: status = %d", resp.StatusCode)
	}
	wantHeader(t, resp, "Content-Range", fmt.Sprintf("bytes 100-199/%d", videoSize))
	wantHeader(t, resp, "Content-Length", "100")
}

// An origin that ignores Range answers 200 with the whole file, and so do we.
func TestStreamOriginIgnoresRange(t *testing.T) {
	e := newStreamEnv(t, 4<<30)
	resp := e.do(http.MethodGet, e.url("/norange.mp4"), "Range", "bytes=1000-1999")
	n, err := io.Copy(io.Discard, resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || n != 4<<20 {
		t.Fatalf("status = %d, body = %d bytes; want 200 with %d", resp.StatusCode, n, 4<<20)
	}
	wantHeader(t, resp, "Content-Range", "")
	wantHeader(t, resp, "Nmd-Cache", "L1=MISS, ORI=200, STREAM")
}

// application/octet-stream whose bytes are an MP4 is streamed as video/mp4,
// also when the first request is a Range in the middle of the file (which
// cannot be sniffed: it goes through the probe instead).
func TestStreamSniffsOctetStream(t *testing.T) {
	e := newStreamEnv(t, 4<<30)
	resp := e.do(http.MethodGet, e.url("/octet.bin"))
	n, _ := io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK || n != videoSize {
		t.Fatalf("status = %d, body = %d bytes", resp.StatusCode, n)
	}
	wantHeader(t, resp, "Content-Type", "video/mp4")
	wantHeader(t, resp, "Nmd-Cache", "L1=MISS, ORI=200, STREAM")

	resp = e.do(http.MethodGet, e.url("/octet.bin"), "Range", "bytes=5000000-5000099")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusPartialContent || len(body) != 100 {
		t.Fatalf("mid-file Range: status = %d, body = %d bytes", resp.StatusCode, len(body))
	}
	wantHeader(t, resp, "Content-Type", "video/mp4")
	want := make([]byte, 100)
	readerAtVideo{}.ReadAt(want, 5000000) //nolint:errcheck
	if !bytes.Equal(body, want) {
		t.Error("range body differs")
	}

	// audio/* is streamed too.
	resp = e.do(http.MethodGet, e.url("/audio.mp3"))
	io.Copy(io.Discard, resp.Body) //nolint:errcheck
	wantHeader(t, resp, "Content-Type", "audio/mpeg")
	wantHeader(t, resp, "Nmd-Cache", "L1=MISS, ORI=200, STREAM")
}

// STREAM_MAX_FILE_SIZE: a known size above it is refused up front (also for
// a Range, by the complete length), an unknown one is cut at the limit.
func TestStreamCap(t *testing.T) {
	e := newStreamEnv(t, 4<<20)
	resp := e.do(http.MethodGet, e.url("/video.mp4"))
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", resp.StatusCode)
	}
	resp = e.do(http.MethodGet, e.url("/video.mp4"), "Range", "bytes=0-99")
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("Range: status = %d, want 413", resp.StatusCode)
	}

	resp = e.do(http.MethodGet, e.url("/chunked.mp4"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chunked: status = %d", resp.StatusCode)
	}
	n, err := io.Copy(io.Discard, resp.Body)
	if err == nil {
		t.Errorf("chunked over the limit: body ended cleanly after %d bytes, want an aborted connection", n)
	}
	if n > 4<<20 {
		t.Errorf("chunked: %d bytes passed the %d limit", n, 4<<20)
	}
}

// A client that goes away stops the origin transfer, and that is not an
// origin failure for the circuit breaker.
func TestStreamClientCancel(t *testing.T) {
	e := newStreamEnv(t, 4<<30)
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, e.url("/slow.mp4"), nil)
	// With a Range there is no probe request, so slowDone is the stream's own.
	req.Header.Set("Range", "bytes=0-")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(resp.Body, make([]byte, 64<<10)); err != nil {
		t.Fatal(err)
	}
	cancel()
	resp.Body.Close()
	select {
	case <-e.slowDone:
	case <-time.After(3 * time.Second):
		t.Fatal("origin request still running 3s after the client left")
	}
	if ok, _ := e.circuit.Allow(context.Background(), "127.0.0.1"); !ok {
		t.Error("client cancel opened the circuit")
	}
}

// A stream that takes longer than REQUEST_TIMEOUT, ReadTimeout and
// WriteTimeout (all 1–1.5s here) still completes.
func TestStreamOutlivesTimeouts(t *testing.T) {
	e := newStreamEnv(t, 4<<30)
	start := time.Now()
	resp := e.do(http.MethodGet, e.url("/paced.mp4"))
	n, err := io.Copy(io.Discard, resp.Body)
	if err != nil || n != 2<<20 {
		t.Fatalf("body = %d bytes, err %v, after %s", n, err, time.Since(start))
	}
	if d := time.Since(start); d < 2*time.Second {
		t.Errorf("finished in %s; the origin was meant to take ~3s", d)
	}
}

// Origin errors on the stream path behave like on the buffered path; a 416
// is passed through without being remembered.
func TestStreamOriginErrors(t *testing.T) {
	e := newStreamEnv(t, 4<<30)
	resp := e.do(http.MethodGet, e.url("/missing.mp4"), "Range", "bytes=0-")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("404: status = %d", resp.StatusCode)
	}
	resp = e.do(http.MethodGet, e.url("/missing.mp4"), "Range", "bytes=0-")
	wantHeader(t, resp, "Nmd-Cache", "L1=HIT/NEGATIVE4XX")

	resp = e.do(http.MethodGet, e.url("/video.mp4"), "Range", fmt.Sprintf("bytes=%d-", videoSize+10))
	if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("416: status = %d", resp.StatusCode)
	}
	wantHeader(t, resp, "Content-Range", fmt.Sprintf("bytes */%d", videoSize))
	wantHeader(t, resp, "Cache-Control", "no-store")
	if st := resp.Header.Get("Server-Timing"); strings.HasPrefix(st, "nmdFetch;dur=0,") {
		t.Errorf("416: Server-Timing = %q, want the fetch time", st)
	}
	resp = e.do(http.MethodHead, e.url("/video.mp4"))
	if resp.StatusCode != http.StatusOK {
		t.Errorf("after a 416 the file still plays: status = %d", resp.StatusCode)
	}
}

// Images, variants of a video and non-media keep the buffered path.
func TestStreamLeavesImagePathAlone(t *testing.T) {
	e := newStreamEnv(t, 4<<30)

	resp := e.do(http.MethodGet, e.url("/image.png"))
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, e.pngBytes) {
		t.Fatalf("raw image: status = %d, %d bytes", resp.StatusCode, len(body))
	}
	wantHeader(t, resp, "Nmd-Cache", "L1=MISS, ORI=200")
	if ck := resp.Header.Get("Nmd-Cache-Key"); !strings.HasSuffix(ck, "c=y") {
		t.Errorf("Nmd-Cache-Key = %q, want cacheable", ck)
	}
	time.Sleep(100 * time.Millisecond) // async L1 write
	resp = e.do(http.MethodGet, e.url("/image.png"), "Range", "bytes=0-9")
	if resp.StatusCode != http.StatusOK {
		t.Errorf("raw image with Range: status = %d, want 200 (from L1)", resp.StatusCode)
	}
	wantHeader(t, resp, "Nmd-Cache", "L1=HIT")

	// A Range for an image not in L1 falls back to the buffered path: the
	// whole image, cached.
	resp = e.do(http.MethodGet, e.url("/image.png?v=2"), "Range", "bytes=0-9")
	body, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, e.pngBytes) {
		t.Errorf("uncached image with Range: status = %d, %d bytes", resp.StatusCode, len(body))
	}

	resp = e.do(http.MethodGet, e.url("/image.png", "preview=1"))
	io.Copy(io.Discard, resp.Body) //nolint:errcheck
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/webp" {
		t.Errorf("preview: status = %d, Content-Type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	// static=1 of a huge video keeps the buffered path and MAX_FILE_SIZE.
	resp = e.do(http.MethodGet, e.url("/video.mp4", "static=1"))
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("static=1 of a video: status = %d, want 413", resp.StatusCode)
	}

	resp = e.do(http.MethodGet, e.url("/page.html"))
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("html: status = %d, want 422", resp.StatusCode)
	}
	resp = e.do(http.MethodGet, e.url("/page.html?v=2"), "Range", "bytes=0-")
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("html with Range: status = %d, want 422", resp.StatusCode)
	}
}

// A Range past the end of an image that is not cached yet gets the image
// (as before streaming), not the origin's 416.
func TestStreamUnsatisfiableRangeOnImage(t *testing.T) {
	e := newStreamEnv(t, 4<<30)
	resp := e.do(http.MethodGet, e.url("/image.png?416"), "Range", "bytes=999999-")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, e.pngBytes) {
		t.Errorf("status = %d, %d bytes; want 200 with the image", resp.StatusCode, len(body))
	}
}

// An origin that stalls in the middle of the body is an origin failure for
// the circuit breaker (threshold 1 here), as in the buffered path.
func TestStreamStallCountsAsFailure(t *testing.T) {
	e := newStreamEnv(t, 4<<30)
	resp := e.do(http.MethodGet, e.url("/stall.mp4"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err == nil {
		t.Error("stalled stream ended cleanly, want an aborted connection")
	}
	if ok, _ := e.circuit.Allow(context.Background(), "127.0.0.1"); ok {
		t.Error("a stalled origin body did not count toward the circuit breaker")
	}
}

// When shutdown starts (StreamCtx), running streams end at once and the
// origin transfer stops.
func TestStreamEndsOnShutdown(t *testing.T) {
	e := newStreamEnv(t, 4<<30)
	// With a Range there is no probe request, so slowDone is the stream's own.
	resp := e.do(http.MethodGet, e.url("/slow.mp4"), "Range", "bytes=0-")
	if _, err := io.ReadFull(resp.Body, make([]byte, 64<<10)); err != nil {
		t.Fatal(err)
	}
	e.stopStreams()
	done := make(chan error, 1)
	go func() { _, err := io.Copy(io.Discard, resp.Body); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("stream cut by shutdown ended cleanly, want an aborted connection")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stream still running 3s after shutdown started")
	}
	select {
	case <-e.slowDone:
	case <-time.After(3 * time.Second):
		t.Fatal("origin request still running after shutdown started")
	}
	if ok, _ := e.circuit.Allow(context.Background(), "127.0.0.1"); !ok {
		t.Error("shutdown counted as an origin failure")
	}
}

// Several ranges: the origin's multipart/byteranges (with its boundary) is
// passed through as it is.
func TestStreamMultipartRange(t *testing.T) {
	e := newStreamEnv(t, 4<<30)
	resp := e.do(http.MethodGet, e.url("/video.mp4"), "Range", "bytes=0-9,100-109")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	ct := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(ct, "multipart/byteranges; boundary=") {
		t.Fatalf("Content-Type = %q, want the origin's multipart/byteranges", ct)
	}
	if !bytes.Contains(body, []byte("Content-Range: bytes 100-109/")) {
		t.Error("multipart body lost its parts")
	}
}

// STREAM_MAX_FILE_SIZE=0 turns streaming off: a big video is 413 like before.
func TestStreamDisabled(t *testing.T) {
	e := newStreamEnv(t, 0)
	resp := e.do(http.MethodGet, e.url("/video.mp4"))
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", resp.StatusCode)
	}
	resp = e.do(http.MethodGet, e.url("/norange.mp4"), "Range", "bytes=0-9")
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("Range: status = %d, want 413 (4 MiB > MAX_FILE_SIZE)", resp.StatusCode)
	}
}
