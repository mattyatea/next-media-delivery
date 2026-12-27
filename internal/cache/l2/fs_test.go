package l2

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func key(i int) string { return fmt.Sprintf("%064x", i+1) }

func newTestStore(t *testing.T) *FSStore {
	t.Helper()
	return NewFSStore(FSConfig{
		Dir:          t.TempDir(),
		MaxBytes:     1 << 30,
		TTL:          90 * 24 * time.Hour,
		TouchAfter:   time.Hour,
		ReadTimeout:  time.Second,
		WriteTimeout: time.Second,
		MaxInflight:  4,
	})
}

func put(t *testing.T, s *FSStore, k string, body []byte, ct string) {
	t.Helper()
	if err := s.Put(context.Background(), k, body, ct); err != nil {
		t.Fatal(err)
	}
}

func TestFSBufferedObjectBoundaries(t *testing.T) {
	s := NewFSStore(FSConfig{Dir: t.TempDir(), MaxObjectBytes: 4})
	input := []byte("abcd")
	put(t, s, key(1), input, "image/png")
	input[0] = 'x'
	put(t, s, key(1), []byte("large"), "image/png")
	for i := 0; i < 2; i++ {
		obj, err := s.Get(t.Context(), key(1))
		if err != nil || obj == nil || string(obj.Body) != "abcd" {
			t.Fatalf("read %d: got %+v, err=%v", i, obj, err)
		}
		obj.Body[0] = 'y'
	}
}

func TestFSPutGet(t *testing.T) {
	s := newTestStore(t)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }

	if obj, err := s.Get(context.Background(), key(1)); obj != nil || err != nil {
		t.Fatalf("miss: %v %v", obj, err)
	}
	put(t, s, key(1), []byte("RIFF....WEBP"), "image/webp")
	obj, err := s.Get(context.Background(), key(1))
	if err != nil || obj == nil {
		t.Fatalf("get: %v %v", obj, err)
	}
	if string(obj.Body) != "RIFF....WEBP" || obj.ContentType != "image/webp" || !obj.StoredAt.Equal(now) {
		t.Errorf("got %q %q %s", obj.Body, obj.ContentType, obj.StoredAt)
	}
	// Spread over two directory levels.
	k := key(1)
	if _, err := os.Stat(filepath.Join(s.cfg.Dir, k[0:2], k[2:4], k)); err != nil {
		t.Errorf("file not at the expected path: %v", err)
	}
	if st := s.Stats(); st.Hits != 1 || st.Misses != 1 || st.Writes != 1 {
		t.Errorf("stats = %+v", st)
	}
	// Bad keys are refused rather than escaping the directory.
	if obj, _ := s.Get(context.Background(), "../../etc/passwd"); obj != nil {
		t.Error("a bad key was read")
	}
}

func TestFSMaxObjectBytes(t *testing.T) {
	s := newTestStore(t)
	s.cfg.MaxObjectBytes = 4
	put(t, s, key(1), []byte("12345"), "video/mp4")
	if obj, _ := s.Get(context.Background(), key(1)); obj != nil {
		t.Error("an object over MaxObjectBytes was stored")
	}
}

// Two Pods (here: two stores on one directory) writing the same key at the
// same time never leave a torn file or temporary files.
func TestFSConcurrentWriters(t *testing.T) {
	dir := t.TempDir()
	a := NewFSStore(FSConfig{Dir: dir, MaxBytes: 1 << 30, MaxInflight: 64})
	b := NewFSStore(FSConfig{Dir: dir, MaxBytes: 1 << 30, MaxInflight: 64})
	bodies := [][]byte{bytes.Repeat([]byte("a"), 200000), bytes.Repeat([]byte("b"), 300000)}
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := a
			if i%2 == 1 {
				s = b
			}
			body := bodies[i%2]
			_ = s.Put(context.Background(), key(7), body, "image/png")
		}(i)
	}
	wg.Wait()
	obj, _ := a.Get(context.Background(), key(7))
	if obj == nil {
		t.Fatal("no entry")
	}
	got := obj.Body
	if !bytes.Equal(got, bodies[0]) && !bytes.Equal(got, bodies[1]) {
		t.Errorf("torn file: %d bytes", len(got))
	}
	filepath.Walk(dir, func(p string, info os.FileInfo, err error) error { //nolint:errcheck
		if err == nil && strings.HasSuffix(p, tmpSuffix) {
			t.Errorf("temporary file left: %s", p)
		}
		return nil
	})
}

func mtimeOf(t *testing.T, s *FSStore, k string) time.Time {
	t.Helper()
	_, file := s.path(k)
	st, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	return st.ModTime()
}

func setMtime(t *testing.T, s *FSStore, k string, m time.Time) {
	t.Helper()
	_, file := s.path(k)
	if err := os.Chtimes(file, m, m); err != nil {
		t.Fatal(err)
	}
}

func TestFSTouchOnRead(t *testing.T) {
	s := newTestStore(t)
	put(t, s, key(1), []byte("x"), "image/png")

	recent := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	setMtime(t, s, key(1), recent)
	s.Get(context.Background(), key(1)) //nolint:errcheck
	if m := mtimeOf(t, s, key(1)); !m.Equal(recent) {
		t.Errorf("mtime changed on a read within TouchAfter: %s", m)
	}

	old := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	setMtime(t, s, key(1), old)
	s.Get(context.Background(), key(1)) //nolint:errcheck
	if m := mtimeOf(t, s, key(1)); time.Since(m) > time.Minute {
		t.Errorf("mtime not refreshed on a read after TouchAfter: %s", m)
	}
}

func TestFSClean(t *testing.T) {
	s := newTestStore(t)
	s.cfg.TTL = 90 * 24 * time.Hour
	s.cfg.MaxBytes = 3500
	s.cfg.TargetBytes = 2500
	now := time.Now()
	// key 0: unused for 100 days → expired. keys 1..4: 1000 bytes each,
	// used 4, 3, 2, 1 hours ago.
	for i := 0; i < 5; i++ {
		put(t, s, key(i), bytes.Repeat([]byte("x"), 1000-len(encode("image/png", now, nil))), "image/png")
	}
	setMtime(t, s, key(0), now.Add(-100*24*time.Hour))
	for i := 1; i < 5; i++ {
		setMtime(t, s, key(i), now.Add(-time.Duration(5-i)*time.Hour))
	}
	// A temporary file left by a crashed writer.
	dir, _ := s.path(key(1))
	tmp := filepath.Join(dir, ".x.abc"+tmpSuffix)
	os.WriteFile(tmp, []byte("t"), 0o644)                         //nolint:errcheck
	os.Chtimes(tmp, now.Add(-2*time.Hour), now.Add(-2*time.Hour)) //nolint:errcheck

	res, err := s.Clean()
	if err != nil {
		t.Fatal(err)
	}
	// 4000 bytes left after expiry > 3500 → evict the oldest down to 2500.
	if !res.Ran || res.Expired != 1 || res.Evicted != 2 || res.TmpRemoved != 1 || res.Bytes != 2000 || res.Files != 2 {
		t.Errorf("result = %+v", res)
	}
	for i, want := range []bool{false, false, false, true, true} {
		obj, _ := s.Get(context.Background(), key(i))
		if (obj != nil) != want {
			t.Errorf("key %d present = %v, want %v", i, obj != nil, want)
		}
	}
	if _, err := os.Stat(filepath.Join(s.cfg.Dir, lockName)); err == nil {
		t.Error("lock file left after cleanup")
	}
}

func TestFSCleanLock(t *testing.T) {
	s := newTestStore(t)
	lock := filepath.Join(s.cfg.Dir, lockName)
	os.WriteFile(lock, []byte("other-pod"), 0o644) //nolint:errcheck
	if res, _ := s.Clean(); res.Ran {
		t.Error("cleaned while another Pod held the lock")
	}
	// A lock from a Pod that died long ago is taken over.
	old := time.Now().Add(-4 * s.cfg.CleanInterval)
	os.Chtimes(lock, old, old) //nolint:errcheck
	if res, _ := s.Clean(); !res.Ran {
		t.Error("a stale lock was not taken over")
	}
}

// A stuck NFS server (hard mount: syscalls never return) must not block
// requests longer than the timeout, and must not pile up goroutines.
func TestFSStuckFilesystem(t *testing.T) {
	s := newTestStore(t)
	s.cfg.ReadTimeout = 50 * time.Millisecond
	s.cfg.WriteTimeout = 50 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	s.fsRead = func(string, time.Duration, time.Time) ([]byte, error) { <-release; return nil, nil }
	s.fsWrite = func(string, string, []byte) error { <-release; return nil }

	before := runtime.NumGoroutine()
	for i := 0; i < 50; i++ {
		start := time.Now()
		obj, err := s.Get(context.Background(), key(i))
		if obj != nil || err != nil {
			t.Fatalf("stuck read returned %v %v", obj, err)
		}
		if d := time.Since(start); d > 500*time.Millisecond {
			t.Fatalf("read %d took %s", i, d)
		}
		start = time.Now()
		if err := s.Put(context.Background(), key(i), []byte("x"), "image/png"); err != nil {
			t.Fatalf("stuck write: %v", err)
		}
		if d := time.Since(start); d > 500*time.Millisecond {
			t.Fatalf("write %d took %s", i, d)
		}
	}
	// At most MaxInflight (4) operations are stuck; the rest were skipped.
	if g := runtime.NumGoroutine() - before; g > 4+2 {
		t.Errorf("%d goroutines piled up, want at most 4", g)
	}
	st := s.Stats()
	if st.Timeouts != 4 || st.Busy != 96 || st.Dropped != 50 {
		t.Errorf("stats = %+v, want 4 timeouts, 96 busy, 50 dropped writes", st)
	}
}
