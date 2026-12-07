// Package cachekey computes deterministic cache keys shared by the HTTP handler,
// L1 cleanup goroutine, and the purge CLI.
package cachekey

import (
	"crypto/sha256"
	"fmt"
)

// keyVersions is the cache-key revision of a variant. Bump a value when a
// change makes the bytes already stored for that variant wrong (fork
// addition), so L1 and L2 stop matching without clearing the entries of the
// other variants. The Cloudflare edge is invalidated separately by the path
// rewrite in the zone (see k8s/infra/media-proxy.md).
var keyVersions = map[string]string{
	// 2: emoji and avatar are resized by height, not into a square box, so a
	// wide image keeps its width (0.1.13-nanasphere.6). Version 1 entries are
	// the smaller square-box results.
	"emoji":         "2",
	"emoji-static":  "2",
	"avatar":        "2",
	"avatar-static": "2",
}

// Compute returns SHA256(url + "|" + variant + "|" + format [+ "|k" + version])
// as a hex string.
// variant must be the canonical string from variant.Variant.CacheString().
// format must be the canonical string from format.OutputFormat.String().
func Compute(rawURL, variant, format string) string {
	raw := rawURL + "|" + variant + "|" + format
	if v := keyVersions[variant]; v != "" {
		raw += "|k" + v
	}
	h := sha256.Sum256([]byte(raw))
	return fmt.Sprintf("%x", h)
}
