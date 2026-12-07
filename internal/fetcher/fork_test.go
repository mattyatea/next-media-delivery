package fetcher

// Tests for the fork's changes (User-Agent, Retry-After, FinalHost) and for
// SSRF checks on redirect targets.

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newLoopbackFetcher(ua string) *HTTPFetcher {
	return New(Config{
		Timeout:      5 * time.Second,
		MaxRedirects: 3,
		MaxFileSize:  1 << 20,
		// Only the test server's address; every other private range stays blocked.
		AllowedPrivateCIDRs: []string{"127.0.0.1/32"},
		Version:             "1.2.3",
		UserAgent:           ua,
	})
}

func TestUserAgent(t *testing.T) {
	if got, want := UserAgent("", "1.2.3"), "nanasphere-mediaproxy/1.2.3 (+https://nanasphere.7si.app)"; got != want {
		t.Errorf("default = %q, want %q", got, want)
	}
	if got, want := UserAgent("", ""), "nanasphere-mediaproxy/dev (+https://nanasphere.7si.app)"; got != want {
		t.Errorf("no version = %q, want %q", got, want)
	}
	if got, want := UserAgent("custom/{version} x", "9"), "custom/9 x"; got != want {
		t.Errorf("template = %q, want %q", got, want)
	}

	var seen string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.UserAgent()
		w.Header().Set("Content-Type", "image/png")
		w.Write([]byte("ok")) //nolint:errcheck
	}))
	defer srv.Close()
	if _, err := newLoopbackFetcher("").Fetch(context.Background(), srv.URL); err != nil {
		t.Fatal(err)
	}
	if want := "nanasphere-mediaproxy/1.2.3 (+https://nanasphere.7si.app)"; seen != want {
		t.Errorf("sent User-Agent = %q, want %q", seen, want)
	}
}

func TestFetchRetryAfter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ra":
			w.Header().Set("Retry-After", "42")
			w.WriteHeader(http.StatusTooManyRequests)
		case "/no-ra":
			w.WriteHeader(http.StatusTooManyRequests)
		case "/redirect":
			http.Redirect(w, r, "/ra", http.StatusFound)
		}
	}))
	defer srv.Close()
	f := newLoopbackFetcher("")

	res, err := f.Fetch(context.Background(), srv.URL+"/ra")
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusTooManyRequests || !res.HasRetryAfter || res.RetryAfter != 42*time.Second {
		t.Errorf("/ra: %+v, want 429 with Retry-After 42s", res)
	}
	if res.FinalHost != "127.0.0.1" {
		t.Errorf("FinalHost = %q, want 127.0.0.1", res.FinalHost)
	}

	res, err = f.Fetch(context.Background(), srv.URL+"/no-ra")
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusTooManyRequests || res.HasRetryAfter {
		t.Errorf("/no-ra: %+v, want 429 without Retry-After", res)
	}

	res, err = f.Fetch(context.Background(), srv.URL+"/redirect")
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusTooManyRequests || res.RetryAfter != 42*time.Second {
		t.Errorf("/redirect: %+v, want the redirect target's 429", res)
	}
}

// A redirect from an allowed origin to an internal address is refused when
// the dialer connects, before any byte is sent.
func TestFetchBlocksRedirectToInternal(t *testing.T) {
	// The internal target: it must never be reached.
	reached := false
	inner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
	}))
	defer inner.Close()
	_, innerPort, _ := net.SplitHostPort(strings.TrimPrefix(inner.URL, "http://"))

	targets := []string{
		"http://[::1]:" + innerPort + "/",         // loopback (IPv6)
		"http://169.254.169.254/latest/meta-data", // link-local / cloud metadata
		"http://10.96.0.1/",                       // cluster service range
		"http://100.87.158.144/",                  // CGNAT (NetBird)
		"http://192.168.1.1/",                     // private
		"http://[fd00::1]/",                       // ULA
		"http://0.0.0.0:" + innerPort + "/",       // this host
	}
	for _, target := range targets {
		outer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target, http.StatusFound)
		}))
		// 127.0.0.1/32 is allowed for the outer server only; the inner one
		// is addressed by other forms (::1, 0.0.0.0) that stay blocked.
		_, err := newLoopbackFetcher("").Fetch(context.Background(), outer.URL)
		outer.Close()
		if err == nil || !strings.Contains(err.Error(), "ssrf:") {
			t.Errorf("redirect to %s: err = %v, want an ssrf error", target, err)
		}
	}
	if reached {
		t.Error("an internal target was reached through a redirect")
	}
}
