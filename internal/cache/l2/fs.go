package l2

// FSStore is an L2 cache on a shared filesystem, typically an NFS volume
// mounted by every Pod (fork addition, L2_BACKEND=fs).
//
// Design notes:
//   - Files are written to a temporary name and renamed into place, so two
//     Pods writing the same key at once never leave a torn file.
//   - Keys are spread over two directory levels (key[0:2]/key[2:4]).
//   - A read refreshes the file's mtime only when it is older than TouchAfter,
//     so mtime means "last used" without a metadata write on every hit.
//   - A cleaner deletes files unused for TTL and, when the total exceeds
//     MaxBytes, the least recently used ones down to TargetBytes. A lock file
//     lets one Pod clean at a time; running it twice is still safe.
//   - NFS is mounted "hard": a syscall on a dead server never returns and
//     cannot be cancelled. Every operation therefore runs in its own goroutine
//     that holds one of MaxInflight slots; callers wait at most the timeout and
//     then give up (a read becomes a miss, a write is dropped), and when every
//     slot is held by a stuck operation new operations are skipped at once.
//     So a stuck NAS costs at most MaxInflight goroutines and never blocks a
//     request for longer than the timeout.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// FSConfig configures FSStore.
type FSConfig struct {
	Dir            string
	MaxBytes       int64         // cleaner trims above this
	TargetBytes    int64         // ... down to this
	TTL            time.Duration // delete files unused for this long
	TouchAfter     time.Duration // refresh mtime on read when older than this
	ReadTimeout    time.Duration
	WriteTimeout   time.Duration
	MaxInflight    int   // concurrent filesystem operations
	MaxObjectBytes int64 // larger objects are not stored
	CleanInterval  time.Duration
}

const (
	fileMagic    = "NMDL2 1"
	tmpSuffix    = ".tmp"
	lockName     = ".cleanup.lock"
	staleTmpAge  = time.Hour
	warnInterval = 30 * time.Second
)

// ErrBusy is returned (and counted) when every slot is in use.
var ErrBusy = errors.New("l2fs: too many operations in flight")

// ErrTimeout is returned when an operation did not finish in time.
var ErrTimeout = errors.New("l2fs: operation timed out")

// FSStats are counters for the admin stats endpoint and logs.
type FSStats struct {
	Hits, Misses, Writes, Dropped, Timeouts, Busy, Errors int64
}

// FSStore implements Store on a directory.
type FSStore struct {
	cfg   FSConfig
	slots chan struct{}
	now   func() time.Time

	// fsRead and fsWrite are the blocking filesystem operations; tests
	// replace them to simulate a stuck NFS server.
	fsRead  func(path string, touchAfter time.Duration, now time.Time) ([]byte, error)
	fsWrite func(dir, path string, data []byte) error

	hits, misses, writes, dropped, timeouts, busy, errs atomic.Int64

	warnMu   sync.Mutex
	lastWarn map[string]time.Time
}

// NewFSStore returns an FSStore. Zero values in cfg get defaults.
func NewFSStore(cfg FSConfig) *FSStore {
	if cfg.MaxInflight <= 0 {
		cfg.MaxInflight = 16
	}
	if cfg.ReadTimeout <= 0 {
		cfg.ReadTimeout = 2 * time.Second
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = 10 * time.Second
	}
	if cfg.TargetBytes <= 0 || cfg.TargetBytes > cfg.MaxBytes {
		cfg.TargetBytes = cfg.MaxBytes / 10 * 9
	}
	if cfg.CleanInterval <= 0 {
		cfg.CleanInterval = time.Hour
	}
	return &FSStore{
		cfg:      cfg,
		slots:    make(chan struct{}, cfg.MaxInflight),
		now:      time.Now,
		fsRead:   readFile,
		fsWrite:  writeFile,
		lastWarn: map[string]time.Time{},
	}
}

func (s *FSStore) Enabled() bool { return true }

// Stats returns the counters.
func (s *FSStore) Stats() FSStats {
	return FSStats{
		Hits: s.hits.Load(), Misses: s.misses.Load(), Writes: s.writes.Load(), Dropped: s.dropped.Load(),
		Timeouts: s.timeouts.Load(), Busy: s.busy.Load(), Errors: s.errs.Load(),
	}
}

func (s *FSStore) path(key string) (dir, file string) {
	if len(key) < 4 || strings.ContainsAny(key, "/\\.") {
		return "", ""
	}
	dir = filepath.Join(s.cfg.Dir, key[0:2], key[2:4])
	return dir, filepath.Join(dir, key)
}

// run executes op in a goroutine holding a slot and waits at most timeout.
// The goroutine keeps its slot until op returns, even after the caller left.
func (s *FSStore) run(ctx context.Context, timeout time.Duration, op func() error) error {
	select {
	case s.slots <- struct{}{}:
	default:
		s.busy.Add(1)
		s.warn("busy", "l2fs: all slots in use, skipping L2", "slots", cap(s.slots))
		return ErrBusy
	}
	done := make(chan error, 1)
	go func() {
		defer func() { <-s.slots }()
		done <- op()
	}()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case err := <-done:
		return err
	case <-t.C:
		s.timeouts.Add(1)
		s.warn("timeout", "l2fs: operation timed out, skipping L2", "timeout", timeout)
		return ErrTimeout
	case <-ctx.Done():
		return ctx.Err()
	}
}

// warn logs at most once per warnInterval per kind (a dead NAS would
// otherwise log on every request).
func (s *FSStore) warn(kind, msg string, args ...any) {
	s.warnMu.Lock()
	now := s.now()
	if now.Sub(s.lastWarn[kind]) < warnInterval {
		s.warnMu.Unlock()
		return
	}
	s.lastWarn[kind] = now
	s.warnMu.Unlock()
	st := s.Stats()
	slog.Warn(msg, append(args, "timeouts", st.Timeouts, "busy", st.Busy, "errors", st.Errors)...)
}

// Get returns the object, or (nil, nil) on a miss, a timeout or a busy store.
func (s *FSStore) Get(ctx context.Context, key string) (*Object, error) {
	_, file := s.path(key)
	if file == "" {
		return nil, nil
	}
	var data []byte
	err := s.run(ctx, s.cfg.ReadTimeout, func() error {
		var e error
		data, e = s.fsRead(file, s.cfg.TouchAfter, s.now())
		return e
	})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			s.misses.Add(1)
			return nil, nil
		}
		if !errors.Is(err, ErrBusy) && !errors.Is(err, ErrTimeout) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			s.errs.Add(1)
			s.warn("read", "l2fs: read failed", "err", err)
		}
		return nil, nil
	}
	ct, storedAt, body, perr := decode(data)
	if perr != nil {
		s.errs.Add(1)
		s.warn("decode", "l2fs: broken entry", "key", key, "err", perr)
		return nil, nil
	}
	s.hits.Add(1)
	return &Object{Body: io.NopCloser(bytes.NewReader(body)), ContentType: ct, Size: int64(len(body)), StoredAt: storedAt}, nil
}

// Put stores the object. It waits at most WriteTimeout; a write that is
// still running then finishes (or not) in the background. Objects larger
// than MaxObjectBytes are skipped.
func (s *FSStore) Put(ctx context.Context, key string, r io.Reader, contentType string, size int64) error {
	dir, file := s.path(key)
	if file == "" {
		return fmt.Errorf("l2fs: bad key %q", key)
	}
	if s.cfg.MaxObjectBytes > 0 && size > s.cfg.MaxObjectBytes {
		return nil
	}
	body, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	data := encode(contentType, s.now(), body)
	err = s.run(ctx, s.cfg.WriteTimeout, func() error { return s.fsWrite(dir, file, data) })
	switch {
	case err == nil:
		s.writes.Add(1)
		return nil
	case errors.Is(err, ErrBusy), errors.Is(err, ErrTimeout):
		s.dropped.Add(1)
		return nil
	default:
		s.errs.Add(1)
		s.warn("write", "l2fs: write failed", "err", err)
		return err
	}
}

func (s *FSStore) Delete(ctx context.Context, key string) error {
	_, file := s.path(key)
	if file == "" {
		return nil
	}
	return s.run(ctx, s.cfg.WriteTimeout, func() error {
		if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	})
}

// encode: "NMDL2 1 <unix-nano> <content-type>\n" + body.
func encode(contentType string, storedAt time.Time, body []byte) []byte {
	ct := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, contentType)
	head := fileMagic + " " + strconv.FormatInt(storedAt.UnixNano(), 10) + " " + ct + "\n"
	out := make([]byte, 0, len(head)+len(body))
	return append(append(out, head...), body...)
}

func decode(data []byte) (contentType string, storedAt time.Time, body []byte, err error) {
	i := bytes.IndexByte(data, '\n')
	if i < 0 {
		return "", time.Time{}, nil, errors.New("no header")
	}
	parts := strings.SplitN(string(data[:i]), " ", 4)
	if len(parts) != 4 || parts[0]+" "+parts[1] != fileMagic {
		return "", time.Time{}, nil, errors.New("bad header")
	}
	ns, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return "", time.Time{}, nil, err
	}
	return parts[3], time.Unix(0, ns), data[i+1:], nil
}

func readFile(path string, touchAfter time.Duration, now time.Time) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(bufio.NewReader(f))
	if err != nil {
		return nil, err
	}
	if touchAfter > 0 && now.Sub(st.ModTime()) > touchAfter {
		_ = os.Chtimes(path, now, now) // best effort: a lost touch only ages the entry
	}
	return data, nil
}

func writeFile(dir, path string, data []byte) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tmp := filepath.Join(dir, "."+filepath.Base(path)+"."+hex.EncodeToString(rnd[:])+tmpSuffix)
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// RunCleaner cleans every CleanInterval until ctx is done. The first run
// starts after a random part of the interval so the Pods do not line up.
func (s *FSStore) RunCleaner(ctx context.Context) {
	var b [2]byte
	_, _ = rand.Read(b[:])
	first := time.Duration(int64(b[0])<<8|int64(b[1])) * s.cfg.CleanInterval / 65536
	t := time.NewTimer(first)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		res, err := s.Clean()
		if err != nil {
			slog.Warn("l2fs: cleanup failed", "err", err)
		} else if res.Ran {
			slog.Info("l2fs: cleanup", "files", res.Files, "bytes", res.Bytes, "expired", res.Expired, "evicted", res.Evicted, "tmp_removed", res.TmpRemoved, "took", res.Took)
		}
		t.Reset(s.cfg.CleanInterval)
	}
}

// CleanResult describes one cleanup.
type CleanResult struct {
	Ran                          bool // false when another Pod held the lock
	Files                        int
	Bytes                        int64 // total after cleanup
	Expired, Evicted, TmpRemoved int
	Took                         time.Duration
}

// Clean runs one cleanup if no other Pod is running one. It runs in the
// caller's goroutine (the cleaner's own), so a stuck NAS blocks only it.
func (s *FSStore) Clean() (CleanResult, error) {
	start := s.now()
	lock := filepath.Join(s.cfg.Dir, lockName)
	if !s.tryLock(lock) {
		return CleanResult{}, nil
	}
	defer os.Remove(lock)

	type entry struct {
		path  string
		mtime time.Time
		size  int64
	}
	var files []entry
	res := CleanResult{Ran: true}
	now := s.now()
	err := filepath.WalkDir(s.cfg.Dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if name == lockName {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil // removed meanwhile
		}
		if strings.HasSuffix(name, tmpSuffix) {
			if now.Sub(info.ModTime()) > staleTmpAge {
				if os.Remove(p) == nil {
					res.TmpRemoved++
				}
			}
			return nil
		}
		if s.cfg.TTL > 0 && now.Sub(info.ModTime()) > s.cfg.TTL {
			if os.Remove(p) == nil {
				res.Expired++
			}
			return nil
		}
		files = append(files, entry{p, info.ModTime(), info.Size()})
		return nil
	})
	if err != nil {
		return res, err
	}
	var total int64
	for _, f := range files {
		total += f.size
	}
	if s.cfg.MaxBytes > 0 && total > s.cfg.MaxBytes {
		sort.Slice(files, func(i, j int) bool { return files[i].mtime.Before(files[j].mtime) })
		for _, f := range files {
			if total <= s.cfg.TargetBytes {
				break
			}
			if err := os.Remove(f.path); err == nil || errors.Is(err, fs.ErrNotExist) {
				total -= f.size
				res.Evicted++
			}
		}
	}
	res.Files = len(files) - res.Evicted
	res.Bytes = total
	res.Took = s.now().Sub(start)
	return res, nil
}

// tryLock creates the lock file exclusively. A lock older than three
// intervals is left by a Pod that died mid-cleanup and is taken over.
func (s *FSStore) tryLock(lock string) bool {
	if err := os.MkdirAll(s.cfg.Dir, 0o755); err != nil {
		return false
	}
	for i := 0; i < 2; i++ {
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			host, _ := os.Hostname()
			fmt.Fprintf(f, "%s %s\n", host, s.now().UTC().Format(time.RFC3339))
			f.Close()
			return true
		}
		st, serr := os.Stat(lock)
		if serr != nil || s.now().Sub(st.ModTime()) < 3*s.cfg.CleanInterval {
			return false
		}
		_ = os.Remove(lock)
	}
	return false
}
