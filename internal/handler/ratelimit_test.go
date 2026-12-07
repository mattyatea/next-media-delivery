package handler

// Tests for the fork's 429 handling (internal/ratelimit) and the shortened
// Cache-Control of fallback images and open-circuit responses.

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/highemerly/media-delivery/internal/cache/l1"
	"github.com/highemerly/media-delivery/internal/cache/l2"
	"github.com/highemerly/media-delivery/internal/cachekey"
	"github.com/highemerly/media-delivery/internal/config"
	"github.com/highemerly/media-delivery/internal/fallback"
	"github.com/highemerly/media-delivery/internal/fetcher"
	"github.com/highemerly/media-delivery/internal/ratelimit"
	"github.com/highemerly/media-delivery/internal/store"
)

// statusFetcher answers every fetch with a fixed status (and Retry-After).
type statusFetcher struct {
	mu        sync.Mutex
	calls     int
	status    int
	ra        time.Duration
	hasRA     bool
	finalHost string
	err       error
}

func (f *statusFetcher) Fetch(_ context.Context, rawURL string) (*fetcher.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	host := f.finalHost
	if host == "" {
		u, _ := url.Parse(rawURL)
		host = u.Hostname()
	}
	return &fetcher.Result{StatusCode: f.status, RetryAfter: f.ra, HasRetryAfter: f.hasRA, FinalHost: host}, nil
}

func (f *statusFetcher) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type forkHandler struct {
	h       *ProxyHandler
	neg     *store.MemoryNegativeCache
	circuit *store.MemoryCircuitBreaker
	cache   *l1.Cache
}

func newForkHandler(t *testing.T, f fetcher.Fetcher, hosts string) forkHandler {
	t.Helper()
	cfg := &config.Config{}
	cfg.Server.RequestTimeout = 10 * time.Second
	cfg.Cache.ControlSuccess = "max-age=31536000, immutable"
	cfg.Cache.Control4XX = "max-age=300"
	cfg.Cache.Control5XX = "max-age=120, must-revalidate"
	cfg.Cache.ControlFailover = "max-age=600"
	cfg.Cache.AsyncWriteTimeout = 5 * time.Second
	cfg.Security.NegativeCache.TTL40X = 24 * time.Hour
	cfg.Security.NegativeCache.TTL5XX = 5 * time.Minute
	cfg.RateLimit.Default = 2 * time.Minute
	rules, err := ratelimit.ParseRules(hosts)
	if err != nil {
		t.Fatal(err)
	}
	cfg.RateLimit.Rules = rules

	neg := store.NewMemoryNegativeCache()
	circuit := store.NewMemoryCircuitBreaker(1, 90*time.Second)
	cache := l1.New(t.TempDir())
	wg := &sync.WaitGroup{}
	// Runs before TempDir's cleanup (LIFO): wait for async L1 writes.
	t.Cleanup(wg.Wait)
	h := NewProxyHandler(Deps{
		L1:          cache,
		L2:          l2.NewNoopStore(),
		Tracker:     store.NewMemoryTracker(),
		NegCache:    neg,
		Circuit:     circuit,
		Fetcher:     f,
		Fallback:    fallback.New("", "", "", ""),
		Backoff:     ratelimit.NewHostBackoff(),
		WG:          wg,
		Cfg:         cfg,
		ShutdownCtx: context.Background(),
	})
	return forkHandler{h: h, neg: neg, circuit: circuit, cache: cache}
}

func (fh forkHandler) get(origin string, flags ...string) *httptest.ResponseRecorder {
	target := "/proxy/image.webp?url=" + url.QueryEscape(origin)
	for _, f := range flags {
		target += "&" + f
	}
	rec := httptest.NewRecorder()
	fh.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

func maxAgeOf(t *testing.T, cc string) int {
	t.Helper()
	const p = "max-age="
	if len(cc) <= len(p) || cc[:len(p)] != p {
		t.Fatalf("Cache-Control = %q, want max-age=N", cc)
	}
	n, err := strconv.Atoi(cc[len(p):])
	if err != nil {
		t.Fatalf("Cache-Control = %q: %v", cc, err)
	}
	return n
}

func TestRateLimitedOriginUsesHostRule(t *testing.T) {
	f := &statusFetcher{status: http.StatusTooManyRequests}
	fh := newForkHandler(t, f, "misskey.io=60s")
	origin := "https://misskey.io/files/a.png"

	rec := fh.get(origin, "avatar=1")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "max-age=60" {
		t.Errorf("Cache-Control = %q, want max-age=60", cc)
	}
	if ra := rec.Header().Get("Retry-After"); ra != "60" {
		t.Errorf("Retry-After = %q, want 60", ra)
	}

	// The negative cache keeps it for the same 60s, not NEGATIVE_CACHE_TTL_40X.
	key := cachekey.Compute(origin, "avatar", "webp")
	e, hit, _ := fh.neg.Get(context.Background(), key)
	if !hit || e.Status != http.StatusTooManyRequests {
		t.Fatalf("negative cache entry = %+v, hit=%v", e, hit)
	}
	if left := time.Until(e.ExpireAt); left > 60*time.Second || left < 55*time.Second {
		t.Errorf("negative cache TTL left = %s, want about 60s", left)
	}

	// A second request is answered from the negative cache with the time left.
	rec = fh.get(origin, "avatar=1")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Nmd-Cache") != "L1=HIT/NEGATIVE4XX" {
		t.Fatalf("2nd: status = %d, Nmd-Cache = %q", rec.Code, rec.Header().Get("Nmd-Cache"))
	}
	if n := maxAgeOf(t, rec.Header().Get("Cache-Control")); n < 1 || n > 60 {
		t.Errorf("2nd: max-age = %d, want 1..60", n)
	}
	if f.callCount() != 1 {
		t.Errorf("origin fetched %d times, want 1", f.callCount())
	}

	// A 429 never opens the circuit (threshold is 1 here).
	if snap, _ := fh.circuit.Snapshot(context.Background()); len(snap) != 0 {
		t.Errorf("circuit breaker recorded a 429: %+v", snap)
	}
}

func TestRateLimitedOriginDefaultAndRetryAfter(t *testing.T) {
	tests := []struct {
		name      string
		host      string
		finalHost string
		ra        time.Duration
		hasRA     bool
		want      int
	}{
		{"default without a rule", "other.example", "", 0, false, 120},
		{"shorter Retry-After honoured", "misskey.io", "", 15 * time.Second, true, 15},
		{"longer Retry-After capped by the rule", "misskey.io", "", time.Hour, true, 60},
		{"longer Retry-After capped by the default", "other.example", "", time.Hour, true, 120},
		{"rule of the host that answered after a redirect", "misskey.io", "media.misskeyusercontent.com", 0, false, 30},
		{"requested host's rule when the final host has none", "misskey.io", "cdn.other.example", 0, false, 60},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &statusFetcher{status: http.StatusTooManyRequests, ra: tt.ra, hasRA: tt.hasRA, finalHost: tt.finalHost}
			fh := newForkHandler(t, f, "misskey.io=60s,misskeyusercontent.com=30s")
			rec := fh.get("https://" + tt.host + "/a.png")
			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("status = %d, want 429", rec.Code)
			}
			if got := maxAgeOf(t, rec.Header().Get("Cache-Control")); got != tt.want {
				t.Errorf("max-age = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestRateLimitedOriginFallback(t *testing.T) {
	f := &statusFetcher{status: http.StatusTooManyRequests}
	fh := newForkHandler(t, f, "misskey.io=60s")
	origin := "https://misskey.io/emoji/a.png"

	rec := fh.get(origin, "emoji=1", "fallback=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (fallback)", rec.Code)
	}
	if nc := rec.Header().Get("Nmd-Cache"); nc != "L1=MISS, ORI=ERR, L1=FALLBACK" {
		t.Errorf("Nmd-Cache = %q", nc)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "max-age=60" {
		t.Errorf("fallback Cache-Control = %q, want max-age=60", cc)
	}
	if rec.Header().Get("Retry-After") != "" {
		t.Error("a 200 fallback must not carry Retry-After")
	}

	rec = fh.get(origin, "emoji=1", "fallback=1")
	if rec.Code != http.StatusOK || rec.Header().Get("Nmd-Cache") != "L1=HIT/NEGATIVE4XX, L1=FALLBACK" {
		t.Fatalf("2nd: status = %d, Nmd-Cache = %q", rec.Code, rec.Header().Get("Nmd-Cache"))
	}
	if n := maxAgeOf(t, rec.Header().Get("Cache-Control")); n < 1 || n > 60 {
		t.Errorf("2nd: fallback max-age = %d, want 1..60", n)
	}
}

// Other errors keep their configured lifetimes; the fallback image follows
// the kind of error instead of always using CACHE_CONTROL_FAILOVER.
func TestFallbackCacheControlByError(t *testing.T) {
	tests := []struct {
		name   string
		status int
		err    error
		want   string
	}{
		{"404", http.StatusNotFound, nil, "max-age=600"},
		{"410", http.StatusGone, nil, "max-age=600"},
		{"503", http.StatusServiceUnavailable, nil, "max-age=120, must-revalidate"},
		{"network error", 0, context.DeadlineExceeded, "max-age=120, must-revalidate"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fh := newForkHandler(t, &statusFetcher{status: tt.status, err: tt.err}, "")
			rec := fh.get("https://example.net/a.png", "avatar=1", "fallback=1")
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if cc := rec.Header().Get("Cache-Control"); cc != tt.want {
				t.Errorf("Cache-Control = %q, want %q", cc, tt.want)
			}
		})
	}

	// Without fallback a 404 is unchanged from upstream.
	fh := newForkHandler(t, &statusFetcher{status: http.StatusNotFound}, "")
	rec := fh.get("https://example.net/b.png")
	if rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != "max-age=300" || rec.Header().Get("Retry-After") != "" {
		t.Errorf("404: status = %d, Cache-Control = %q, Retry-After = %q", rec.Code, rec.Header().Get("Cache-Control"), rec.Header().Get("Retry-After"))
	}
}

// An open circuit answers with max-age equal to the time it stays open
// (upstream: a fixed max-age=1800), and serves the fallback image when asked.
func TestOpenCircuitMaxAge(t *testing.T) {
	f := &statusFetcher{status: http.StatusBadGateway}
	fh := newForkHandler(t, f, "")
	// Threshold 1: the first 5xx opens the circuit for 90s.
	fh.get("https://down.example/a.png")

	rec := fh.get("https://down.example/b.png")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Nmd-Cache") != "L1=DENY/WAIT" {
		t.Fatalf("status = %d, Nmd-Cache = %q", rec.Code, rec.Header().Get("Nmd-Cache"))
	}
	if n := maxAgeOf(t, rec.Header().Get("Cache-Control")); n < 85 || n > 90 {
		t.Errorf("max-age = %d, want about 90", n)
	}
	if ra, _ := strconv.Atoi(rec.Header().Get("Retry-After")); ra < 85 || ra > 90 {
		t.Errorf("Retry-After = %q, want about 90", rec.Header().Get("Retry-After"))
	}

	rec = fh.get("https://down.example/c.png", "avatar=1", "fallback=1")
	if rec.Code != http.StatusOK || rec.Header().Get("Nmd-Cache") != "L1=DENY/WAIT, L1=FALLBACK" {
		t.Fatalf("fallback: status = %d, Nmd-Cache = %q", rec.Code, rec.Header().Get("Nmd-Cache"))
	}
	if n := maxAgeOf(t, rec.Header().Get("Cache-Control")); n < 85 || n > 90 {
		t.Errorf("fallback max-age = %d, want about 90", n)
	}
}

// pathFetcher answers by URL path: "/429" → 429, anything else → a PNG.
type pathFetcher struct {
	mu    sync.Mutex
	calls map[string]int
}

func (f *pathFetcher) Fetch(_ context.Context, rawURL string) (*fetcher.Result, error) {
	u, _ := url.Parse(rawURL)
	f.mu.Lock()
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[u.Host+u.Path]++
	f.mu.Unlock()
	if u.Path == "/429" {
		return &fetcher.Result{StatusCode: http.StatusTooManyRequests, FinalHost: u.Hostname()}, nil
	}
	body := []byte("\x89PNG\r\n\x1a\nfake")
	return &fetcher.Result{
		Body:        io.NopCloser(bytes.NewReader(body)),
		ContentType: "image/png",
		Size:        int64(len(body)),
		StatusCode:  http.StatusOK,
		FinalHost:   u.Hostname(),
	}, nil
}

func (f *pathFetcher) count(hostPath string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[hostPath]
}

// After the first 429 of a host, no request is sent to that host until the
// window ends: other URLs of the host get 429 (or the fallback image) at once,
// with max-age = time left. Cached URLs and other hosts are not affected.
func TestHostBackoffWindow(t *testing.T) {
	f := &pathFetcher{}
	fh := newForkHandler(t, f, "misskey.io=60s")

	// Cache one URL of the host before it starts answering 429 (raw: stored as-is).
	if rec := fh.get("https://misskey.io/cached.png"); rec.Code != http.StatusOK {
		t.Fatalf("warm-up: status = %d", rec.Code)
	}
	fh.h.deps.WG.Wait()

	if rec := fh.get("https://misskey.io/429"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("first 429: status = %d", rec.Code)
	}

	// Another URL of the same host: not sent.
	rec := fh.get("https://misskey.io/other.png", "avatar=1")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("other URL: status = %d, want 429", rec.Code)
	}
	if nc := rec.Header().Get("Nmd-Cache"); nc != "L1=MISS, L1=DENY/RATELIMIT" {
		t.Errorf("other URL: Nmd-Cache = %q", nc)
	}
	if n := maxAgeOf(t, rec.Header().Get("Cache-Control")); n < 55 || n > 60 {
		t.Errorf("other URL: max-age = %d, want about 60", n)
	}
	if ra, _ := strconv.Atoi(rec.Header().Get("Retry-After")); ra < 55 || ra > 60 {
		t.Errorf("other URL: Retry-After = %q", rec.Header().Get("Retry-After"))
	}
	if c := f.count("misskey.io/other.png"); c != 0 {
		t.Errorf("other URL was fetched %d times during the window", c)
	}

	// With ?fallback: the dummy image for the same time.
	rec = fh.get("https://misskey.io/other2.png", "emoji=1", "fallback=1")
	if rec.Code != http.StatusOK || rec.Header().Get("Nmd-Cache") != "L1=MISS, L1=DENY/RATELIMIT, L1=FALLBACK" {
		t.Fatalf("fallback: status = %d, Nmd-Cache = %q", rec.Code, rec.Header().Get("Nmd-Cache"))
	}
	if n := maxAgeOf(t, rec.Header().Get("Cache-Control")); n < 55 || n > 60 {
		t.Errorf("fallback: max-age = %d, want about 60", n)
	}

	// The cached URL is still served from L1.
	rec = fh.get("https://misskey.io/cached.png")
	if rec.Code != http.StatusOK || rec.Header().Get("Nmd-Cache") != "L1=HIT" {
		t.Errorf("cached URL: status = %d, Nmd-Cache = %q, want 200 L1=HIT", rec.Code, rec.Header().Get("Nmd-Cache"))
	}

	// Another host is not affected.
	if rec := fh.get("https://other.example/a.png"); rec.Code != http.StatusOK {
		t.Errorf("other host: status = %d, want 200", rec.Code)
	}

	// When the window ends, requests go out again.
	fh.h.deps.Backoff = ratelimit.NewHostBackoff()
	if rec := fh.get("https://misskey.io/other.png"); rec.Code != http.StatusOK {
		t.Errorf("after the window: status = %d, want 200", rec.Code)
	}
	if c := f.count("misskey.io/other.png"); c != 1 {
		t.Errorf("after the window: fetched %d times, want 1", c)
	}
}
