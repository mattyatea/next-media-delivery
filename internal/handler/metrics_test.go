package handler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/highemerly/media-delivery/internal/converter"
)

func assertStageCounts(t *testing.T, h *ProxyHandler, want map[string]int) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.Metrics(rec, httptest.NewRequest("GET", "/metrics", nil))
	text := rec.Body.String()
	if strings.Count(text, "# TYPE nmd_stage_duration_seconds histogram\n") != 1 ||
		strings.Count(text, "\nnmd_stage_duration_seconds_") != 10*len(want) {
		t.Fatalf("unexpected metric set:\n%s", text)
	}
	for stage, n := range want {
		if !strings.Contains(text, fmt.Sprintf("nmd_stage_duration_seconds_count{stage=%q} %d\n", stage, n)) ||
			!strings.Contains(text, fmt.Sprintf("nmd_stage_duration_seconds_bucket{stage=%q,le=\"+Inf\"} %d\n", stage, n)) {
			t.Errorf("want %s=%d, got:\n%s", stage, n, text)
		}
	}
	if strings.Contains(text, "example") || strings.Contains(text, "://") {
		t.Fatal("unexpected request data in metrics")
	}
}

func TestStageDurations(t *testing.T) {
	data, err := os.ReadFile("../../assets/test-small.png")
	if err != nil {
		t.Fatal(err)
	}
	fh := newForkHandler(t, &bodyFetcher{body: data, ct: "image/png"}, "")
	fh.h.deps.Converter = converter.New(converter.Config{Concurrency: 1, WebPQuality: 80, MaxPixels: 1 << 20})
	assertStageCounts(t, fh.h, map[string]int{"fetch": 0, "l2_read": 0, "convert_wait": 0, "convert": 0})
	for _, flags := range []string{"preview=1", "preview=1", ""} {
		rec := fh.get("https://media.example/file.png", flags)
		if rec.Code != http.StatusOK {
			t.Fatal(rec.Code)
		}
		fh.h.deps.WG.Wait()
	}
	// The second preview is an L1 hit, and raw delivery skips conversion.
	assertStageCounts(t, fh.h, map[string]int{"fetch": 2, "l2_read": 0, "convert_wait": 1, "convert": 1})
	rec := httptest.NewRecorder()
	fh.h.Metrics(rec, httptest.NewRequest("GET", "/metrics", nil))
	text := rec.Body.String()
	if strings.Count(text, "\nnmd_conversions_total{") != 7 ||
		strings.Count(text, "\nnmd_conversion_seconds_total{") != 7 ||
		!strings.Contains(text, "nmd_conversions_total{variant=\"preview\"} 1\n") ||
		!strings.Contains(text, "nmd_conversions_total{variant=\"raw\"} 0\n") {
		t.Errorf("unexpected conversion counters:\n%s", text)
	}
}
