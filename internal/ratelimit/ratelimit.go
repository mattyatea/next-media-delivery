// Package ratelimit decides how long a 429 Too Many Requests from an origin
// is remembered before the proxy asks that origin again (fork addition).
//
// One duration is used everywhere a 429 can linger: the error response's
// Cache-Control max-age (so the CDN edge drops it at the same time), the
// negative cache TTL and the Cache-Control of the fallback image. A 429 does
// not count toward the circuit breaker.
//
// The duration for a host is its rule (RATELIMIT_RETRY_HOSTS) or, without a
// rule, RATELIMIT_RETRY_DEFAULT. When the origin sends Retry-After, the
// shorter of Retry-After and that duration is used: Retry-After is honoured,
// and the configured value works as an upper bound. The result is never
// shorter than one second.
package ratelimit

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// MinRetry is the lower bound of the remembered duration. A max-age of 0 would
// let every request through to the origin that just answered 429.
const MinRetry = time.Second

// Rule is one RATELIMIT_RETRY_HOSTS entry.
type Rule struct {
	// Pattern is the host as written, lower-cased, without a trailing dot.
	// "example.com" matches example.com and every subdomain;
	// "*.example.com" matches subdomains only.
	Pattern string
	Retry   time.Duration
}

// Policy holds the default duration and the per-host rules.
type Policy struct {
	Default time.Duration
	Rules   []Rule
}

// ParseRules parses "host=duration,host=duration" (RATELIMIT_RETRY_HOSTS).
// Durations use Go syntax ("60s", "2m") or plain seconds ("60").
func ParseRules(s string) ([]Rule, error) {
	var rules []Rule
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		host, dur, ok := strings.Cut(part, "=")
		if !ok {
			return nil, fmt.Errorf("ratelimit: %q: want host=duration", part)
		}
		host = normalizeHost(host)
		if host == "" || host == "*" || host == "*." {
			return nil, fmt.Errorf("ratelimit: %q: empty host (use RATELIMIT_RETRY_DEFAULT for every host)", part)
		}
		if strings.Contains(strings.TrimPrefix(host, "*."), "*") {
			return nil, fmt.Errorf("ratelimit: %q: only a leading \"*.\" is supported", part)
		}
		d, err := parseDuration(strings.TrimSpace(dur))
		if err != nil {
			return nil, fmt.Errorf("ratelimit: %q: %w", part, err)
		}
		rules = append(rules, Rule{Pattern: host, Retry: d})
	}
	return rules, nil
}

func parseDuration(s string) (time.Duration, error) {
	if n, err := strconv.Atoi(s); err == nil {
		if n <= 0 {
			return 0, fmt.Errorf("duration must be positive")
		}
		return time.Duration(n) * time.Second, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	if d <= 0 {
		return 0, fmt.Errorf("duration must be positive")
	}
	return d, nil
}

func normalizeHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
}

// Lookup returns the configured duration for the first host that has a rule,
// or the default. Among the rules matching one host, the longest (most
// specific) pattern wins; for the same suffix, matching the host itself beats
// matching it as a subdomain.
func (p Policy) Lookup(hosts ...string) time.Duration {
	for _, h := range hosts {
		if d, ok := p.match(normalizeHost(h)); ok {
			return d
		}
	}
	return p.Default
}

func (p Policy) match(host string) (time.Duration, bool) {
	if host == "" {
		return 0, false
	}
	best, bestLen := time.Duration(0), -1
	for _, r := range p.Rules {
		var ok bool
		var specificity int
		if suffix, wildcard := strings.CutPrefix(r.Pattern, "*."); wildcard {
			ok = strings.HasSuffix(host, "."+suffix)
			specificity = len(suffix) * 2
		} else {
			if host == r.Pattern {
				ok = true
				specificity = len(r.Pattern)*2 + 1
			} else if strings.HasSuffix(host, "."+r.Pattern) {
				ok = true
				specificity = len(r.Pattern) * 2
			}
		}
		if ok && specificity > bestLen {
			best, bestLen = r.Retry, specificity
		}
	}
	return best, bestLen >= 0
}

// TTL returns how long a 429 is remembered. hosts are tried in order for a
// rule (the host that answered 429 after redirects first, then the requested
// one). retryAfter is the parsed Retry-After header; hasRetryAfter is false
// when the origin sent none or an unparsable one.
func (p Policy) TTL(retryAfter time.Duration, hasRetryAfter bool, hosts ...string) time.Duration {
	limit := p.Lookup(hosts...)
	ttl := limit
	if hasRetryAfter && retryAfter < limit {
		ttl = retryAfter
	}
	if ttl < MinRetry {
		ttl = MinRetry
	}
	return ttl
}

// ParseRetryAfter parses a Retry-After header value: delta-seconds or an
// HTTP-date (RFC 9110 §10.2.3). A date in the past yields 0.
func ParseRetryAfter(v string, now time.Time) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		if n < 0 {
			return 0, false
		}
		// Cap before converting so a huge value cannot overflow.
		if n > int64((365 * 24 * time.Hour).Seconds()) {
			n = int64((365 * 24 * time.Hour).Seconds())
		}
		return time.Duration(n) * time.Second, true
	}
	t, err := http.ParseTime(v)
	if err != nil {
		return 0, false
	}
	d := t.Sub(now)
	if d < 0 {
		d = 0
	}
	return d, true
}

// MaxAge formats d as a Cache-Control value, rounding up to whole seconds.
func MaxAge(d time.Duration) string {
	return "max-age=" + strconv.Itoa(Seconds(d))
}

// Seconds rounds d up to whole seconds, at least 1.
func Seconds(d time.Duration) int {
	s := int((d + time.Second - 1) / time.Second)
	if s < 1 {
		s = 1
	}
	return s
}
