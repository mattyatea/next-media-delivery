package middleware

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRecoveryOmitsRequestAndPanicValue(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	h := Recovery(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("private-value")
	}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/private-path?url=private-origin", nil))
	if w.Code != 500 || strings.Contains(w.Body.String(), "private-") {
		t.Fatalf("unexpected recovery response: %d", w.Code)
	}
	if strings.Contains(buf.String(), "private-") || !strings.Contains(buf.String(), `"panic_type":"string"`) {
		t.Fatal("expected only the panic type in the log")
	}
}

func TestRecoveryPreservesStreamAbort(t *testing.T) {
	defer func() {
		if v := recover(); v != http.ErrAbortHandler {
			t.Fatalf("got %v, want http.ErrAbortHandler", v)
		}
	}()
	h := Recovery(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
}
