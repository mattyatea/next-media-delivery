// Package unwrap removes our own proxies from a requested URL (fork addition).
//
// Misskey stores some media URLs already proxied by the instance, e.g. a
// remote user's avatar as https://tenant.example/proxy/avatar.webp?url=<orig>&avatar=1,
// and the client wraps such a URL again when it needs another variant:
// https://proxy.example/proxy/static.webp?url=<that URL>&static=1.
// The tenant's /proxy/ answers with a redirect back to the shared proxy, which
// the proxy refuses (it must not fetch itself), so the image breaks.
//
// Unwrap takes the innermost url and merges the variant flags of every level,
// so the proxy fetches the original image directly with the combined variant
// (here avatar + static = a still avatar). The result shares its cache entry
// with a direct request for the same image and variant.
package unwrap

import (
	"errors"
	"net/url"
	"strings"
)

// ErrTooDeep is returned when the URL is nested deeper than the limit.
var ErrTooDeep = errors.New("unwrap: proxy URL nested too deeply")

// variantFlags are the query parameters that select the variant. They are
// merged from every level; the handler's usual priority then applies.
var variantFlags = []string{"emoji", "avatar", "preview", "badge", "static", "ogp"}

// MergeVariantFlags copies the variant flags present in src into dst when dst
// does not set them already, so the outer request's flags win. It returns dst.
func MergeVariantFlags(dst, src url.Values) url.Values {
	for _, f := range variantFlags {
		if _, ok := src[f]; !ok {
			continue
		}
		if _, already := dst[f]; already {
			continue
		}
		dst.Set(f, src.Get(f))
	}
	return dst
}

// Unwrapper knows which hosts are our proxies.
type Unwrapper struct {
	// self are the shared proxy's own host names: any path with ?url= is a
	// proxy URL.
	self []string
	// tenants are the Misskey servers whose /proxy/ redirects to the shared
	// proxy: only paths under /proxy/ are proxy URLs. A host also matches its
	// subdomains (like the blacklist).
	tenants  []string
	maxDepth int
}

// New returns an Unwrapper. maxDepth <= 0 means 5.
func New(self, tenants []string, maxDepth int) *Unwrapper {
	if maxDepth <= 0 {
		maxDepth = 5
	}
	return &Unwrapper{self: normalize(self), tenants: normalize(tenants), maxDepth: maxDepth}
}

func normalize(hosts []string) []string {
	var out []string
	for _, h := range hosts {
		h = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
		if h != "" {
			out = append(out, h)
		}
	}
	return out
}

func matches(host string, list []string) bool {
	for _, h := range list {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

// isProxyURL reports whether u is a request to one of our proxies.
func (w *Unwrapper) isProxyURL(u *url.URL) bool {
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if matches(host, w.self) {
		return true
	}
	return matches(host, w.tenants) && strings.HasPrefix(u.EscapedPath(), "/proxy/")
}

// Match returns the query of u when u is a request to one of our proxies and
// carries an inner url. The fetcher uses it on redirect targets (fork
// addition): a redirect to the shared proxy or a tenant's /proxy/ is unwrapped
// instead of followed, so it is not mistaken for a forbidden origin.
func (w *Unwrapper) Match(u *url.URL) (url.Values, bool) {
	if w == nil || !w.isProxyURL(u) {
		return nil, false
	}
	q := u.Query()
	if q.Get("url") == "" {
		return nil, false
	}
	return q, true
}

// Unwrap returns q with url replaced by the innermost non-proxy URL and the
// variant flags of every level merged in. depth is the number of levels
// removed (0 = q is returned unchanged).
func (w *Unwrapper) Unwrap(q url.Values) (out url.Values, depth int, err error) {
	if w == nil {
		return q, 0, nil
	}
	raw := q.Get("url")
	var merged url.Values
	for {
		u, perr := url.Parse(raw)
		if perr != nil || !w.isProxyURL(u) {
			break
		}
		inner := u.Query()
		next := inner.Get("url")
		if next == "" {
			break
		}
		if depth == w.maxDepth {
			return q, depth, ErrTooDeep
		}
		if merged == nil {
			merged = cloneValues(q)
		}
		MergeVariantFlags(merged, inner)
		raw = next
		depth++
	}
	if depth == 0 {
		return q, 0, nil
	}
	merged.Set("url", raw)
	return merged, depth, nil
}

func cloneValues(q url.Values) url.Values {
	out := make(url.Values, len(q))
	for k, v := range q {
		out[k] = append([]string(nil), v...)
	}
	return out
}
