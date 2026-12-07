package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/highemerly/media-delivery/internal/ratelimit"
	"github.com/highemerly/media-delivery/internal/store"
)

// contextWithCancel returns a context and cancel function for background
// goroutines. The caller must call cancel() after srv.Run() returns so that
// all background goroutines exit cleanly before the process terminates.
func contextWithCancel() (context.Context, context.CancelFunc) {
	return context.WithCancel(context.Background())
}

func runNegCacheGC(ctx context.Context, negCache store.NegativeCache) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			removed, err := negCache.GC(ctx)
			if err != nil {
				slog.Error("negative cache gc error", "err", err)
				continue
			}
			if removed > 0 {
				slog.Info("negative cache gc", "removed", removed)
			}
		}
	}
}

func runCircuitBreakerGC(ctx context.Context, cb store.CircuitBreaker) {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			removed, err := cb.GC(ctx)
			if err != nil {
				slog.Error("circuit breaker gc error", "err", err)
				continue
			}
			if removed > 0 {
				slog.Info("circuit breaker gc", "removed", removed)
			}
		}
	}
}

// runBackoffGC drops ended 429 windows (fork addition).
func runBackoffGC(ctx context.Context, b *ratelimit.HostBackoff) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.GC()
		}
	}
}
