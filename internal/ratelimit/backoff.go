package ratelimit

import (
	"sync"
	"time"
)

// HostBackoff remembers hosts that answered 429 (fork addition).
//
// From the first 429 of a host until the window ends, the proxy does not send
// that host any request: every cache miss for the host is answered at once with
// 429 (or the fallback image), with max-age set to the time left, so the CDN
// edge and the browsers ask again right when the window ends. Cached responses
// (L1/L2) are still served.
//
// The window is not extended by 429s that arrive while it is open (requests
// that were already in flight): it ends at the first 429 plus its duration.
type HostBackoff struct {
	mu    sync.Mutex
	until map[string]time.Time
	now   func() time.Time
}

// NewHostBackoff returns an empty HostBackoff.
func NewHostBackoff() *HostBackoff {
	return &HostBackoff{until: make(map[string]time.Time), now: time.Now}
}

// Block opens a window of d for each host that is not already in one.
// Empty hosts are ignored.
func (b *HostBackoff) Block(d time.Duration, hosts ...string) {
	if b == nil || d <= 0 {
		return
	}
	now := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, h := range hosts {
		h = normalizeHost(h)
		if h == "" {
			continue
		}
		if u, ok := b.until[h]; ok && u.After(now) {
			continue
		}
		b.until[h] = now.Add(d)
	}
}

// Remaining returns how long host stays in its window (0 if it is not in one).
func (b *HostBackoff) Remaining(host string) time.Duration {
	if b == nil {
		return 0
	}
	host = normalizeHost(host)
	now := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()
	u, ok := b.until[host]
	if !ok {
		return 0
	}
	if d := u.Sub(now); d > 0 {
		return d
	}
	delete(b.until, host)
	return 0
}

// GC removes ended windows and returns how many were removed.
func (b *HostBackoff) GC() int {
	if b == nil {
		return 0
	}
	now := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for h, u := range b.until {
		if !u.After(now) {
			delete(b.until, h)
			n++
		}
	}
	return n
}

// Snapshot returns the hosts in a window and when each window ends.
func (b *HostBackoff) Snapshot() map[string]time.Time {
	out := map[string]time.Time{}
	if b == nil {
		return out
	}
	now := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()
	for h, u := range b.until {
		if u.After(now) {
			out[h] = u
		}
	}
	return out
}
