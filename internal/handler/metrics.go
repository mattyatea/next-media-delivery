package handler

import (
	"fmt"
	"net/http"
	"sync/atomic"

	"github.com/highemerly/media-delivery/internal/cache/l2"
	"github.com/highemerly/media-delivery/internal/converter"
)

// One outcome per lookup, before singleflight or any origin request.
type cacheLookups struct {
	l1, l2, miss, negative atomic.Uint64
}

// Metrics serves Prometheus text on the dedicated metrics listener only.
func (h *ProxyHandler) Metrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	c := &h.lookups
	fmt.Fprintf(w, `# TYPE nmd_cache_lookups_total counter
nmd_cache_lookups_total{result="l1"} %d
nmd_cache_lookups_total{result="l2"} %d
nmd_cache_lookups_total{result="miss"} %d
nmd_cache_lookups_total{result="negative"} %d
`, c.l1.Load(), c.l2.Load(), c.miss.Load(), c.negative.Load())
	if fs, ok := h.deps.L2.(*l2.FSStore); ok {
		fmt.Fprintf(w, "# TYPE nmd_l2_fs_timeouts_total counter\nnmd_l2_fs_timeouts_total %d\n", fs.Stats().Timeouts)
	}
	fmt.Fprintln(w, "# TYPE nmd_stage_duration_seconds histogram")
	h.l2Read.Write(w, "l2_read")
	h.fetch.Write(w, "fetch")
	if c, ok := h.deps.Converter.(*converter.BimgConverter); ok {
		c.WaitTime.Write(w, "convert_wait")
		c.WorkTime.Write(w, "convert")
		c.WriteVariantMetrics(w)
	}
}
