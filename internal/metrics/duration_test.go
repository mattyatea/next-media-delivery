package metrics

import (
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDuration(t *testing.T) {
	var d Duration
	d.Observe(10 * time.Millisecond)
	d.Observe(11 * time.Millisecond)
	d.Observe(3 * time.Second)
	d.Observe(16 * time.Second)
	var out strings.Builder
	d.Write(&out, "fetch")
	const want = `nmd_stage_duration_seconds_bucket{stage="fetch",le="0.01"} 1
nmd_stage_duration_seconds_bucket{stage="fetch",le="0.05"} 2
nmd_stage_duration_seconds_bucket{stage="fetch",le="0.25"} 2
nmd_stage_duration_seconds_bucket{stage="fetch",le="1"} 2
nmd_stage_duration_seconds_bucket{stage="fetch",le="3"} 3
nmd_stage_duration_seconds_bucket{stage="fetch",le="8"} 3
nmd_stage_duration_seconds_bucket{stage="fetch",le="15"} 3
nmd_stage_duration_seconds_bucket{stage="fetch",le="+Inf"} 4
nmd_stage_duration_seconds_sum{stage="fetch"} 19.021
nmd_stage_duration_seconds_count{stage="fetch"} 4
`
	if out.String() != want {
		t.Errorf("unexpected buckets:\n%s", out.String())
	}
}

func TestConcurrentObservations(t *testing.T) {
	var d Duration
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				d.Observe(time.Second)
				var out strings.Builder
				d.Write(&out, "convert")
				lines := strings.Split(strings.TrimSpace(out.String()), "\n")
				count := func(line string) string { return strings.Fields(line)[1] }
				if count(lines[7]) != count(lines[8]) || count(lines[8]) != count(lines[9]) {
					t.Errorf("inconsistent snapshot: %v", lines)
				}
			}
		})
	}
	wg.Wait()
	var out strings.Builder
	d.Write(&out, "convert")
	if !strings.HasSuffix(out.String(), "nmd_stage_duration_seconds_count{stage=\"convert\"} 800\n") {
		t.Errorf("lost observations:\n%s", out.String())
	}
}
