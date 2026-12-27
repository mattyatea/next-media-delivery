package converter

import (
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/highemerly/media-delivery/internal/variant"
)

// Keep the labels bounded by the converter's presets. The timers cover only
// work inside a conversion slot; a backlog can delay every preset equally.
type variantTimings struct {
	mu     sync.Mutex
	totals [variant.OGP + 1]struct {
		count uint64
		work  time.Duration
	}
}

func (v *variantTimings) observe(preset variant.Variant, work time.Duration) {
	if preset < variant.Raw || preset > variant.OGP {
		return
	}
	v.mu.Lock()
	v.totals[preset].count++
	v.totals[preset].work += work
	v.mu.Unlock()
}

// WriteVariantMetrics emits count and time from one snapshot without holding
// the lock while writing to a potentially slow metrics client.
func (c *BimgConverter) WriteVariantMetrics(w io.Writer) {
	c.variants.mu.Lock()
	totals := c.variants.totals
	c.variants.mu.Unlock()
	fmt.Fprintln(w, "# TYPE nmd_conversions_total counter")
	for i, t := range totals {
		fmt.Fprintf(w, "nmd_conversions_total{variant=%q} %d\n", variant.Variant(i).String(), t.count)
	}
	fmt.Fprintln(w, "# TYPE nmd_conversion_seconds_total counter")
	for i, t := range totals {
		fmt.Fprintf(w, "nmd_conversion_seconds_total{variant=%q} %.9f\n", variant.Variant(i).String(), t.work.Seconds())
	}
}
