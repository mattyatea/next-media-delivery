package fetcher

// Streaming of large video / audio (fork addition).
//
// Fetch reads the whole body into memory (up to MAX_FILE_SIZE) so that it can
// be converted and cached. That is right for images but not for a 250 MB
// video: it is refused with 413, and smaller videos only start playing after
// the proxy has downloaded all of them, with no seeking. Video and audio that
// are served as they are (no variant) are therefore streamed instead: the
// handler first asks Fetch to stop at the response headers when the body is
// media (WithMediaProbe), and then opens its own request with Open, which
// forwards the client's Range and hands back the unread body.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/highemerly/media-delivery/internal/imageinfo"
	"github.com/highemerly/media-delivery/internal/ratelimit"
)

// sniffLen is how many leading bytes are looked at to tell the media type of
// a response with a generic Content-Type (same as http.DetectContentType).
const sniffLen = 512

// defaultStreamIdle bounds Open's waits when FETCH_TIMEOUT is not set.
const defaultStreamIdle = 30 * time.Second

// StreamMediaError is returned by Fetch when the context carries
// WithMediaProbe and the origin answered 2xx with video or audio. Nothing of
// the body has been buffered; ContentType is the declared type, or the sniffed
// one when the declared type was generic (application/octet-stream, ...).
type StreamMediaError struct {
	ContentType string
}

func (e *StreamMediaError) Error() string {
	return "origin media is streamed, not fetched: " + e.ContentType
}

type mediaProbeKey struct{}

// WithMediaProbe marks ctx so that Fetch stops at the headers of a video or
// audio response and returns *StreamMediaError instead of reading the body.
func WithMediaProbe(ctx context.Context) context.Context {
	return context.WithValue(ctx, mediaProbeKey{}, true)
}

func mediaProbe(ctx context.Context) bool {
	v, _ := ctx.Value(mediaProbeKey{}).(bool)
	return v
}

// IsStreamableMediaType reports whether a Content-Type value is video/* or
// audio/* (parameters and case ignored).
func IsStreamableMediaType(ct string) bool {
	base, _, err := mime.ParseMediaType(ct)
	if err != nil {
		base = strings.ToLower(strings.TrimSpace(ct))
	}
	return strings.HasPrefix(base, "video/") || strings.HasPrefix(base, "audio/")
}

// IsMediaType reports whether ct is image/*, video/* or audio/*.
func IsMediaType(ct string) bool {
	base, _, err := mime.ParseMediaType(ct)
	if err != nil {
		base = strings.ToLower(strings.TrimSpace(ct))
	}
	return strings.HasPrefix(base, "image/") || strings.HasPrefix(base, "video/") || strings.HasPrefix(base, "audio/")
}

// SniffStreamableMedia returns the Content-Type to stream a body under, or ""
// when it is not video / audio. A declared video/* or audio/* is taken as it
// is; any other declared media type (image/*) is not streamed; a generic type
// is decided from the first bytes, which are peeked and stay in br.
func SniffStreamableMedia(declared string, br *bufio.Reader) string {
	if IsStreamableMediaType(declared) {
		return declared
	}
	if IsMediaType(declared) {
		return ""
	}
	head, _ := br.Peek(sniffLen) // fewer bytes (short body, error) is fine
	if ct := imageinfo.DetectContentType(head); IsStreamableMediaType(ct) {
		return ct
	}
	// QuickTime (.mov from phones) is ISO-BMFF with the "qt  " brand, which
	// net/http does not recognise.
	if len(head) >= 12 && string(head[4:8]) == "ftyp" && string(head[8:12]) == "qt  " {
		return "video/quicktime"
	}
	return ""
}

// Stream is an origin response whose body has not been read.
type Stream struct {
	StatusCode int
	Header     http.Header
	// ContentLength is the length of this response's body (-1 if unknown).
	ContentLength int64
	// Body is nil for non-2xx responses (their bodies are not used). The
	// caller must Close it.
	Body io.ReadCloser
	// RetryAfter / HasRetryAfter are the parsed Retry-After of a non-2xx response.
	RetryAfter    time.Duration
	HasRetryAfter bool
	FinalHost     string
}

// Opener is implemented by fetchers that can hand out an origin body without
// buffering it. The handler streams video / audio only when its Fetcher is
// also an Opener.
type Opener interface {
	Open(ctx context.Context, rawURL string, reqHeader http.Header) (*Stream, error)
}

// streamedRequestHeaders are copied from the client's request to the origin.
var streamedRequestHeaders = []string{"Range", "If-Range"}

// Open sends a GET for rawURL with the same client, SSRF guard, blacklist and
// redirect rules as Fetch, forwarding Range / If-Range from reqHeader, and
// returns as soon as the response headers arrive.
//
// There is no deadline on the whole response (a long video takes as long as
// the client takes to watch it): the headers must arrive within FETCH_TIMEOUT,
// and so must every read of the body. Cancelling ctx aborts the transfer.
func (f *HTTPFetcher) Open(ctx context.Context, rawURL string, reqHeader http.Header) (*Stream, error) {
	ctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("build request: %w", err)
	}
	f.setRequestHeaders(req)
	for _, name := range streamedRequestHeaders {
		if v := reqHeader.Get(name); v != "" {
			req.Header.Set(name, v)
		}
	}

	idle := f.timeout
	if idle <= 0 {
		idle = defaultStreamIdle
	}
	timer := time.AfterFunc(idle, cancel)
	resp, err := f.streamClient.Do(req)
	if !timer.Stop() {
		// The header timeout fired (or is firing).
		if err == nil {
			resp.Body.Close()
		}
		cancel()
		return nil, fmt.Errorf("fetch: %w", &timeoutError{op: "response headers", d: idle})
	}
	if err != nil {
		cancel()
		return nil, fmt.Errorf("fetch: %w", err)
	}

	s := &Stream{
		StatusCode:    resp.StatusCode,
		Header:        resp.Header,
		ContentLength: resp.ContentLength,
	}
	if resp.Request != nil && resp.Request.URL != nil {
		s.FinalHost = resp.Request.URL.Hostname()
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		cancel()
		s.RetryAfter, s.HasRetryAfter = ratelimit.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		return s, nil
	}
	s.Body = &idleBody{rc: resp.Body, timer: timer, idle: idle, cancel: cancel}
	return s, nil
}

// idleBody bounds each Read of an origin body by idle. Only the time spent
// inside Read counts: while the handler is blocked writing to a slow client
// the timer is stopped, so a slow viewer is not taken for a stalled origin.
type idleBody struct {
	rc     io.ReadCloser
	timer  *time.Timer
	idle   time.Duration
	cancel context.CancelFunc
	closed bool
}

func (b *idleBody) Read(p []byte) (int, error) {
	b.timer.Reset(b.idle)
	n, err := b.rc.Read(p)
	if !b.timer.Stop() && err != nil && !errors.Is(err, io.EOF) {
		return n, &timeoutError{op: "body read", d: b.idle}
	}
	return n, err
}

func (b *idleBody) Close() error {
	if b.closed {
		return nil
	}
	b.closed = true
	b.timer.Stop()
	err := b.rc.Close()
	b.cancel()
	return err
}

// timeoutError is a net.Error-style timeout for the streaming deadlines.
type timeoutError struct {
	op string
	d  time.Duration
}

func (e *timeoutError) Error() string   { return fmt.Sprintf("%s timed out after %s", e.op, e.d) }
func (e *timeoutError) Timeout() bool   { return true }
func (e *timeoutError) Temporary() bool { return true }
