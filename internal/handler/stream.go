package handler

// Streaming of video / audio served without a variant (fork addition).
//
// Misskey sends every remote drive file, videos included, through the proxy
// as a plain URL (no variant). The buffered path would read a whole video into
// memory, refuse anything over MAX_FILE_SIZE with 413, and start sending only
// after the download, without Range. Instead, a plain URL whose origin answers
// with video/* or audio/* (by Content-Type, or by the first bytes when the
// type is generic) is copied to the client as it arrives:
//
//   - The client's Range / If-Range go to the origin, and its 200 / 206,
//     Content-Range, Accept-Ranges, ETag and Last-Modified come back.
//   - Nothing is stored in L1 / L2 and singleflight is not used: each
//     request has its own origin request, so memory does not grow with the
//     file size.
//   - The client never talks to the origin; the request goes out through the
//     same fetcher (SSRF guard, blacklist, redirect rules, CDN-Loop).
//   - STREAM_MAX_FILE_SIZE bounds the size of the file; FETCH_TIMEOUT bounds
//     the wait for the headers and for each read; WRITE_TIMEOUT bounds each
//     write to the client instead of the whole response.

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/highemerly/media-delivery/internal/fetcher"
	"github.com/highemerly/media-delivery/internal/middleware"
	"github.com/highemerly/media-delivery/internal/response"
	"github.com/highemerly/media-delivery/internal/variant"
)

// streamBufSize is the copy buffer of one streamed response.
const streamBufSize = 64 << 10

var streamBufPool = sync.Pool{New: func() any {
	b := make([]byte, streamBufSize)
	return &b
}}

// streamMediaError is the sfResult.originErr of a plain URL whose origin
// answered with video / audio: the waiters stream it themselves.
type streamMediaError struct {
	contentType string
}

func (e *streamMediaError) Error() string { return "origin media is streamed: " + e.contentType }

// streamer returns the fetcher as an Opener when streaming is enabled
// (STREAM_MAX_FILE_SIZE > 0 and a fetcher that can stream).
func (h *ProxyHandler) streamer() fetcher.Opener {
	if h.deps.Cfg.Fetch.StreamMaxFileSize <= 0 {
		return nil
	}
	o, _ := h.deps.Fetcher.(fetcher.Opener)
	return o
}

// serveStream opens rawURL with the client's Range and streams the response
// if it is video / audio. knownCT is the type the media probe found ("" when
// the request comes straight from a Range request). It returns false, having
// written nothing, when the response is not (known to be) video / audio, so
// the caller can serve the request the buffered way.
func (h *ProxyHandler) serveStream(w http.ResponseWriter, r *http.Request, depth int, key, rawURL, domain, xcachePrefix string, wantFallback, debug bool, v variant.Variant, vkey, knownCT string) bool {
	// The stream outlives REQUEST_TIMEOUT, so it runs on the request context
	// from before the timeout: cancelled when the client disconnects, and
	// when the server starts shutting down (StreamCtx).
	base := middleware.Untimed(r.Context())
	ctx, cancel := context.WithCancel(base)
	defer cancel()
	stopping := h.streamStopCtx()
	defer context.AfterFunc(stopping, cancel)()

	// Until the response is known to be streamed, the usual budgets apply:
	// REQUEST_TIMEOUT (the request context) and FETCH_TIMEOUT for the
	// headers and the bytes sniffed. They are disarmed once it streams.
	stopReq := context.AfterFunc(r.Context(), cancel)
	classify := time.AfterFunc(h.fetchTimeout(), cancel)
	disarm := func() bool {
		a, b := stopReq(), classify.Stop()
		return a && b
	}
	defer disarm()

	t0 := time.Now()
	s, err := h.streamer().Open(ctx, rawURL, r.Header)
	fetchDur := time.Since(t0)
	if err != nil {
		if base.Err() != nil {
			return true // the client left: not an origin failure, nobody to answer
		}
		if stopping.Err() != nil {
			response.WriteError(w, http.StatusServiceUnavailable, h.deps.Cfg.Cache.Control5XX, xcachePrefix+", ORI=TIMEOUT", key, vkey)
			return true
		}
		if ctx.Err() != nil {
			// REQUEST_TIMEOUT / FETCH_TIMEOUT: a timeout like the buffered path's.
			err = fmt.Errorf("%w: %w", err, context.DeadlineExceeded)
		}
		h.handleFetchError(ctx, w, r, depth, key, rawURL, h.fetchError(ctx, domain, err), xcachePrefix, wantFallback, fetchDur, v, vkey)
		return true
	}

	if s.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		if knownCT == "" {
			// Not known to be media (an image answers 416 to a Range past
			// its end too): serve it the buffered way, without the Range.
			return false
		}
		// 416 is about this Range, not about the file: pass it through
		// without a negative cache entry, a circuit breaker failure or
		// edge caching.
		if cr := s.Header.Get("Content-Range"); cr != "" {
			w.Header().Set("Content-Range", cr)
		}
		response.Write(w, response.Params{
			StatusCode:   http.StatusRequestedRangeNotSatisfiable,
			CacheControl: "no-store",
			XCache:       xcachePrefix + ", ORI=416",
			CacheKey:     key,
			FetchDur:     fetchDur,
			LastModified: time.Now(),
			Variant:      vkey,
		})
		return true
	}
	if s.StatusCode < 200 || s.StatusCode >= 300 {
		oerr := h.originStatusError(ctx, key, rawURL, domain, s.StatusCode, s.RetryAfter, s.HasRetryAfter, s.FinalHost)
		h.handleOriginError(ctx, w, key, rawURL, oerr, xcachePrefix, wantFallback, fetchDur, v, vkey)
		return true
	}
	defer s.Body.Close()

	// Is it video / audio? A declared video/* or audio/* is; a declared
	// image/* is not; a generic type (application/octet-stream from object
	// storage) is decided by the first bytes when the body starts at the
	// beginning of the file, else by what the probe found. A multipart 206
	// (several ranges) of a known media file keeps its own Content-Type,
	// which carries the boundary.
	declared := s.Header.Get("Content-Type")
	var body io.Reader = s.Body
	ct := ""
	switch {
	case fetcher.IsStreamableMediaType(declared):
		ct = declared
	case fetcher.IsMediaType(declared):
	case knownCT != "" && strings.HasPrefix(strings.ToLower(declared), "multipart/byteranges"):
		ct = declared
	case startsAtZero(s):
		br := bufio.NewReaderSize(s.Body, 512)
		ct = fetcher.SniffStreamableMedia(declared, br)
		body = br
	case knownCT != "":
		ct = knownCT
	}
	if ct == "" {
		return false
	}

	limit := h.deps.Cfg.Fetch.StreamMaxFileSize
	if size := fileSize(s); size > limit {
		slog.Warn("origin media too large to stream", "url", rawURL, "size", size, "limit", limit)
		h.handleOriginError(ctx, w, key, rawURL, &fileTooLargeError{}, xcachePrefix, wantFallback, fetchDur, v, vkey)
		return true
	}
	if !disarm() {
		// A budget ran out while sniffing.
		if base.Err() != nil {
			return true
		}
		h.handleFetchError(ctx, w, r, depth, key, rawURL, h.fetchError(ctx, domain, context.DeadlineExceeded), xcachePrefix, wantFallback, fetchDur, v, vkey)
		return true
	}

	acceptRanges := s.Header.Get("Accept-Ranges")
	if acceptRanges == "" && s.StatusCode == http.StatusPartialContent {
		acceptRanges = "bytes"
	}
	response.WriteStreamHeaders(w, response.StreamParams{
		StatusCode:      s.StatusCode,
		CacheControl:    h.deps.Cfg.Cache.ControlSuccess,
		ContentType:     ct,
		ContentLength:   s.ContentLength,
		ContentRange:    s.Header.Get("Content-Range"),
		AcceptRanges:    acceptRanges,
		ETag:            s.Header.Get("ETag"),
		LastModified:    s.Header.Get("Last-Modified"),
		ContentEncoding: s.Header.Get("Content-Encoding"),
		XCache:          xcachePrefix + ", ORI=" + strconv.Itoa(s.StatusCode) + ", STREAM",
		CacheKey:        key,
		FetchDur:        fetchDur,
		OriginalURL:     rawURL,
		Debug:           debug,
		Variant:         vkey,
	})
	if r.Method == http.MethodHead {
		h.deps.Circuit.RecordSuccess(ctx, domain) //nolint:errcheck
		return true
	}

	// The server's WriteTimeout bounds the whole response, which a long video
	// cannot meet: move the deadline along with each write instead, so it
	// only cuts a client that stops reading.
	rc := http.NewResponseController(w)
	writeIdle := h.deps.Cfg.Server.WriteTimeout

	bufp := streamBufPool.Get().(*[]byte)
	defer streamBufPool.Put(bufp)
	buf := *bufp
	var written int64
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			written += int64(n)
			if written > limit {
				// The size was unknown up front (or wrong).
				slog.Warn("origin media stream exceeded the limit", "url", rawURL, "limit", limit)
				panic(http.ErrAbortHandler)
			}
			if writeIdle > 0 {
				_ = rc.SetWriteDeadline(time.Now().Add(writeIdle))
			}
			if _, werr := w.Write(buf[:n]); werr != nil {
				// The client left or stopped reading.
				return true
			}
		}
		if rerr == io.EOF {
			// Like the buffered path, success is the whole body, not the headers.
			h.deps.Circuit.RecordSuccess(ctx, domain) //nolint:errcheck
			return true
		}
		if rerr != nil {
			if base.Err() != nil {
				return true // the client left
			}
			if stopping.Err() != nil {
				slog.Info("media stream cut by shutdown", "url", rawURL, "written", written)
			} else {
				// The origin failed midway (stalled past FETCH_TIMEOUT, or
				// cut): an origin failure, as in the buffered path.
				h.deps.Circuit.RecordFailure(ctx, domain) //nolint:errcheck
				slog.Warn("origin media stream failed", "url", rawURL, "written", written, "err", rerr)
			}
			// The status line is gone already, so cut the connection rather
			// than end a truncated body cleanly.
			panic(http.ErrAbortHandler)
		}
	}
}

// streamStopCtx is cancelled when the server starts shutting down
// (Deps.StreamCtx), so that streams end before the shutdown window does.
func (h *ProxyHandler) streamStopCtx() context.Context {
	if h.deps.StreamCtx != nil {
		return h.deps.StreamCtx
	}
	return h.deps.ShutdownCtx
}

// fetchTimeout is FETCH_TIMEOUT, or 30s when unset.
func (h *ProxyHandler) fetchTimeout() time.Duration {
	if d := h.deps.Cfg.Fetch.Timeout; d > 0 {
		return d
	}
	return 30 * time.Second
}

// startsAtZero reports whether the body starts at the first byte of the file
// (a 200, or a 206 for "bytes 0-..."), so its first bytes can be sniffed.
func startsAtZero(s *fetcher.Stream) bool {
	if s.StatusCode != http.StatusPartialContent {
		return true
	}
	return strings.HasPrefix(s.Header.Get("Content-Range"), "bytes 0-")
}

// fileSize is the size of the whole file: Content-Length of a 200, or the
// complete length in Content-Range ("bytes 0-99/1234") of a 206. -1 if unknown.
func fileSize(s *fetcher.Stream) int64 {
	if s.StatusCode == http.StatusPartialContent {
		cr := s.Header.Get("Content-Range")
		if i := strings.LastIndexByte(cr, '/'); i >= 0 {
			if n, err := strconv.ParseInt(cr[i+1:], 10, 64); err == nil {
				return n
			}
		}
	}
	return s.ContentLength
}
