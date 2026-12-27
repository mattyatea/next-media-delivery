package handler

// Tests for the fork's filesystem L2 (internal/cache/l2/fs.go) through the handler.

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/highemerly/media-delivery/internal/cache/l2"
)

func TestFSL2SharedBetweenPods(t *testing.T) {
	shared := t.TempDir()
	newPod := func(f *pathFetcher) forkHandler {
		fh := newForkHandler(t, f, "")
		fh.h.deps.L2 = l2.NewFSStore(l2.FSConfig{Dir: shared, MaxBytes: 1 << 30, ReadTimeout: time.Second, WriteTimeout: time.Second})
		return fh
	}

	// Pod A fetches from the origin and writes L2.
	fa := &pathFetcher{}
	a := newPod(fa)
	rec := a.get("https://img.remote.example/a.png")
	if rec.Code != http.StatusOK || rec.Header().Get("Nmd-Cache") != "L1=MISS, L2=MISS, ORI=200" {
		t.Fatalf("pod A: %d %q", rec.Code, rec.Header().Get("Nmd-Cache"))
	}
	a.h.deps.WG.Wait()

	// Pod B (empty L1) is served from L2 without asking the origin.
	fb := &pathFetcher{}
	b := newPod(fb)
	rec = b.get("https://img.remote.example/a.png")
	if rec.Code != http.StatusOK || rec.Header().Get("Nmd-Cache") != "L1=MISS, L2=HIT" {
		t.Fatalf("pod B: %d %q", rec.Code, rec.Header().Get("Nmd-Cache"))
	}
	if string(rec.Body.Bytes()) != "\x89PNG\r\n\x1a\nfake" || rec.Header().Get("Content-Type") != "image/png" {
		t.Errorf("pod B body/type: %q %q", rec.Body.Bytes(), rec.Header().Get("Content-Type"))
	}
	if c := fb.count("img.remote.example/a.png"); c != 0 {
		t.Errorf("pod B asked the origin %d times", c)
	}
	b.h.deps.WG.Wait()
	// ... and then from its own L1.
	if rec = b.get("https://img.remote.example/a.png"); rec.Header().Get("Nmd-Cache") != "L1=HIT" {
		t.Errorf("pod B 2nd: %q", rec.Header().Get("Nmd-Cache"))
	}
	assertCacheMetrics(t, a.h, "0", "0", "1", "0")
	assertCacheMetrics(t, b.h, "1", "1", "0", "0")
	assertStageCounts(t, a.h, map[string]int{"fetch": 1, "l2_read": 1})
	assertStageCounts(t, b.h, map[string]int{"fetch": 0, "l2_read": 1})
}

func assertCacheMetrics(t *testing.T, h *ProxyHandler, l1, l2, miss, negative string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.Metrics(rec, httptest.NewRequest("GET", "/metrics", nil))
	want := `# TYPE nmd_cache_lookups_total counter
nmd_cache_lookups_total{result="l1"} ` + l1 + `
nmd_cache_lookups_total{result="l2"} ` + l2 + `
nmd_cache_lookups_total{result="miss"} ` + miss + `
nmd_cache_lookups_total{result="negative"} ` + negative + `
# TYPE nmd_l2_fs_timeouts_total counter
nmd_l2_fs_timeouts_total 0`
	counters, _, ok := strings.Cut(rec.Body.String(), "# TYPE nmd_stage_duration_seconds histogram\n")
	if !ok || strings.TrimSpace(counters) != want {
		t.Errorf("metrics:\n%s\nwant:\n%s", rec.Body, want)
	}
}

func TestFSL2StoresOnlySuccess(t *testing.T) {
	dir := t.TempDir()
	fh := newForkHandler(t, &pathFetcher{}, "")
	fh.h.deps.L2 = l2.NewFSStore(l2.FSConfig{Dir: dir, MaxBytes: 1 << 30})

	fh.get("https://img.remote.example/429")               // 429
	fh.get("https://img.remote.example/429", "fallback=1") // dummy image
	fh.h.deps.WG.Wait()
	assertCacheMetrics(t, fh.h, "0", "0", "1", "1")
	assertStageCounts(t, fh.h, map[string]int{"fetch": 1, "l2_read": 1})
	n := 0
	filepath.Walk(dir, func(_ string, info os.FileInfo, err error) error { //nolint:errcheck
		if err == nil && !info.IsDir() {
			n++
		}
		return nil
	})
	if n != 0 {
		t.Errorf("%d files written to L2 for errors / fallback images", n)
	}
}
