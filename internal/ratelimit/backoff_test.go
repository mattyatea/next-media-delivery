package ratelimit

import (
	"testing"
	"time"
)

func TestHostBackoff(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	b := NewHostBackoff()
	b.now = func() time.Time { return now }

	b.Block(60*time.Second, "Misskey.IO.", "", "media.misskeyusercontent.com")
	if got := b.Remaining("misskey.io"); got != 60*time.Second {
		t.Errorf("Remaining(misskey.io) = %s, want 60s", got)
	}
	if got := b.Remaining("media.misskeyusercontent.com"); got != 60*time.Second {
		t.Errorf("Remaining(media) = %s, want 60s", got)
	}
	if got := b.Remaining("other.example"); got != 0 {
		t.Errorf("Remaining(other) = %s, want 0", got)
	}

	// A later 429 inside the window does not extend it.
	now = now.Add(20 * time.Second)
	b.Block(60*time.Second, "misskey.io")
	if got := b.Remaining("misskey.io"); got != 40*time.Second {
		t.Errorf("after a 2nd 429: Remaining = %s, want 40s (window starts at the first 429)", got)
	}

	// The window ends; the next 429 opens a new one.
	now = now.Add(40 * time.Second)
	if got := b.Remaining("misskey.io"); got != 0 {
		t.Errorf("at the end: Remaining = %s, want 0", got)
	}
	b.Block(30*time.Second, "misskey.io")
	if got := b.Remaining("misskey.io"); got != 30*time.Second {
		t.Errorf("new window: Remaining = %s, want 30s", got)
	}

	if snap := b.Snapshot(); len(snap) != 1 {
		t.Errorf("Snapshot = %v, want only misskey.io", snap)
	}
	if n := b.GC(); n != 1 { // media.misskeyusercontent.com ended
		t.Errorf("GC removed %d, want 1", n)
	}

	var nilB *HostBackoff
	nilB.Block(time.Minute, "x")
	if nilB.Remaining("x") != 0 || nilB.GC() != 0 || len(nilB.Snapshot()) != 0 {
		t.Error("a nil HostBackoff must be a no-op")
	}
}
