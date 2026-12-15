package fetcher

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func missingHost(_ context.Context, network, address string) (net.Conn, error) {
	host, _, _ := net.SplitHostPort(address)
	return nil, &net.OpError{Op: "dial", Net: network, Err: &net.DNSError{
		Name: host, Err: "no such host", IsNotFound: true,
	}}
}

func TestDNSNotFoundWindow(t *testing.T) {
	now := time.Now()
	dial := cacheDNSNotFound(missingHost, func() time.Time { return now })
	check := func(addr string, cached bool) {
		t.Helper()
		_, err := dial(t.Context(), "tcp", addr)
		if err == nil || errors.Is(err, ErrCachedDNSNotFound) != cached {
			t.Fatalf("%s: err = %v, want cached = %v", addr, err, cached)
		}
	}
	check("Missing.example:80", false)
	now = now.Add(59 * time.Second)
	check("missing.example:443", true)
	check("missing.example.:443", false)
	check("other.example:80", false)
	now = now.Add(time.Second)
	check("missing.example:443", false)
	check("other.example:80", true)
	for i := range maxDNSHosts {
		check(fmt.Sprintf("host%d.example:80", i), false)
	}
	check("missing.example:443", false)
	check("host1.example:80", true)
}

func TestDNSNotFoundIgnoresOtherErrors(t *testing.T) {
	for _, failure := range []error{
		&net.DNSError{Name: "a.example", IsTemporary: true, IsNotFound: true},
		&net.DNSError{Name: "a.example", IsTimeout: true, IsNotFound: true},
		&net.DNSError{Name: "a.example", Err: "server misbehaving"},
		&net.DNSError{Name: "b.example", IsNotFound: true},
		errors.New("no such host"), context.Canceled, context.DeadlineExceeded, ErrDenied,
	} {
		dial := cacheDNSNotFound(func(context.Context, string, string) (net.Conn, error) {
			return nil, failure
		}, time.Now)
		for range 2 {
			if _, err := dial(t.Context(), "tcp", "a.example:80"); err != failure {
				t.Fatalf("got %v, want %v", err, failure)
			}
		}
	}
}

func TestDNSNotFoundRedirectAndStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "http://missing.example/a", http.StatusFound)
		}
	}))
	defer srv.Close()
	f := newLoopbackFetcher("")
	tr := f.client.Transport.(*ssrfTransport).base
	realDial := tr.DialContext
	var lookups atomic.Int32
	tr.DialContext = cacheDNSNotFound(func(ctx context.Context, network, address string) (net.Conn, error) {
		if address == "missing.example:80" {
			lookups.Add(1)
			return missingHost(ctx, network, address)
		}
		return realDial(ctx, network, address)
	}, time.Now)
	var dns *net.DNSError
	if _, err := f.Fetch(t.Context(), srv.URL+"/redirect"); !errors.As(err, &dns) {
		t.Fatalf("redirect: %v", err)
	}
	if _, err := f.Open(t.Context(), "http://missing.example/b", nil); !errors.Is(err, ErrCachedDNSNotFound) || lookups.Load() != 1 {
		t.Fatalf("stream: %v, lookups = %d", err, lookups.Load())
	}
	if _, err := f.Fetch(t.Context(), srv.URL+"/ok"); err != nil {
		t.Fatalf("redirect source: %v", err)
	}
}
