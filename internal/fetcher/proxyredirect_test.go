package fetcher

// A redirect to one of our own proxies (fork addition) is reported to the
// handler as ProxyRedirectError instead of being refused by the denylist, so
// the inner URL is fetched. The redirect target is never contacted.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/highemerly/media-delivery/internal/unwrap"
)

func TestFetchRedirectToOwnProxy(t *testing.T) {
	inner := "https://media.remote.example/io/avatar.png"
	target := "https://proxy.example/avatar.webp?url=" + url.QueryEscape(inner) + "&avatar=1"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, http.StatusFound)
	}))
	defer srv.Close()

	f := New(Config{
		Timeout:             5 * time.Second,
		MaxRedirects:        3,
		MaxFileSize:         1 << 20,
		AllowedPrivateCIDRs: []string{"127.0.0.0/8"},
		// The shared proxy is also on the origin denylist (it must not be
		// fetched as an origin). The proxy check has to win over it.
		Denylist: fakeDenylist{hosts: map[string]bool{"proxy.example": true}},
		Proxies:  unwrap.New([]string{"proxy.example"}, []string{"tenant.example"}, 5),
	})

	_, err := f.Fetch(context.Background(), srv.URL)
	var pr *ProxyRedirectError
	if !errors.As(err, &pr) {
		t.Fatalf("err = %v, want ProxyRedirectError", err)
	}
	if pr.URL != inner {
		t.Errorf("URL = %q, want %q", pr.URL, inner)
	}
	if got := pr.Flags.Get("avatar"); got != "1" {
		t.Errorf("Flags avatar = %q, want 1", got)
	}
	if errors.Is(err, ErrDenied) {
		t.Errorf("err = %v must not be ErrDenied", err)
	}
}

// A redirect to a tenant's /proxy/ is unwrapped too; the tenant host is only
// a proxy under /proxy/, so other paths still follow the normal rules.
func TestFetchRedirectToTenantProxy(t *testing.T) {
	inner := "https://media.remote.example/io/a.png"
	target := "https://tenant.example/proxy/avatar.webp?url=" + url.QueryEscape(inner) + "&avatar=1"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, http.StatusFound)
	}))
	defer srv.Close()

	f := New(Config{
		Timeout:             5 * time.Second,
		MaxRedirects:        3,
		MaxFileSize:         1 << 20,
		AllowedPrivateCIDRs: []string{"127.0.0.0/8"},
		Proxies:             unwrap.New(nil, []string{"tenant.example"}, 5),
	})
	_, err := f.Fetch(context.Background(), srv.URL)
	var pr *ProxyRedirectError
	if !errors.As(err, &pr) || pr.URL != inner {
		t.Fatalf("err = %v, want ProxyRedirectError to %q", err, inner)
	}
}
