package converter

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestCancelledWaitDoesNotCountAsConversion(t *testing.T) {
	c := New(Config{Concurrency: 1})
	if err := c.sem.Acquire(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer c.sem.Release()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.Convert(ctx, Request{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	var out strings.Builder
	c.WaitTime.Write(&out, "convert_wait")
	c.WorkTime.Write(&out, "convert")
	c.WriteVariantMetrics(&out)
	if !strings.Contains(out.String(), "nmd_stage_duration_seconds_count{stage=\"convert_wait\"} 1\n") ||
		!strings.Contains(out.String(), "nmd_stage_duration_seconds_count{stage=\"convert\"} 0\n") ||
		!strings.Contains(out.String(), "nmd_conversions_total{variant=\"raw\"} 0\n") {
		t.Errorf("unexpected counts:\n%s", out.String())
	}
}
