// Package fetcher provides an HTTP client for fetching origin media.
// SSRF protection is enforced by ssrf.go via a custom DialContext.
package fetcher

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/highemerly/media-delivery/internal/ratelimit"
)

// ErrFileTooLarge is returned when the response body exceeds MaxFileSize.
var ErrFileTooLarge = errors.New("file too large")

// ErrDenied is returned (wrapped) when a redirect target or a dialed IP is on
// the origin blacklist.
var ErrDenied = errors.New("origin denied by blacklist")

// ProxyRedirectError is returned when an origin redirects to one of our own
// proxies instead of to the media (fork addition). An instance's avatar route
// answers with a redirect to the shared proxy (or to its own /proxy/), which
// the proxy must not fetch: it would either hit itself or take a detour
// through another tenant. The handler unwraps this error, merges Flags into
// the request, and fetches URL directly.
type ProxyRedirectError struct {
	URL   string
	Flags url.Values
}

func (e *ProxyRedirectError) Error() string {
	return "redirect to own proxy: " + e.URL
}

// ProxyMatcher reports whether a URL is one of our own proxy URLs and returns
// its query. The fetcher checks every redirect target with it before the
// denylist, so a redirect to the shared proxy (which is blacklisted as an
// origin) is unwrapped rather than refused.
type ProxyMatcher interface {
	Match(*url.URL) (url.Values, bool)
}

// Denylist is the origin blacklist as seen by the fetcher. The handler checks
// the requested URL's host before fetching; the fetcher additionally checks
// every redirect target and every IP it connects to, so a redirect or a name
// resolving to a blocked IP cannot get around the blacklist.
type Denylist interface {
	DeniesHost(host string) bool
	DeniesIP(ip netip.Addr) bool
}

// DefaultUserAgent is the outbound User-Agent unless FETCH_USER_AGENT is set
// (fork change). "{version}" is replaced with the build version.
const DefaultUserAgent = "nanasphere-mediaproxy/{version} (+https://nanasphere.7si.app)"

// Result holds a successfully fetched response.
type Result struct {
	Body        io.ReadCloser
	ContentType string
	Size        int64 // -1 if unknown
	StatusCode  int
	// RetryAfter is the parsed Retry-After header of a non-2xx response;
	// HasRetryAfter is false when it was absent or unparsable (fork addition).
	RetryAfter    time.Duration
	HasRetryAfter bool
	// FinalHost is the host that produced the response, after redirects.
	FinalHost string
}

// Fetcher fetches a URL and returns the raw result.
type Fetcher interface {
	Fetch(ctx context.Context, rawURL string) (*Result, error)
}

// Config holds HTTPFetcher configuration.
type Config struct {
	Timeout             time.Duration
	MaxRedirects        int
	MaxFileSize         int64
	AllowedPrivateCIDRs []string // empty = block all private
	CDNName             string   // used for outbound CDN-Loop header (RFC 8586)
	Version             string   // app version embedded in User-Agent; defaults to "dev"
	UserAgent           string   // User-Agent template; "{version}" is replaced. Empty = DefaultUserAgent
	Denylist            Denylist // optional origin blacklist
	// Proxies recognises redirects to our own proxies (fork addition).
	Proxies ProxyMatcher
}

// HTTPFetcher is a production Fetcher with redirect limit and SSRF guard.
type HTTPFetcher struct {
	client      *http.Client
	// streamClient is client without the whole-response Timeout, for Open
	// (fork addition). It shares the transport (SSRF guard, connection pool)
	// and the redirect rules.
	streamClient *http.Client
	timeout      time.Duration
	maxFileSize  int64
	cdnName      string
	userAgent    string
}

func New(cfg Config) *HTTPFetcher {
	transport := newSSRFTransport(cfg.AllowedPrivateCIDRs, cfg.Denylist)
	// Disable automatic Accept-Encoding / transparent decompression.
	transport.base.DisableCompression = true

	redirectsLeft := cfg.MaxRedirects
	client := &http.Client{
		Timeout:   cfg.Timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= redirectsLeft {
				return fmt.Errorf("stopped after %d redirects", redirectsLeft)
			}
			// A redirect to our own proxy is a loop to unwrap, not a forbidden
			// origin: check it before the denylist (fork addition).
			if cfg.Proxies != nil {
				if q, ok := cfg.Proxies.Match(req.URL); ok {
					return &ProxyRedirectError{URL: q.Get("url"), Flags: q}
				}
			}
			if cfg.Denylist != nil && cfg.Denylist.DeniesHost(req.URL.Hostname()) {
				return fmt.Errorf("%w: redirect to %s", ErrDenied, req.URL.Hostname())
			}
			// Sanitize redirect request: remove sensitive headers.
			req.Header.Del("Cookie")
			req.Header.Del("Authorization")
			return nil
		},
	}
	streamClient := &http.Client{Transport: client.Transport, CheckRedirect: client.CheckRedirect}
	ua := UserAgent(cfg.UserAgent, cfg.Version)
	return &HTTPFetcher{
		client:       client,
		streamClient: streamClient,
		timeout:      cfg.Timeout,
		maxFileSize:  cfg.MaxFileSize,
		cdnName:      cfg.CDNName,
		userAgent:    ua,
	}
}

// UserAgent builds the outbound User-Agent from a template ("" means
// DefaultUserAgent) and the build version ("" means "dev").
func UserAgent(template, version string) string {
	if template == "" {
		template = DefaultUserAgent
	}
	if version == "" {
		version = "dev"
	}
	return strings.ReplaceAll(template, "{version}", version)
}

func (f *HTTPFetcher) Fetch(ctx context.Context, rawURL string) (*Result, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}

	f.setRequestHeaders(req)

	resp, err := f.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}

	finalHost := ""
	if resp.Request != nil && resp.Request.URL != nil {
		finalHost = resp.Request.URL.Hostname()
	}

	// Non-2xx: the handler only needs the status (and Retry-After), so the
	// error body is not read (fork change: upstream read 4xx/5xx bodies too).
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		ra, hasRA := ratelimit.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		return &Result{StatusCode: resp.StatusCode, RetryAfter: ra, HasRetryAfter: hasRA, FinalHost: finalHost}, nil
	}

	// Video / audio that the handler will stream (fork addition): stop at
	// the headers, before anything of the body is buffered.
	var src io.Reader = resp.Body
	if mediaProbe(ctx) {
		br := bufio.NewReaderSize(resp.Body, sniffLen)
		if ct := SniffStreamableMedia(resp.Header.Get("Content-Type"), br); ct != "" {
			resp.Body.Close()
			return nil, &StreamMediaError{ContentType: ct}
		}
		src = br
	}

	// Limit body size and detect oversize responses.
	limited := io.LimitReader(src, f.maxFileSize+1)
	body, err := io.ReadAll(limited)
	resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if int64(len(body)) > f.maxFileSize {
		return nil, ErrFileTooLarge
	}

	return &Result{
		Body:        io.NopCloser(io.NopCloser(newBytesReader(body))),
		ContentType: resp.Header.Get("Content-Type"),
		Size:        int64(len(body)),
		StatusCode:  resp.StatusCode,
		FinalHost:   finalHost,
	}, nil
}

// setRequestHeaders sets the outbound User-Agent, Accept and CDN-Loop.
func (f *HTTPFetcher) setRequestHeaders(req *http.Request) {
	req.Header.Set("User-Agent", f.userAgent)
	req.Header.Set("Accept", "image/*, video/*, audio/*, */*;q=0.8")
	if f.cdnName != "" {
		cdnInfo := f.cdnName + "; v=1.0"
		existing := req.Header.Get("CDN-Loop")
		if existing == "" {
			req.Header.Set("CDN-Loop", cdnInfo)
		} else {
			req.Header.Set("CDN-Loop", existing+", "+cdnInfo)
		}
	}
}

type bytesReader struct{ data []byte; pos int }
func newBytesReader(data []byte) *bytesReader { return &bytesReader{data: data} }
func (r *bytesReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) { return 0, io.EOF }
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}
