package cachekey

import (
	"crypto/sha256"
	"fmt"
	"testing"
)

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return fmt.Sprintf("%x", h)
}

// emoji and avatar carry a key revision so that a change to their conversion
// stops matching the entries of the older build, while the other variants keep
// their warm cache.
func TestComputeKeyVersion(t *testing.T) {
	const u = "https://img.example/a.png"

	tests := []struct {
		variant string
		format  string
		want    string
	}{
		{"emoji", "webp", sha(u + "|emoji|webp|k2")},
		{"emoji-static", "webp", sha(u + "|emoji-static|webp|k2")},
		{"avatar", "webp", sha(u + "|avatar|webp|k2")},
		{"avatar-static", "webp", sha(u + "|avatar-static|webp|k2")},
		{"raw", "webp", sha(u + "|raw|webp")},
		{"static", "webp", sha(u + "|static|webp")},
		{"preview", "avif", sha(u + "|preview|avif")},
	}
	for _, tt := range tests {
		if got := Compute(u, tt.variant, tt.format); got != tt.want {
			t.Errorf("Compute(%q, %q) = %s, want %s", tt.variant, tt.format, got, tt.want)
		}
	}

	// Different variants never share a key.
	seen := map[string]string{}
	for _, v := range []string{"emoji", "emoji-static", "avatar", "avatar-static", "raw", "static", "preview", "badge", "ogp"} {
		k := Compute(u, v, "webp")
		if other, ok := seen[k]; ok {
			t.Errorf("%s and %s share key %s", v, other, k)
		}
		seen[k] = v
	}
}
