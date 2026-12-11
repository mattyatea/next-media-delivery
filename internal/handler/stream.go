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
// written nothing, when the response is not video / audio, so the caller can
// serve the request the buffered way.
func (h *ProxyHandler) serveStream(w http.ResponseWriter, r *http.Request, depth int, key, rawURL, domain, xcachePrefix string, wantFallback, debug bool, v variant.Variant, vkey, knownCT string) bool {
	// The stream outlives REQUEST_TIMEOUT, so it runs on the request context
	// from before the timeout: cancelled when the client disconnects, and on
	// shutdown.
	base := middleware.Untimed(r.Context())
	ctx, cancel := context.WithCancel(base)
	defer cancel()
	stop := context.AfterFunc(h.deps.ShutdownCtx, cancel)
	defer stop()

	t0 := time.Now()
	s, err := h.streamer().Open(ctx, rawURL, r.Header)
	fetchDur := time.Since(t0)
	if err != nil {
		if ctx.Err() != nil {
			// The client left, or the server is stopping, before the origin
			// answered: not an origin failure.
			if base.Err() == nil {
				response.WriteError(w, http.StatusServiceUnavailable, h.deps.Cfg.Cache.Control5XX, xcachePrefix+", ORI=TIMEOUT", key, vkey)
			}
			return true
		}
		h.handleFetchError(ctx, w, r, depth, key, rawURL, h.fetchError(ctx, domain, err), xcachePrefix, wantFallback, fetchDur, v, vkey)
		return true
	}

	// 416 is about this Range, not about the file: pass it through without
	// a negative cache entry, a circuit breaker failure or edge caching.
	if s.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		if cr := s.Header.Get("Content-Range"); cr != "" {
			w.Header().Set("Content-Range", cr)
		}
		response.WriteError(w, http.StatusRequestedRangeNotSatisfiable, "no-store", xcachePrefix+", ORI=416", key, vkey)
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
	// storage) is what the probe found, or else what the first bytes say
	// (only when the body starts at the beginning of the file).
	declared := s.Header.Get("Content-Type")
	var body io.Reader = s.Body
	ct := ""
	switch {
	case fetcher.IsStreamableMediaType(declared):
		ct = declared
	case fetcher.IsMediaType(declared):
	case knownCT != "":
		ct = knownCT
	case startsAtZero(s):
		br := bufio.NewReaderSize(s.Body, 512)
		ct = fetcher.SniffStreamableMedia(declared, br)
		body = br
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
	h.deps.Circuit.RecordSuccess(ctx, domain) //nolint:errcheck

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
			return true
		}
		if rerr != nil {
			if ctx.Err() != nil {
				return true
			}
			// The origin failed midway: the status line is gone already, so
			// cut the connection rather than end a truncated body cleanly.
			slog.Warn("origin media stream failed", "url", rawURL, "written", written, "err", rerr)
			panic(http.ErrAbortHandler)
		}
	}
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
