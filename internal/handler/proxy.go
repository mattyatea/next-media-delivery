// Package handler implements the Misskey-compatible media proxy endpoint.
package handler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/highemerly/media-delivery/internal/blacklist"
	"github.com/highemerly/media-delivery/internal/cache/l1"
	"github.com/highemerly/media-delivery/internal/cache/l2"
	"github.com/highemerly/media-delivery/internal/cachekey"
	"github.com/highemerly/media-delivery/internal/config"
	"github.com/highemerly/media-delivery/internal/converter"
	"github.com/highemerly/media-delivery/internal/fallback"
	"github.com/highemerly/media-delivery/internal/fetcher"
	"github.com/highemerly/media-delivery/internal/format"
	"github.com/highemerly/media-delivery/internal/imageinfo"
	"github.com/highemerly/media-delivery/internal/ratelimit"
	"github.com/highemerly/media-delivery/internal/response"
	"github.com/highemerly/media-delivery/internal/store"
	"github.com/highemerly/media-delivery/internal/unwrap"
	"github.com/highemerly/media-delivery/internal/variant"
)

// sfResult is the value shared among singleflight waiters.
// On origin error, data/contentType are empty and originErr is set.
type sfResult struct {
	data           []byte
	contentType    string
	fetchDur       time.Duration
	convertDur     time.Duration
	originErr      error // non-nil when origin returned an error
	// skipCache instructs the caller not to write to L1/L2/AccessTracker.
	// Used when the response should not be cached (e.g. bad Content-Type).
	// Add new conditions here as needed.
	skipCache      bool
	originSize     int64  // raw fetch size before conversion; 0 if unknown
	originFormat   string // MIME type of origin response before conversion; non-empty only when conversion occurred
}

// Deps holds all dependencies for the proxy handler.
type Deps struct {
	L1          *l1.Cache
	L2          l2.Store
	Tracker     store.AccessTracker
	NegCache    store.NegativeCache
	Circuit     store.CircuitBreaker
	Fetcher     fetcher.Fetcher
	Converter   converter.Converter
	Fallback    *fallback.Store
	Blacklist   *blacklist.Blacklist
	// Unwrap removes our own proxies from ?url= (fork addition); nil disables it.
	Unwrap      *unwrap.Unwrapper
	// Backoff holds hosts in a 429 window (fork addition); nil disables it.
	Backoff     *ratelimit.HostBackoff
	WG          *sync.WaitGroup
	Cfg         *config.Config
	// StreamCtx is cancelled when the proxy server starts shutting down
	// (fork addition), before it waits for active requests, so streamed
	// videos end instead of holding the shutdown. nil means ShutdownCtx.
	StreamCtx context.Context
	// ShutdownCtx is cancelled when the server begins graceful shutdown.
	// Async goroutines (L2 writes, tracker updates) use it so they are
	// interrupted cleanly instead of running against context.Background().
	ShutdownCtx context.Context
}

// ProxyHandler is the main HTTP handler for /proxy/{filename}.
type ProxyHandler struct {
	deps    Deps
	sf      singleflight.Group
	lookups cacheLookups
}

func NewProxyHandler(deps Deps) *ProxyHandler {
	return &ProxyHandler{deps: deps}
}

func (h *ProxyHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.serve(w, r, 0)
}

// serve handles one request. depth counts redirects to our own proxies that
// have been unwrapped so far (fork addition); it bounds a redirect chain that
// only bounces back to the proxy.
func (h *ProxyHandler) serve(w http.ResponseWriter, r *http.Request, depth int) {
	// 0. Unwrap ?url= that points at our own proxies (fork addition): a
	// tenant's /proxy/ or the shared proxy itself. The innermost URL is
	// fetched directly with the variant flags of every level merged.
	if h.deps.Unwrap != nil {
		q, depth, err := h.deps.Unwrap.Unwrap(r.URL.Query())
		if err != nil {
			response.WriteError(w, http.StatusForbidden,
				h.deps.Cfg.Cache.ControlDeny,
				"L1=DENY/BAD_REQ",
				"", "raw")
			return
		}
		if depth > 0 {
			r = r.Clone(r.Context())
			r.URL.RawQuery = q.Encode()
		}
	}

	// 1. Parse query parameters.
	parsed := variant.ParseQuery(r, h.deps.Cfg.Security.DebugKey)
	v := parsed.Variant
	wantFallback := parsed.WantFallback
	debug := parsed.Debug
	// vkey is the variant label used for the cache key and the Nmd-Cache-Key
	// v= field. emoji/avatar with ?static=1 get their own label because they
	// pass an animated source through unchanged without it.
	vkey := v.CacheString(parsed.NoAnim)

	// Derive output format from the filename extension in the URL path.
	// e.g. /proxy/avatar.avif → AVIF, /proxy/avatar.webp → WebP (default).
	// AVIF is supported only for emoji, avatar, and preview; other variants fall back to WebP.
	filename := strings.TrimPrefix(r.URL.Path, "/proxy/")
	f := format.FromFilename(filename)
	if f == format.AVIF && !v.SupportsAVIF() {
		f = format.WebP
	}

	rawURL := r.URL.Query().Get("url")
	if rawURL == "" {
		http.Error(w, "missing url parameter", http.StatusBadRequest)
		return
	}

	// 2. Validate URL scheme (http/https only).
	parsedURL, err := url.Parse(rawURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
		response.WriteError(w, http.StatusForbidden,
			h.deps.Cfg.Cache.ControlDeny,
			"L1=DENY/BAD_REQ",
			"", vkey)
		return
	}

	// 3. Compute cache key.
	key := cachekey.Compute(rawURL, vkey, f.String())

	ctx := r.Context()

	// 5. Negative cache check (skipped when debug=true).
	if negEntry, hit, err := h.deps.NegCache.Get(ctx, key); !debug && err == nil && hit {
		h.lookups.negative.Add(1)
		xcache := negativeCacheXCache(negEntry.Status)
		// For a 429 the remaining time is what is left of the entry, so the
		// edge and the browser drop it when this Pod would ask again.
		remaining := time.Until(negEntry.ExpireAt)
		if wantFallback && h.deps.Fallback != nil {
			// Serve fallback image without hitting the origin again.
			img := h.deps.Fallback.Get(v)
			response.Write(w, response.Params{
				StatusCode:   http.StatusOK,
				CacheControl: h.fallbackCacheControl(negEntry.Status, remaining),
				ContentType:  img.ContentType,
				Body:         img.Data,
				XCache:       xcache + ", L1=FALLBACK",
				CacheKey:     key,
				LastModified: time.Now(),
				Variant:      vkey,
			})
			return
		}
		cc, httpStatus := h.originErrorCacheControl(negEntry.Status, remaining)
		setRetryAfter(w, httpStatus, remaining)
		response.WriteError(w, httpStatus, cc, xcache, key, vkey)
		return
	}

	// 6. Circuit breaker check.
	domain := parsedURL.Hostname()
	if allow, err := h.deps.Circuit.Allow(ctx, domain); err == nil && !allow {
		// Fork change: upstream always sent max-age=1800. The edge must not
		// keep the 503 (or the fallback image) after the circuit half-opens,
		// so max-age is the time left on the circuit.
		remaining, _ := h.deps.Circuit.OpenRemaining(ctx, domain)
		cc := ratelimit.MaxAge(remaining)
		if wantFallback && h.deps.Fallback != nil {
			img := h.deps.Fallback.Get(v)
			response.Write(w, response.Params{
				StatusCode:   http.StatusOK,
				CacheControl: cc,
				ContentType:  img.ContentType,
				Body:         img.Data,
				XCache:       "L1=DENY/WAIT, L1=FALLBACK",
				CacheKey:     key,
				LastModified: time.Now(),
				Variant:      vkey,
			})
			return
		}
		setRetryAfter(w, http.StatusServiceUnavailable, remaining)
		response.WriteError(w, http.StatusServiceUnavailable,
			cc,
			"L1=DENY/WAIT",
			key, vkey)
		return
	}

	// 7. Blacklist check.
	if h.deps.Blacklist != nil && h.deps.Blacklist.IsDenied(rawURL) {
		response.WriteError(w, http.StatusForbidden,
			h.deps.Cfg.Cache.ControlDeny,
			"L1=DENY/BAD_DOMAIN",
			key, vkey)
		return
	}

	// 8. L1 cache lookup (skipped when debug=true).
	xcachePrefix := "L1=MISS"
	if !debug {
		if entry, err := h.deps.L1.Get(key); err == nil && entry != nil {
			h.lookups.l1.Add(1)
			h.asyncTrackerSet(key)
			etag := weakETag(entry.StoredAt, entry.Size)
			// RFC 9110 §13.1.3: If-None-Match takes precedence over If-Modified-Since.
			// Evaluate IMS only when INM is absent.
			if checkETagMatch(r, etag) || (r.Header.Get("If-None-Match") == "" && checkNotModified(r, entry.StoredAt)) {
				response.WriteNotModified(w, response.Params{
					CacheControl: h.deps.Cfg.Cache.ControlSuccess,
					XCache:       "L1=HIT",
					CacheKey:     key,
					Cacheable:    true,
					LastModified: entry.StoredAt,
					ETag:         etag,
					Variant:      vkey,
				})
				return
			}
			response.Write(w, response.Params{
				StatusCode:   http.StatusOK,
				CacheControl: h.deps.Cfg.Cache.ControlSuccess,
				ContentType:  entry.ContentType,
				Body:         entry.Body,
				XCache:       "L1=HIT",
				CacheKey:     key,
				Cacheable:    true,
				LastModified: entry.StoredAt,
				ETag:         etag,
				OriginalURL:  rawURL,
				Variant:      vkey,
			})
			return
		} else if err != nil {
			slog.Error("l1 get error", "key", key, "err", err)
		}

		// 9. L2 cache lookup (S3_ENABLED only; skipped when debug=true).
		if h.deps.L2.Enabled() {
			if obj, err := h.deps.L2.Get(ctx, key); err == nil && obj != nil {
				body, readErr := io.ReadAll(obj.Body)
				obj.Body.Close()
				if readErr == nil {
					h.lookups.l2.Add(1)
					h.asyncL1Put(key, body, obj.ContentType)
					h.asyncTrackerSet(key)
					response.Write(w, response.Params{
						StatusCode:   http.StatusOK,
						CacheControl: h.deps.Cfg.Cache.ControlSuccess,
						ContentType:  obj.ContentType,
						Body:         body,
						XCache:       "L1=MISS, L2=HIT",
						CacheKey:     key,
						Cacheable:    true,
						LastModified: obj.StoredAt,
						OriginalURL:  rawURL,
						Variant:      vkey,
					})
					return
				}
			}
			xcachePrefix = "L1=MISS, L2=MISS"
		}
		h.lookups.miss.Add(1)
	}

	// 9.5. Host-wide 429 window (fork addition). A host that answered 429 is
	// not asked again until its window ends; cache misses for it are answered
	// at once, and the edge re-asks when the window ends (max-age = time left).
	// Skipped for debug requests.
	if !debug && h.deps.Backoff != nil {
		if remaining := h.deps.Backoff.Remaining(domain); remaining > 0 {
			xc := xcachePrefix + ", L1=DENY/RATELIMIT"
			cc := ratelimit.MaxAge(remaining)
			if wantFallback && h.deps.Fallback != nil {
				img := h.deps.Fallback.Get(v)
				response.Write(w, response.Params{
					StatusCode:   http.StatusOK,
					CacheControl: cc,
					ContentType:  img.ContentType,
					Body:         img.Data,
					XCache:       xc + ", L1=FALLBACK",
					CacheKey:     key,
					LastModified: time.Now(),
					Variant:      vkey,
				})
				return
			}
			setRetryAfter(w, http.StatusTooManyRequests, remaining)
			response.WriteError(w, http.StatusTooManyRequests, cc, xc, key, vkey)
			return
		}
	}

	// 9.7. A Range request for a plain URL (fork addition) is a media player
	// reading a video or audio: open the origin with the Range and stream the
	// answer. If it turns out not to be video / audio, nothing has been
	// written and the request continues below like any other.
	if v == variant.Raw && h.streamer() != nil && r.Header.Get("Range") != "" {
		if h.serveStream(w, r, depth, key, rawURL, domain, xcachePrefix, wantFallback, debug, v, vkey, "") {
			return
		}
	}

	// 10. Origin fetch.
	// debug=true bypasses singleflight to ensure a fresh request every time.
	var sfVal *sfResult
	if debug {
		val, err := h.sharedFetch(key, rawURL, v, f, domain, debug, parsed.NoAnim)
		if err != nil {
			h.handleFetchError(ctx, w, r, depth, key, rawURL, err, xcachePrefix, wantFallback, 0, v, vkey)
			return
		}
		sfVal = val
	} else {
		// Singleflight deduplicates concurrent requests for the same key.
		// The shared fetch runs on its own context (see sharedFetch), so a
		// caller that disconnects or times out only stops waiting: the fetch
		// keeps going for the other waiters and still populates the cache.
		ch := h.sf.DoChan(key, func() (interface{}, error) {
			return h.sharedFetch(key, rawURL, v, f, domain, debug, parsed.NoAnim)
		})
		select {
		case res := <-ch:
			if res.Err != nil {
				h.handleFetchError(ctx, w, r, depth, key, rawURL, res.Err, xcachePrefix, wantFallback, 0, v, vkey)
				return
			}
			sfVal = res.Val.(*sfResult)
		case <-ctx.Done():
			// This caller's own context expired (REQUEST_TIMEOUT or client
			// disconnect) before the shared fetch completed. Only this caller
			// gives up; the shared fetch is unaffected.
			response.WriteError(w, http.StatusGatewayTimeout,
				h.deps.Cfg.Cache.Control5XX,
				xcachePrefix+", ORI=TIMEOUT",
				key, vkey)
			return
		}
	}

	// The origin answered with video / audio (fork addition): nothing was
	// buffered; every waiter streams it with its own request (and Range).
	if sme, ok := sfVal.originErr.(*streamMediaError); ok {
		if !h.serveStream(w, r, depth, key, rawURL, domain, xcachePrefix, wantFallback, debug, v, vkey, sme.contentType) {
			// The origin stopped serving media between the two requests.
			h.handleOriginError(ctx, w, key, rawURL, errors.New("origin no longer serves media"), xcachePrefix, wantFallback, sfVal.fetchDur, v, vkey)
		}
		return
	}

	// Origin returned an error (4xx/5xx); fetchDur is still valid.
	if sfVal.originErr != nil {
		h.handleFetchError(ctx, w, r, depth, key, rawURL, sfVal.originErr, xcachePrefix, wantFallback, sfVal.fetchDur, v, vkey)
		return
	}

	xcache := xcachePrefix + ", ORI=200"
	now := time.Now()
	response.Write(w, response.Params{
		StatusCode:     http.StatusOK,
		CacheControl:   h.deps.Cfg.Cache.ControlSuccess,
		ContentType:    sfVal.contentType,
		Body:           sfVal.data,
		XCache:         xcache,
		CacheKey:       key,
		Cacheable:      !sfVal.skipCache,
		FetchDur:       sfVal.fetchDur,
		ConvertDur:     sfVal.convertDur,
		LastModified:   now,
		ETag:           weakETag(now, int64(len(sfVal.data))),
		OriginalURL:    rawURL,
		Debug:          debug,
		Variant:        vkey,
		OriginalSize:   sfVal.originSize,
		OriginalFormat: sfVal.originFormat,
	})
}

// sharedFetch runs originFetch on a context detached from any single request
// and writes the result to the caches once.
//
// It is called inside singleflight, so the request that happened to start it
// must not be able to cancel it: if that client disconnected (a browser
// dropping an off-screen image does this all the time), the cancellation would
// fail every other waiter and be counted as an origin failure by the circuit
// breaker, letting anyone open the circuit for a domain with a handful of
// aborted requests. The detached context is bounded by REQUEST_TIMEOUT (the
// HTTP client has its own, shorter FETCH_TIMEOUT) and cancelled on shutdown.
//
// Cache writes happen here rather than in each waiter, so a burst of N waiters
// writes L1/L2 once instead of N times, and a fetch whose callers all left
// still warms the cache.
func (h *ProxyHandler) sharedFetch(key, rawURL string, v variant.Variant, f format.OutputFormat, domain string, debug, noAnim bool) (*sfResult, error) {
	ctx, cancel := context.WithTimeout(h.deps.ShutdownCtx, h.deps.Cfg.Server.RequestTimeout)
	defer cancel()

	res, err := h.originFetch(ctx, key, rawURL, v, f, domain, debug, noAnim)
	if err != nil {
		return nil, err
	}
	// skipCache is set on errors that must not be cached (e.g. bad
	// Content-Type) and for debug requests.
	if res.originErr == nil && !res.skipCache {
		h.asyncL1Put(key, res.data, res.contentType)
		if h.deps.L2.Enabled() {
			h.asyncL2Put(key, res.data, res.contentType)
		}
		h.asyncTrackerSet(key)
	}
	return res, nil
}

// originFetch performs the actual fetch + convert pipeline.
// Called via sharedFetch, so it runs at most once per key per burst.
func (h *ProxyHandler) originFetch(ctx context.Context, key, rawURL string, v variant.Variant, f format.OutputFormat, domain string, debug, noAnim bool) (*sfResult, error) {
	// A plain URL may be a video or audio to stream (fork addition): the
	// fetcher then stops at the response headers instead of buffering it.
	if v == variant.Raw && h.streamer() != nil {
		ctx = fetcher.WithMediaProbe(ctx)
	}

	// Fetch.
	t0 := time.Now()
	result, err := h.deps.Fetcher.Fetch(ctx, rawURL)
	fetchDur := time.Since(t0)
	if err != nil {
		var sm *fetcher.StreamMediaError
		if errors.As(err, &sm) {
			// Success or failure is recorded by serveStream, after the body.
			return &sfResult{fetchDur: fetchDur, skipCache: true, originErr: &streamMediaError{contentType: sm.ContentType}}, nil
		}
		return &sfResult{fetchDur: fetchDur, originErr: h.fetchError(ctx, domain, err)}, nil
	}
	if result.StatusCode < 200 || result.StatusCode >= 300 {
		return &sfResult{fetchDur: fetchDur, originErr: h.originStatusError(ctx, key, rawURL, domain,
			result.StatusCode, result.RetryAfter, result.HasRetryAfter, result.FinalHost)}, nil
	}

	body, err := io.ReadAll(result.Body)
	result.Body.Close()
	if err != nil {
		return &sfResult{fetchDur: fetchDur, originErr: fmt.Errorf("read body: %w", err)}, nil
	}

	h.deps.Circuit.RecordSuccess(ctx, domain) //nolint:errcheck

	// Content-Type check: reject non-image/video/audio responses unless debug.
	//
	// Object storage origins (Backblaze B2, S3) commonly serve media under a
	// generic binary/octet-stream type, so a disallowed header is not decisive
	// on its own: sniff the magic bytes and use the sniffed type instead when
	// the body really is media. A response whose bytes are not media (an HTML
	// error page, JSON, …) still sniffs to "" and is rejected.
	originCT := result.ContentType
	if !isAllowedContentType(originCT) {
		if sniffed := imageinfo.DetectContentType(body); sniffed != "" {
			slog.Debug("origin content-type sniffed", "url", rawURL, "declared", result.ContentType, "sniffed", sniffed)
			originCT = sniffed
		}
	}
	if !debug && !isAllowedContentType(originCT) {
		return &sfResult{
			fetchDur:  fetchDur,
			skipCache: true,
			originErr: &contentTypeError{contentType: result.ContentType},
		}, nil
	}

	// Convert.
	t1 := time.Now()
	var data []byte
	var contentType string
	var originFormat string
	if v.NeedsConversion() {
		conv, err := h.deps.Converter.Convert(ctx, converter.Request{Data: body, Variant: v, Format: f, NoAnimation: noAnim})
		if err != nil && errors.Is(err, converter.ErrUnsupportedInput) && v != variant.Badge {
			// Fork addition: small ICO / BMP (site favicons in URL previews,
			// which Misskey requests with ?preview=1 and no ?fallback) are not
			// decoded by the allowed libvips loaders, but every browser shows
			// them as they are. Serve the original instead of a 502.
			if ct := imageinfo.DetectContentType(body); passthroughTypes[ct] && len(body) <= passthroughMaxSize {
				slog.Debug("unsupported input passed through", "url", rawURL, "content_type", ct, "size", len(body))
				return &sfResult{
					data:        body,
					contentType: ct,
					fetchDur:    fetchDur,
					convertDur:  time.Since(t1),
					skipCache:   debug,
					originSize:  result.Size,
				}, nil
			}
		}
		if err != nil {
			slog.Error("conversion failed", "url", rawURL, "variant", v, "err", err)
			// Preserve the original bytes so that ?fallback can serve them
			// as-is (200) instead of erroring. skipCache is set because the
			// unconverted body must never populate the L1/L2 entry for this
			// (url, variant, format) key.
			ct := originCT
			if ct == "" {
				ct = "application/octet-stream"
			}
			return &sfResult{
				fetchDur:   fetchDur,
				convertDur: time.Since(t1),
				skipCache:  true,
				originErr:  &conversionError{body: body, contentType: ct},
			}, nil
		}
		data = conv.Data
		contentType = conv.ContentType
		originFormat = originCT
	} else {
		data = body
		contentType = originCT
		if contentType == "" {
			contentType = "application/octet-stream"
		}
	}
	convertDur := time.Since(t1)

	return &sfResult{
		data:         data,
		contentType:  contentType,
		fetchDur:     fetchDur,
		convertDur:   convertDur,
		skipCache:    debug,
		originSize:   result.Size,
		originFormat: originFormat,
	}, nil
}

// fetchError classifies an error from the fetcher (no HTTP response) for
// handleFetchError, counting real origin failures in the circuit breaker.
// Shared by originFetch and serveStream.
func (h *ProxyHandler) fetchError(ctx context.Context, domain string, err error) error {
	// The origin redirected to one of our own proxies instead of to the
	// media (fork addition): unwrap it in the handler, with the variant
	// flags of the redirect merged in.
	var pr *fetcher.ProxyRedirectError
	if errors.As(err, &pr) {
		return pr
	}
	if errors.Is(err, fetcher.ErrFileTooLarge) {
		return &fileTooLargeError{}
	}
	// A redirect target or a dialed IP is blacklisted: our policy, not
	// an origin failure, so the circuit breaker does not count it.
	if errors.Is(err, fetcher.ErrDenied) {
		return &deniedError{err: err}
	}
	if !errors.Is(err, fetcher.ErrCachedDNSNotFound) {
		h.deps.Circuit.RecordFailure(ctx, domain) //nolint:errcheck
	}
	return &networkError{err: err, timeout: isTimeoutError(err)}
}

// originStatusError records a non-2xx origin status (negative cache, 429
// window, circuit breaker) and returns the error for handleOriginError.
// Shared by originFetch and serveStream.
func (h *ProxyHandler) originStatusError(ctx context.Context, key, rawURL, domain string, status int, retryAfter time.Duration, hasRetryAfter bool, finalHost string) error {
	if status == http.StatusTooManyRequests {
		// Fork addition: a 429 is remembered only for the per-host duration
		// (Retry-After, capped by RATELIMIT_RETRY_HOSTS / _DEFAULT), not for
		// NEGATIVE_CACHE_TTL_40X, and it does not count toward the circuit
		// breaker. See internal/ratelimit.
		ttl := h.deps.Cfg.RateLimit.Policy().TTL(retryAfter, hasRetryAfter, finalHost, domain)
		h.addNegativeCacheTTL(ctx, key, status, ttl)
		// Open the host-wide window (both the requested host and the one
		// that answered after redirects). It is not extended if already open.
		h.deps.Backoff.Block(ttl, domain, finalHost)
		slog.Info("origin rate limited", "url", rawURL, "host", domain, "final_host", finalHost,
			"retry_after", retryAfter, "has_retry_after", hasRetryAfter, "ttl", ttl)
		return &originError{statusCode: status, retry: ttl}
	}
	h.addNegativeCache(ctx, key, status)
	// Circuit Breaker counts only 5xx (server-side failures).
	// 4xx means content is missing, not that the server is down.
	// Network-level failures (DNS, TCP, TLS, timeout) are counted in fetchError.
	if status >= 500 {
		h.deps.Circuit.RecordFailure(ctx, domain) //nolint:errcheck
	}
	return &originError{statusCode: status}
}

// handleFetchError dispatches a fetch-level error: a redirect to one of our
// own proxies is unwrapped and the request is served again with the inner URL
// (fork addition); everything else goes to handleOriginError.
func (h *ProxyHandler) handleFetchError(ctx context.Context, w http.ResponseWriter, r *http.Request, depth int, key, rawURL string, err error, xcachePrefix string, wantFallback bool, fetchDur time.Duration, v variant.Variant, vkey string) {
	var pr *fetcher.ProxyRedirectError
	if errors.As(err, &pr) {
		h.serveProxyRedirect(w, r, depth, pr)
		return
	}
	h.handleOriginError(ctx, w, key, rawURL, err, xcachePrefix, wantFallback, fetchDur, v, vkey)
}

// serveProxyRedirect serves the request again with the URL that a redirect to
// one of our own proxies pointed at, merging the redirect's variant flags.
// depth bounds the chain; the final URL still goes through the blacklist and
// the SSRF checks like any other origin.
func (h *ProxyHandler) serveProxyRedirect(w http.ResponseWriter, r *http.Request, depth int, pr *fetcher.ProxyRedirectError) {
	limit := h.deps.Cfg.Security.UnwrapMaxDepth
	if limit <= 0 {
		limit = 5
	}
	if depth >= limit {
		slog.Warn("redirect to own proxy nested too deeply", "url", pr.URL, "depth", depth)
		response.WriteError(w, http.StatusForbidden,
			h.deps.Cfg.Cache.ControlDeny,
			"L1=DENY/BAD_REQ",
			"", "raw")
		return
	}
	q := make(url.Values, len(r.URL.Query())+len(pr.Flags))
	for k, vals := range r.URL.Query() {
		q[k] = append([]string(nil), vals...)
	}
	unwrap.MergeVariantFlags(q, pr.Flags)
	q.Set("url", pr.URL)
	r2 := r.Clone(r.Context())
	r2.URL.RawQuery = q.Encode()
	slog.Info("unwrapped redirect to own proxy", "url", pr.URL, "depth", depth+1)
	h.serve(w, r2, depth+1)
}

func (h *ProxyHandler) handleOriginError(ctx context.Context, w http.ResponseWriter, key, rawURL string, err error, xcachePrefix string, wantFallback bool, fetchDur time.Duration, v variant.Variant, vkey string) {
	// Blacklisted redirect target or resolved IP: same response as the
	// up-front blacklist check (step 7), no fallback, not negatively cached
	// (the blacklist can be reloaded at any time).
	if de, ok := err.(*deniedError); ok {
		slog.Warn("origin denied by blacklist", "url", rawURL, "err", de.err)
		response.WriteError(w, http.StatusForbidden,
			h.deps.Cfg.Cache.ControlDeny,
			"L1=DENY/BAD_DOMAIN",
			key, vkey)
		return
	}

	// File too large: 413, no fallback, no cache.
	if _, ok := err.(*fileTooLargeError); ok {
		slog.Warn("origin response too large", "url", rawURL)
		response.Write(w, response.Params{
			StatusCode:   http.StatusRequestEntityTooLarge,
			CacheControl: h.deps.Cfg.Cache.Control4XX,
			XCache:       xcachePrefix + ", ORI=200",
			CacheKey:     key,
			FetchDur:     fetchDur,
			LastModified: time.Now(),
			Variant:      vkey,
		})
		return
	}

	// Network error (timeout, DNS failure, TCP error, etc.).
	if ne, ok := err.(*networkError); ok {
		if errors.Is(ne.err, fetcher.ErrCachedDNSNotFound) {
			slog.Debug("DNS not-found cache hit", "url", rawURL)
		} else {
			slog.Error("origin network error", "url", rawURL, "timeout", ne.timeout, "err", ne.err)
		}
		xcacheNet := xcachePrefix + ", ORI=TIMEOUT"
		if wantFallback && h.deps.Fallback != nil {
			img := h.deps.Fallback.Get(v)
			response.Write(w, response.Params{
				StatusCode:   http.StatusOK,
				// Fork change: a network error is transient, so the fallback
				// image lives as long as a 5xx (upstream: CACHE_CONTROL_FAILOVER).
				CacheControl: h.deps.Cfg.Cache.Control5XX,
				ContentType:  img.ContentType,
				Body:         img.Data,
				XCache:       xcacheNet + ", L1=FALLBACK",
				CacheKey:     key,
				FetchDur:     fetchDur,
				LastModified: time.Now(),
				Variant:      vkey,
			})
			return
		}
		response.Write(w, response.Params{
			StatusCode:   http.StatusBadGateway,
			CacheControl: h.deps.Cfg.Cache.Control5XX,
			XCache:       xcacheNet,
			CacheKey:     key,
			FetchDur:     fetchDur,
			LastModified: time.Now(),
			Variant:      vkey,
		})
		return
	}

	// Conversion failure (e.g. undecodable input). With ?fallback, degrade
	// gracefully by serving the original fetched bytes as-is (200) rather than
	// erroring; without it, return 502. Not cached (skipCache was set upstream).
	if ce, ok := err.(*conversionError); ok {
		if wantFallback {
			slog.Warn("conversion failed; serving original via fallback", "url", rawURL)
			response.Write(w, response.Params{
				StatusCode:   http.StatusOK,
				CacheControl: h.deps.Cfg.Cache.ControlFailover,
				ContentType:  ce.contentType,
				Body:         ce.body,
				XCache:       xcachePrefix + ", ORI=200, L1=FALLBACK",
				CacheKey:     key,
				FetchDur:     fetchDur,
				LastModified: time.Now(),
				Variant:      vkey,
			})
			return
		}
		slog.Error("conversion failed", "url", rawURL)
		response.Write(w, response.Params{
			StatusCode:   http.StatusBadGateway,
			CacheControl: h.deps.Cfg.Cache.Control5XX,
			XCache:       xcachePrefix + ", ORI=200, ORI=ERR",
			CacheKey:     key,
			FetchDur:     fetchDur,
			LastModified: time.Now(),
			Variant:      vkey,
		})
		return
	}

	xcache := xcachePrefix + ", ORI=ERR"

	// Content-Type rejection: 422 Unprocessable Entity, no fallback.
	// Note: this branch is only reached when debug=false (debug skips the Content-Type check).
	if cte, ok := err.(*contentTypeError); ok {
		slog.Warn("disallowed content-type from origin", "url", rawURL, "content_type", cte.contentType)
		response.Write(w, response.Params{
			StatusCode:   http.StatusUnprocessableEntity,
			CacheControl: h.deps.Cfg.Cache.ControlDeny,
			XCache:       xcachePrefix + ", ORI=200, L1=DENY/BAD_CONTENT",
			CacheKey:     key,
			FetchDur:     fetchDur,
			LastModified: time.Now(),
			Variant:      vkey,
		})
		return
	}

	var oe *originError
	if isOriginError(err, &oe) {
		cc, httpStatus := h.originErrorCacheControl(oe.statusCode, oe.retry)
		if wantFallback && h.deps.Fallback != nil {
			img := h.deps.Fallback.Get(v)
			response.Write(w, response.Params{
				StatusCode:   http.StatusOK,
				CacheControl: h.fallbackCacheControl(oe.statusCode, oe.retry),
				ContentType:  img.ContentType,
				Body:         img.Data,
				XCache:       xcache + ", L1=FALLBACK",
				CacheKey:     key,
				FetchDur:     fetchDur,
				LastModified: time.Now(),
				Variant:      vkey,
			})
			return
		}
		setRetryAfter(w, httpStatus, oe.retry)
		response.Write(w, response.Params{
			StatusCode:   httpStatus,
			CacheControl: cc,
			XCache:       xcache,
			CacheKey:     key,
			FetchDur:     fetchDur,
			LastModified: time.Now(),
			Variant:      vkey,
		})
		return
	}

	slog.Error("origin fetch failed", "url", rawURL, "err", err)
	response.Write(w, response.Params{
		StatusCode:   http.StatusBadGateway,
		CacheControl: h.deps.Cfg.Cache.Control5XX,
		XCache:       xcache,
		CacheKey:     key,
		FetchDur:     fetchDur,
		LastModified: time.Now(),
		Variant:      vkey,
	})
}

func (h *ProxyHandler) addNegativeCache(ctx context.Context, key string, status int) {
	ttl := h.deps.Cfg.Security.NegativeCache.TTL5XX
	if status >= 400 && status < 500 {
		ttl = h.deps.Cfg.Security.NegativeCache.TTL40X
	}
	h.addNegativeCacheTTL(ctx, key, status, ttl)
}

func (h *ProxyHandler) addNegativeCacheTTL(ctx context.Context, key string, status int, ttl time.Duration) {
	entry := store.NegativeEntry{
		Status:   status,
		ExpireAt: time.Now().Add(ttl),
	}
	if err := h.deps.NegCache.Set(ctx, key, entry); err != nil {
		slog.Error("negative cache set failed", "key", key, "err", err)
	} else {
		slog.Info("negative cache added", "key", key, "status", status, "ttl", ttl)
	}
}

// asyncWriteCtx returns a context for async write operations: it inherits
// ShutdownCtx (so writes are cancelled on shutdown) and adds a timeout so a
// slow L1/L2/Tracker never blocks the WaitGroup indefinitely.
func (h *ProxyHandler) asyncWriteCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(h.deps.ShutdownCtx, h.deps.Cfg.Cache.AsyncWriteTimeout)
}

func (h *ProxyHandler) asyncL1Put(key string, data []byte, contentType string) {
	h.deps.WG.Add(1)
	go func() {
		defer h.deps.WG.Done()
		ctx, cancel := h.asyncWriteCtx()
		defer cancel()
		// L1.Put is a synchronous disk write and does not accept a context,
		// so AsyncWriteTimeout cannot interrupt it mid-write. The timeout is
		// still meaningful at the server level: server.go's WaitGroup wait is
		// bounded by shutdownTimeout, so a hung L1 write will not block the
		// process indefinitely at shutdown.
		_ = ctx
		if err := h.deps.L1.Put(key, data, contentType); err != nil {
			slog.Error("l1 write failed", "key", key, "err", err)
		}
	}()
}

func (h *ProxyHandler) asyncL2Put(key string, data []byte, contentType string) {
	h.deps.WG.Add(1)
	go func() {
		defer h.deps.WG.Done()
		ctx, cancel := h.asyncWriteCtx()
		defer cancel()
		if err := h.deps.L2.Put(ctx, key, readerFrom(data), contentType, int64(len(data))); err != nil {
			slog.Warn("l2 write failed", "key", key, "err", err)
		}
	}()
}

func (h *ProxyHandler) asyncTrackerSet(key string) {
	h.deps.WG.Add(1)
	go func() {
		defer h.deps.WG.Done()
		ctx, cancel := h.asyncWriteCtx()
		defer cancel()
		if err := h.deps.Tracker.Set(ctx, key, time.Now()); err != nil {
			slog.Error("tracker set failed", "key", key, "err", err)
		}
	}()
}

// passthroughTypes are formats the converter does not accept but browsers
// display as they are; small ones are served unconverted (fork addition).
var passthroughTypes = map[string]bool{
	"image/x-icon":             true,
	"image/vnd.microsoft.icon": true,
	"image/bmp":                true,
}

// passthroughMaxSize bounds the unconverted passthrough above.
const passthroughMaxSize = 1 << 20 // 1 MiB

// originError wraps a non-2xx HTTP status from the origin.
type originError struct {
	statusCode int
	// retry is how long a 429 is remembered (see internal/ratelimit); 0 otherwise.
	retry time.Duration
}

// deniedError is returned when the fetcher refused a blacklisted redirect
// target or IP (fetcher.ErrDenied).
type deniedError struct {
	err error
}

func (e *deniedError) Error() string { return e.err.Error() }

// fileTooLargeError is returned when the origin response exceeds MAX_FILE_SIZE.
type fileTooLargeError struct{}

func (e *fileTooLargeError) Error() string { return "file too large" }

// networkError wraps a fetch-level error (timeout, DNS, TCP, TLS).
type networkError struct {
	err     error
	timeout bool
}

func (e *networkError) Error() string { return e.err.Error() }

// isTimeoutError returns true for context deadline exceeded or HTTP client timeout.
func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Timeout()
	}
	// The streaming fetcher's own deadlines (fork addition).
	var te interface{ Timeout() bool }
	if errors.As(err, &te) {
		return te.Timeout()
	}
	return false
}

// conversionError is returned when image conversion fails (e.g. undecodable
// input). It carries the original fetched bytes so that a request with
// ?fallback can serve them unchanged with a 200 response.
type conversionError struct {
	body        []byte
	contentType string
}

func (e *conversionError) Error() string { return "conversion failed" }

// contentTypeError is returned when the origin responds with a disallowed Content-Type.
type contentTypeError struct {
	contentType string
}

func (e *contentTypeError) Error() string {
	return fmt.Sprintf("disallowed content-type: %s", e.contentType)
}

// isAllowedContentType returns true for image/*, video/*, and audio/* MIME types.
func isAllowedContentType(ct string) bool {
	for _, prefix := range []string{"image/", "video/", "audio/"} {
		if len(ct) >= len(prefix) && ct[:len(prefix)] == prefix {
			return true
		}
	}
	return false
}

func (e *originError) Error() string {
	return fmt.Sprintf("origin returned %d", e.statusCode)
}

func isOriginError(err error, out **originError) bool {
	if oe, ok := err.(*originError); ok {
		*out = oe
		return true
	}
	return false
}

// errorCacheControl returns the appropriate Cache-Control and HTTP status for
// a given origin error status code.
// 410 Gone gets long-TTL immutable (resource is permanently gone).
// Other 4xx get short TTL. 5xx get very short TTL + must-revalidate, mapped to 502.
func errorCacheControl(cfg *config.Config, originStatus int) (cacheControl string, httpStatus int) {
	switch {
	case originStatus == http.StatusGone: // 410
		return cfg.Cache.ControlSuccess, http.StatusGone
	case originStatus >= 500:
		return cfg.Cache.Control5XX, http.StatusBadGateway
	default: // other 4xx
		return cfg.Cache.Control4XX, originStatus
	}
}

// originErrorCacheControl is errorCacheControl plus the fork's 429 handling:
// a 429 is passed through with max-age set to retry (the time this Pod will
// keep answering it from the negative cache).
func (h *ProxyHandler) originErrorCacheControl(originStatus int, retry time.Duration) (string, int) {
	if originStatus == http.StatusTooManyRequests {
		return ratelimit.MaxAge(retry), http.StatusTooManyRequests
	}
	return errorCacheControl(h.deps.Cfg, originStatus)
}

// fallbackCacheControl is the Cache-Control of a fallback image served for an
// origin error (fork change: upstream used CACHE_CONTROL_FAILOVER for every
// error). A transient error must not pin the dummy image at the edge:
//   - 429: the remembered duration (retry)
//   - 5xx: CACHE_CONTROL_5XXERROR
//   - other 4xx: CACHE_CONTROL_FAILOVER
func (h *ProxyHandler) fallbackCacheControl(originStatus int, retry time.Duration) string {
	switch {
	case originStatus == http.StatusTooManyRequests:
		return ratelimit.MaxAge(retry)
	case originStatus >= 500:
		return h.deps.Cfg.Cache.Control5XX
	default:
		return h.deps.Cfg.Cache.ControlFailover
	}
}

// setRetryAfter adds Retry-After (whole seconds, at least 1) to 429 and 503
// responses so that clients that honour it wait as long as this proxy does.
func setRetryAfter(w http.ResponseWriter, status int, d time.Duration) {
	if status != http.StatusTooManyRequests && status != http.StatusServiceUnavailable {
		return
	}
	w.Header().Set("Retry-After", strconv.Itoa(ratelimit.Seconds(d)))
}

func negativeCacheXCache(status int) string {
	if status >= 500 {
		return "L1=HIT/NEGATIVE5XX"
	}
	return "L1=HIT/NEGATIVE4XX"
}

type bytesReader struct{ data []byte; pos int }
func readerFrom(data []byte) io.Reader { return &bytesReader{data: data} }

// weakETag generates a weak ETag value (without the W/"..." wrapper) from
// the file mtime and size. Matches the format used by nginx's FileETag directive.
func weakETag(t time.Time, size int64) string {
	return fmt.Sprintf("%d-%d", t.Unix(), size)
}

// checkETagMatch returns true when the client's If-None-Match value matches
// the given weak ETag, meaning the content has not changed and a 304 should
// be returned.
//
// Implements RFC 9110 §13.1.2 / RFC 7232 §3.2:
//   - "*" wildcard always matches.
//   - The header may contain a comma-separated list of ETags; any match is
//     sufficient.
//   - Each list entry may be a strong ETag ("value") or a weak ETag (W/"value").
//     Comparison is performed using the weak comparison algorithm (§8.8.3.2):
//     two ETags are equal when their opaque tag values are identical, regardless
//     of the weak prefix.
//   - The server-side etag parameter is the raw opaque value (no quotes, no W/).
func checkETagMatch(r *http.Request, etag string) bool {
	inm := r.Header.Get("If-None-Match")
	if inm == "" {
		return false
	}
	// Wildcard matches any entity (RFC 9110 §13.1.2).
	if strings.TrimSpace(inm) == "*" {
		return true
	}
	// Parse comma-separated list and compare using weak comparison.
	for _, token := range strings.Split(inm, ",") {
		token = strings.TrimSpace(token)
		// Strip optional weak indicator.
		token = strings.TrimPrefix(token, "W/")
		// Strip surrounding quotes; skip malformed tokens.
		if len(token) < 2 || token[0] != '"' || token[len(token)-1] != '"' {
			continue
		}
		if token[1:len(token)-1] == etag {
			return true
		}
	}
	return false
}

// checkNotModified returns true when the client's If-Modified-Since value is
// >= lastModified, meaning the cached content has not changed since the client
// last fetched it and a 304 Not Modified response should be returned.
// HTTP dates have second precision, so lastModified is truncated before comparison.
func checkNotModified(r *http.Request, lastModified time.Time) bool {
	ims := r.Header.Get("If-Modified-Since")
	if ims == "" {
		return false
	}
	t, err := http.ParseTime(ims)
	if err != nil {
		return false
	}
	return !lastModified.Truncate(time.Second).After(t)
}
func (r *bytesReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) { return 0, io.EOF }
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}
