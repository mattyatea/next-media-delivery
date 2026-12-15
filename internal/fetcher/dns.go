package fetcher

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"time"
)

// ErrCachedDNSNotFound is a local cache hit, not a new circuit breaker failure.
var ErrCachedDNSNotFound = errors.New("cached DNS lookup failure: no such host")

const (
	dnsNotFoundTTL = 60 * time.Second
	maxDNSHosts    = 1024
)

type dialFunc func(context.Context, string, string) (net.Conn, error)

// Cache at dial time so redirects use the actual target and both media paths
// retain the transport's connection reuse and IP checks (fork addition).
func cacheDNSNotFound(dial dialFunc, now func() time.Time) dialFunc {
	var mu sync.Mutex
	until := make(map[string]time.Time)
	var fifo [maxDNSHosts]string
	next := 0

	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(address)
		if err != nil || host == "" || len(host) > 254 || net.ParseIP(host) != nil {
			return dial(ctx, network, address)
		}
		// Keep a trailing dot: absolute and search-relative lookups can differ.
		host = strings.ToLower(host)
		mu.Lock()
		hit := until[host].After(now())
		mu.Unlock()
		if hit {
			return nil, ErrCachedDNSNotFound
		}

		conn, err := dial(ctx, network, address)
		var dns *net.DNSError
		if !errors.As(err, &dns) || !dns.IsNotFound || dns.Timeout() || dns.Temporary() ||
			!strings.EqualFold(dns.Name, host) || ctx.Err() != nil {
			return conn, err
		}

		mu.Lock()
		defer mu.Unlock()
		t := now()
		if until[host].After(t) {
			return conn, err // another in-flight lookup already started the window
		}
		if _, exists := until[host]; !exists {
			delete(until, fifo[next])
			fifo[next] = host
			next = (next + 1) % maxDNSHosts
		}
		until[host] = t.Add(dnsNotFoundTTL)
		return conn, err
	}
}
