package middleware

import (
	"fmt"
	"log/slog"
	"net/http"
)

// Recovery wraps h with a deferred panic recovery.
// On panic it logs the error and returns 500, preventing the process from crashing
// (particularly important for libvips panics).
func Recovery(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				// http.ErrAbortHandler aborts a response that is already
				// being sent (a streamed video whose origin failed midway,
				// fork addition); net/http closes the connection quietly.
				if rec == http.ErrAbortHandler { //nolint:errorlint
					panic(rec)
				}
				// Panic values may include the requested URL or a response body.
				slog.Error("panic recovered", "panic_type", fmt.Sprintf("%T", rec))
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			}
		}()
		h.ServeHTTP(w, r)
	})
}
