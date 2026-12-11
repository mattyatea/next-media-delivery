package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestUntimed(t *testing.T) {
	var timed, untimed context.Context
	h := Timeout(10 * time.Millisecond)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		timed = r.Context()
		untimed = Untimed(r.Context())
		<-timed.Done()
	}))
	parent, cancel := context.WithCancel(context.Background())
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil).WithContext(parent))

	if timed.Err() == nil {
		t.Fatal("request context has no deadline")
	}
	if untimed.Err() != nil {
		t.Errorf("Untimed context ended with the timeout: %v", untimed.Err())
	}
	cancel()
	if untimed.Err() == nil {
		t.Error("Untimed context did not end with the client")
	}

	bg := context.Background()
	if Untimed(bg) != bg {
		t.Error("Untimed without Timeout should return its argument")
	}
}
