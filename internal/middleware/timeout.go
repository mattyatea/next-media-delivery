package middleware

import (
	"context"
	"net/http"
	"time"
)

type untimedKey struct{}

// Timeout wraps each request with a context deadline of d.
//
// The context from before the deadline stays reachable through Untimed (fork
// addition): a streamed video outlives REQUEST_TIMEOUT, but must still stop
// when the client goes away.
func Timeout(d time.Duration) func(http.Handler) http.Handler {
	return func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := context.WithValue(r.Context(), untimedKey{}, r.Context())
			ctx, cancel := context.WithTimeout(ctx, d)
			defer cancel()
			h.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// Untimed returns the request context as it was before Timeout added its
// deadline: it is cancelled when the client disconnects, but not by
// REQUEST_TIMEOUT. Without Timeout in the chain it returns ctx.
func Untimed(ctx context.Context) context.Context {
	if base, ok := ctx.Value(untimedKey{}).(context.Context); ok {
		return base
	}
	return ctx
}
