package handler

// Tests for the fork's unwrapping of our own proxy URLs (internal/unwrap).

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/highemerly/media-delivery/internal/cachekey"
	"github.com/highemerly/media-delivery/internal/converter"
	"github.com/highemerly/media-delivery/internal/unwrap"
)

// recordingConverter records the variant it was asked for.
type recordingConverter struct {
	got []converter.Request
}

func (c *recordingConverter) Convert(_ context.Context, req converter.Request) (*converter.Result, error) {
	c.got = append(c.got, req)
	return &converter.Result{Data: []byte("RIFF....WEBPfake"), ContentType: "image/webp"}, nil
}

func TestUnwrapTenantProxyURL(t *testing.T) {
	f := &pathFetcher{}
	fh := newForkHandler(t, f, "")
	conv := &recordingConverter{}
	fh.h.deps.Converter = conv
	fh.h.deps.Unwrap = unwrap.New([]string{"proxy.example"}, []string{"fd-sns.com"}, 5)

	orig := "https://img.remote.example/avatar.jpg"
	tenantURL := "https://pokeski.fd-sns.com/proxy/avatar.webp?url=" + url.QueryEscape(orig) + "&avatar=1"

	// What the client sends for a still avatar.
	rec := httptest.NewRecorder()
	fh.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"/proxy/static.webp?url="+url.QueryEscape(tenantURL)+"&static=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (Nmd-Cache %q), want 200", rec.Code, rec.Header().Get("Nmd-Cache"))
	}
	// The original image was fetched directly, never the tenant's /proxy/.
	if c := f.count("img.remote.example/avatar.jpg"); c != 1 {
		t.Errorf("original fetched %d times, want 1", c)
	}
	if c := f.count("pokeski.fd-sns.com/proxy/avatar.webp"); c != 0 {
		t.Errorf("tenant /proxy/ fetched %d times, want 0", c)
	}
	// avatar (inner) + static (outer) = a still avatar.
	if len(conv.got) != 1 || conv.got[0].Variant.String() != "avatar" || !conv.got[0].NoAnimation {
		t.Errorf("conversion = %+v, want avatar with NoAnimation", conv.got)
	}
	// Same cache entry as a direct request for the still avatar.
	want := cachekey.Compute(orig, "avatar-static", "webp")
	if ck := rec.Header().Get("Nmd-Cache-Key"); len(ck) < 64 || ck[:64] != want {
		t.Errorf("Nmd-Cache-Key = %q, want key %s", ck, want)
	}

	// Through the shared proxy itself (Misskey's 301 target) as well.
	selfURL := "https://proxy.example/?url=" + url.QueryEscape(orig) + "&emoji=1"
	rec = httptest.NewRecorder()
	fh.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/proxy/image.webp?url="+url.QueryEscape(selfURL), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("self: status = %d (Nmd-Cache %q), want 200", rec.Code, rec.Header().Get("Nmd-Cache"))
	}
	if c := f.count("img.remote.example/avatar.jpg"); c != 2 {
		t.Errorf("self: original fetched %d times in total, want 2", c)
	}
}

func TestUnwrapTooDeep(t *testing.T) {
	f := &pathFetcher{}
	fh := newForkHandler(t, f, "")
	fh.h.deps.Unwrap = unwrap.New([]string{"proxy.example"}, nil, 1)

	u := "https://img.remote.example/a.jpg"
	u = "https://proxy.example/?url=" + url.QueryEscape(u)
	u = "https://proxy.example/?url=" + url.QueryEscape(u)
	rec := fh.get(u)
	if rec.Code != http.StatusForbidden || rec.Header().Get("Nmd-Cache") != "L1=DENY/BAD_REQ" {
		t.Errorf("status = %d, Nmd-Cache = %q, want 403 L1=DENY/BAD_REQ", rec.Code, rec.Header().Get("Nmd-Cache"))
	}
	if c := f.count("img.remote.example/a.jpg"); c != 0 {
		t.Errorf("fetched %d times, want 0", c)
	}
}
