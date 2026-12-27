// Package metrics collects bounded, per-process media proxy timings.
package metrics

import (
	"fmt"
	"io"
	"sync"
	"time"
)

// Keep the number of series per operation fixed, including when idle.
var limits = [...]time.Duration{
	10 * time.Millisecond, 50 * time.Millisecond, 250 * time.Millisecond,
	time.Second, 3 * time.Second, 8 * time.Second, 15 * time.Second,
}

// Duration is a Prometheus histogram of elapsed times. The zero value is ready
// to use. A single lock keeps the sum, count and buckets consistent on a scrape.
type Duration struct {
	mu      sync.Mutex
	buckets [len(limits) + 1]uint64
	total   time.Duration
}

func (d *Duration) Observe(t time.Duration) {
	i := 0
	for i < len(limits) && t > limits[i] {
		i++
	}
	d.mu.Lock()
	d.buckets[i]++
	d.total += t
	d.mu.Unlock()
}

// Write emits one fixed stage of the histogram. The caller writes TYPE once.
func (d *Duration) Write(w io.Writer, stage string) {
	d.mu.Lock()
	buckets, total := d.buckets, d.total
	d.mu.Unlock()

	var n uint64
	for i, limit := range limits {
		n += buckets[i]
		fmt.Fprintf(w, "nmd_stage_duration_seconds_bucket{stage=%q,le=\"%g\"} %d\n", stage, limit.Seconds(), n)
	}
	n += buckets[len(limits)]
	fmt.Fprintf(w, "nmd_stage_duration_seconds_bucket{stage=%q,le=\"+Inf\"} %d\n", stage, n)
	fmt.Fprintf(w, "nmd_stage_duration_seconds_sum{stage=%q} %g\n", stage, total.Seconds())
	fmt.Fprintf(w, "nmd_stage_duration_seconds_count{stage=%q} %d\n", stage, n)
}
