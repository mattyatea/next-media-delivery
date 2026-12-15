package handler

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/highemerly/media-delivery/internal/fetcher"
)

func TestCachedDNSFailure(t *testing.T) {
	fh := newForkHandler(t, &pathFetcher{calls: make(map[string]int)}, "")
	const cached = "https://origin.example/cached.png"
	if rec := fh.get(cached); rec.Code != http.StatusOK {
		t.Fatalf("warm-up: %d", rec.Code)
	}
	fh.h.deps.WG.Wait()
	f := &statusFetcher{err: fmt.Errorf("fetch: %w", fetcher.ErrCachedDNSNotFound)}
	fh.h.deps.Fetcher = f
	if rec := fh.get("https://origin.example/a.png"); rec.Code != http.StatusBadGateway {
		t.Fatalf("miss: %d", rec.Code)
	}
	// A single counted failure would open the circuit and skip this fetch.
	rec := fh.get("https://origin.example/b.png", "fallback=1")
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "max-age=120, must-revalidate" || f.callCount() != 2 {
		t.Fatalf("fallback: %d %v, fetches = %d", rec.Code, rec.Header(), f.callCount())
	}
	if rec := fh.get(cached); rec.Code != http.StatusOK || rec.Header().Get("Nmd-Cache") != "L1=HIT" {
		t.Fatalf("cached: %d %v", rec.Code, rec.Header())
	}
}
