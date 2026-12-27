package handler

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/highemerly/media-delivery/internal/converter"
	"github.com/highemerly/media-delivery/internal/fetcher"
)

// The fetcher, converter and redirect target may all include the original
// request in an error. Exercise the actual log sites, including DEBUG.
func TestOriginLogsOmitRequestData(t *testing.T) {
	const origin = "https://private-user:private-password@private-host.example/private-file?token=private-query"
	timeout := &url.Error{Op: "Get", URL: origin, Err: context.DeadlineExceeded}
	dns := &net.DNSError{Err: "private-detail", Name: "private-host.example", IsNotFound: true}
	for _, tc := range []struct {
		name    string
		fetch   fetcher.Fetcher
		flags   string
		status  int
		message string
		reason  string
	}{
		{"timeout", &statusFetcher{err: fmt.Errorf("fetch: %w", timeout)}, "", 502, "origin network error", "timeout"},
		{"dns", &statusFetcher{err: dns}, "fallback=1", 200, "origin network error", "dns_not_found"},
		{"cached", &statusFetcher{err: fetcher.ErrCachedDNSNotFound}, "", 502, "DNS not-found cache hit", ""},
		{"denied", &statusFetcher{err: fmt.Errorf("%w: %s", fetcher.ErrDenied, origin)}, "", 403, "origin denied by blacklist", ""},
		{"large", &statusFetcher{err: fetcher.ErrFileTooLarge}, "", 413, "origin response too large", ""},
		{"limited", &statusFetcher{status: 429, ra: time.Second, hasRA: true, finalHost: "private-final.example"}, "", 429, "origin rate limited", ""},
		{"redirect", &redirectFetcher{from: origin, to: origin + "&private-inner=1"}, "", 200, "unwrapped redirect to own proxy", ""},
		{"loop", &redirectFetcher{from: origin, to: origin}, "", 403, "redirect to own proxy nested too deeply", ""},
		{"rejected", &bodyFetcher{ct: "text/html; private-param=" + origin}, "", 422, "disallowed content-type from origin", ""},
		{"sniffed", &bodyFetcher{ct: origin, body: []byte("\x89PNG\r\n\x1a\n")}, "", 200, "origin content-type sniffed", ""},
		{"conversion", &bodyFetcher{ct: "image/unknown", body: []byte(origin)}, "preview=1", 502, "conversion failed", "unsupported_input"},
		{"original", &bodyFetcher{ct: "image/unknown", body: []byte(origin)}, "preview=1&fallback=1", 200, "conversion failed; serving original via fallback", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			old := slog.Default()
			t.Cleanup(func() { slog.SetDefault(old) })
			slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
			fh := newForkHandler(t, tc.fetch, "")
			fh.h.deps.Converter = converter.New(converter.Config{Concurrency: 1, MaxPixels: 1 << 20})
			rec := fh.get(origin, tc.flags)
			fh.h.deps.WG.Wait()
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d", rec.Code, tc.status)
			}
			if strings.Contains(buf.String(), "private-") || strings.Contains(buf.String(), "https://") {
				t.Fatal("log contained request data")
			}
			found := 0
			for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
				var entry map[string]any
				if err := json.Unmarshal(line, &entry); err != nil {
					t.Fatal(err)
				}
				for _, key := range []string{"url", "host", "final_host", "err", "declared"} {
					if _, ok := entry[key]; ok {
						t.Errorf("unexpected log field %q", key)
					}
				}
				if entry["msg"] == tc.message {
					found++
					if tc.reason != "" && entry["reason"] != tc.reason {
						t.Errorf("reason = %v, want %s", entry["reason"], tc.reason)
					}
					if tc.message == "origin network error" {
						if entry["timeout"] != (tc.name == "timeout") || entry["fallback"] != (tc.status == http.StatusOK) || entry["fetch_ms"] == nil {
							t.Errorf("missing network diagnostics: %v", entry)
						}
					}
					if tc.name == "limited" && (entry["ttl"] != float64(time.Second) || entry["has_retry_after"] != true) {
						t.Errorf("missing rate limit diagnostics: %v", entry)
					}
					if tc.name == "conversion" && entry["input_type"] != "unknown" {
						t.Errorf("expected the detected input type, got %v", entry)
					}
				}
			}
			if found != 1 {
				t.Errorf("got %d %q messages, want 1", found, tc.message)
			}
		})
	}
}

func TestNetworkReason(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fetcher.ErrCachedDNSNotFound, cachedDNS},
		{context.Canceled, "canceled"},
		{context.DeadlineExceeded, "timeout"},
		{&net.DNSError{IsNotFound: true}, "dns_not_found"},
		{&net.DNSError{IsTimeout: true}, "timeout"},
		{&net.DNSError{IsTemporary: true}, "dns"},
		{&tls.CertificateVerificationError{Err: x509.HostnameError{Certificate: &x509.Certificate{}, Host: "private.example"}}, "tls_hostname"},
		{&tls.CertificateVerificationError{Err: errors.New("private")}, "tls_certificate"},
		{tls.RecordHeaderError{Msg: "private"}, "tls_record"},
		{&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, "connection_refused"},
		{syscall.ECONNRESET, "connection_reset"},
		{syscall.EHOSTUNREACH, "unreachable"},
		{syscall.ENETUNREACH, "unreachable"},
		{&net.OpError{Op: "read", Err: errors.New("private")}, "network"},
		{io.EOF, "eof"},
		{io.ErrUnexpectedEOF, "eof"},
		{errors.New("private: timeout, no such host"), "other"},
	} {
		wrapped := fmt.Errorf("fetch: %w", &url.Error{Op: "Get", URL: "https://private.example", Err: tc.err})
		if got := networkReason(wrapped); got != tc.want {
			t.Errorf("%T: got %q, want %q", tc.err, got, tc.want)
		}
	}
}

type brokenStream struct{ *statusFetcher }

func (f *brokenStream) Open(_ context.Context, rawURL string, _ http.Header) (*fetcher.Stream, error) {
	err := &url.Error{Op: "read", URL: rawURL, Err: io.ErrUnexpectedEOF}
	return &fetcher.Stream{
		StatusCode:    http.StatusOK,
		Header:        http.Header{"Content-Type": {"video/mp4"}},
		ContentLength: -1,
		Body:          io.NopCloser(io.MultiReader(strings.NewReader("abc"), iotest.ErrReader(err))),
	}, nil
}

func TestStreamFailureLogOmitsRequestData(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	stream := &brokenStream{&statusFetcher{err: &fetcher.StreamMediaError{ContentType: "video/mp4"}}}
	fh := newForkHandler(t, stream, "")
	fh.h.deps.Cfg.Fetch.StreamMaxFileSize = 1000
	defer func() {
		if v := recover(); v != http.ErrAbortHandler {
			t.Fatalf("expected a truncated response to abort, got %v", v)
		}
		if strings.Contains(buf.String(), "private-") || !strings.Contains(buf.String(), `"reason":"eof"`) ||
			!strings.Contains(buf.String(), `"written":3`) {
			t.Fatal("expected only the stream failure category and number of bytes written")
		}
	}()
	fh.get("https://private-host.example/file?token=private-query")
}
