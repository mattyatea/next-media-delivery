package handler

// Tests for redirects that point back at our own proxies (fork addition): the
// instance's avatar route answers with a redirect to the shared proxy, which
// the handler must unwrap instead of returning 403.

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"testing"

	"github.com/highemerly/media-delivery/internal/blacklist"
	"github.com/highemerly/media-delivery/internal/cachekey"
	"github.com/highemerly/media-delivery/internal/fetcher"
)

// redirectFetcher answers the first request with ProxyRedirectError and the
// inner URL with an image. Once redirect is exhausted it stops redirecting
// (0 = always redirect).
type redirectFetcher struct {
	from     string // exact URL that redirects
	to       string
	flags    url.Values
	redirect int
	seen     []string
}

func (f *redirectFetcher) Fetch(_ context.Context, rawURL string) (*fetcher.Result, error) {
	f.seen = append(f.seen, rawURL)
	if rawURL == f.from && (f.redirect == 0 || len(f.seen) <= f.redirect) {
		return nil, &fetcher.ProxyRedirectError{URL: f.to, Flags: f.flags}
	}
	body := []byte("\x89PNG\r\n\x1a\nfake")
	return &fetcher.Result{
		Body:        io.NopCloser(bytes.NewReader(body)),
		ContentType: "image/png",
		Size:        int64(len(body)),
		StatusCode:  http.StatusOK,
	}, nil
}

func TestUnwrapRedirectToOwnProxy(t *testing.T) {
	const (
		avatarRoute = "https://tenant.example/avatar/@user@remote.example"
		orig        = "https://media.remote.example/io/a.png"
	)
	f := &redirectFetcher{
		from:  avatarRoute,
		to:    orig,
		flags: url.Values{"url": {orig}, "avatar": {"1"}},
	}
	fh := newForkHandler(t, f, "")
	conv := &recordingConverter{}
	fh.h.deps.Converter = conv

	rec := fh.get(avatarRoute, "avatar=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (Nmd-Cache %q), want 200", rec.Code, rec.Header().Get("Nmd-Cache"))
	}
	if len(f.seen) != 2 || f.seen[0] != avatarRoute || f.seen[1] != orig {
		t.Errorf("fetched %q, want [%q %q]", f.seen, avatarRoute, orig)
	}
	// The redirect's avatar=1 is applied even though the cache key of the
	// first URL would have been the raw variant.
	if len(conv.got) != 1 || conv.got[0].Variant.String() != "avatar" {
		t.Errorf("conversion = %+v, want avatar", conv.got)
	}
	// The result shares its cache entry with a direct request for the image.
	want := cachekey.Compute(orig, "avatar", "webp")
	if ck := rec.Header().Get("Nmd-Cache-Key"); len(ck) < 64 || ck[:64] != want {
		t.Errorf("Nmd-Cache-Key = %q, want key %s", ck, want)
	}
}

// A chain that only redirects back to the proxy must stop instead of looping.
func TestUnwrapRedirectLoop(t *testing.T) {
	const u = "https://tenant.example/avatar/@loop@remote.example"
	f := &redirectFetcher{from: u, to: u, flags: url.Values{"url": {u}}}
	fh := newForkHandler(t, f, "")
	fh.h.deps.Cfg.Security.UnwrapMaxDepth = 2

	rec := fh.get(u, "avatar=1")
	if rec.Code != http.StatusForbidden || rec.Header().Get("Nmd-Cache") != "L1=DENY/BAD_REQ" {
		t.Errorf("status = %d, Nmd-Cache = %q, want 403 L1=DENY/BAD_REQ", rec.Code, rec.Header().Get("Nmd-Cache"))
	}
	// The original fetch plus the two allowed unwraps.
	if len(f.seen) != 3 {
		t.Errorf("fetched %d times, want 3", len(f.seen))
	}
}

// The inner URL of an unwrapped redirect is a normal origin: the blacklist
// check applies to it, not only to the URL that redirected.
func TestUnwrapRedirectInnerURLIsChecked(t *testing.T) {
	const (
		from = "https://tenant.example/avatar/@user@remote.example"
		to   = "https://internal.example/latest/meta-data"
	)
	f := &redirectFetcher{from: from, to: to, flags: url.Values{"url": {to}, "avatar": {"1"}}}
	fh := newForkHandler(t, f, "")
	fh.h.deps.Blacklist = blacklist.New([]string{"internal.example"}, nil, "")

	rec := fh.get(from, "avatar=1")
	if rec.Code != http.StatusForbidden || rec.Header().Get("Nmd-Cache") != "L1=DENY/BAD_DOMAIN" {
		t.Errorf("status = %d, Nmd-Cache = %q, want 403 L1=DENY/BAD_DOMAIN", rec.Code, rec.Header().Get("Nmd-Cache"))
	}
	if len(f.seen) != 1 || f.seen[0] != from {
		t.Errorf("fetched %q, want only the original URL", f.seen)
	}
}
