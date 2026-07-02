package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/version"
)

// Rotation defaults.
const (
	DefaultMaxBytes = 10 << 20 // 10 MiB
	DefaultKeep     = 3
)

// Options configures a file Log.
type Options struct {
	// Path of the log; "" = DefaultPath(). Its directory is created 0700.
	Path string
	// MaxBytes rotates the log before a write would make it larger.
	// 0 = DefaultMaxBytes; negative = never rotate.
	MaxBytes int64
	// Keep is the number of rotated files kept (audit.log.1 … .N).
	// 0 = DefaultKeep.
	Keep int
	// Redact, when set, redacts parameters it matches in addition to the
	// built-in denylist (IsSecretParam).
	Redact func(paramName string) bool
	// Clock stamps entries recorded with a zero Time. nil = time.Now.
	Clock func() time.Time
	// OSUser and Version fill entries that leave them empty.
	// "" = the current OS user / the running Vigie version.
	OSUser  string
	Version string
}

// File is an append-only JSONL audit log with size-based rotation. It is
// safe for concurrent use, including by several Vigie processes: each entry
// is a single O_APPEND write, and rotation is serialized by an advisory lock
// on a sidecar ".lock" file (on platforms that support flock).
type File struct {
	opts Options
	path string

	mu     sync.Mutex
	f      *os.File // current log, opened lazily
	lock   *os.File // sidecar lock file
	closed bool
}

var _ Log = (*File)(nil)

// Open prepares the log for writing. The log file itself is created on the
// first Record.
func Open(opts Options) (*File, error) {
	if opts.Path == "" {
		opts.Path = DefaultPath()
	}
	if opts.MaxBytes == 0 {
		opts.MaxBytes = DefaultMaxBytes
	}
	if opts.Keep <= 0 {
		opts.Keep = DefaultKeep
	}
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	if opts.OSUser == "" {
		opts.OSUser = currentUser()
	}
	if opts.Version == "" {
		opts.Version = version.Version
	}
	if err := os.MkdirAll(filepath.Dir(opts.Path), 0o700); err != nil {
		return nil, fmt.Errorf("audit: create directory: %w", err)
	}
	lock, err := os.OpenFile(opts.Path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("audit: open lock file: %w", err)
	}
	return &File{opts: opts, path: opts.Path, lock: lock}, nil
}

func currentUser() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	for _, env := range []string{"USER", "USERNAME", "LOGNAME"} {
		if v := os.Getenv(env); v != "" {
			return v
		}
	}
	return ""
}

// Path returns the log file path.
func (l *File) Path() string { return l.path }

// prepare fills defaults, normalizes the time to UTC and redacts params.
func (l *File) prepare(e Entry) Entry {
	if e.Time.IsZero() {
		e.Time = l.opts.Clock()
	}
	e.Time = e.Time.UTC()
	if e.OSUser == "" {
		e.OSUser = l.opts.OSUser
	}
	if e.Version == "" {
		e.Version = l.opts.Version
	}
	if e.Source == "" {
		e.Source = "builtin"
	}
	if e.Targets == nil {
		e.Targets = []resource.Ref{}
	}
	e.Params = RedactParams(e.Params, l.opts.Redact)
	return e
}

// Record appends e to the log. The context is deliberately not used to
// abort: an audit entry for a cancelled action must still be written.
func (l *File) Record(_ context.Context, e Entry) error {
	line, err := json.Marshal(l.prepare(e))
	if err != nil {
		return fmt.Errorf("audit: encode entry: %w", err)
	}
	line = append(line, '\n')

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return errors.New("audit: log is closed")
	}
	unlock, err := lockFile(l.lock)
	if err != nil {
		return fmt.Errorf("audit: lock: %w", err)
	}
	defer unlock()

	if err := l.ensureOpen(); err != nil {
		return err
	}
	if l.opts.MaxBytes > 0 {
		st, err := l.f.Stat()
		if err != nil {
			return fmt.Errorf("audit: stat log: %w", err)
		}
		if st.Size() > 0 && st.Size()+int64(len(line)) > l.opts.MaxBytes {
			if err := l.rotate(); err != nil {
				return err
			}
		}
	}
	n, err := l.f.Write(line)
	if err == nil && n < len(line) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return fmt.Errorf("audit: write: %w", err)
	}
	return nil
}

// ensureOpen (re)opens the log when it is not open yet or when the path no
// longer designates the open file (rotated or removed by another process).
func (l *File) ensureOpen() error {
	if l.f != nil {
		cur, err1 := l.f.Stat()
		onDisk, err2 := os.Stat(l.path)
		if err1 == nil && err2 == nil && os.SameFile(cur, onDisk) {
			return nil
		}
		_ = l.f.Close()
		l.f = nil
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("audit: open log: %w", err)
	}
	// An existing file may have been created with looser permissions.
	if err := f.Chmod(0o600); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		_ = f.Close()
		return fmt.Errorf("audit: restrict log permissions: %w", err)
	}
	l.f = f
	return nil
}

func rotatedPath(path string, i int) string { return path + "." + strconv.Itoa(i) }

// rotate shifts audit.log → .1 → .2 … dropping the oldest, then reopens.
func (l *File) rotate() error {
	if err := l.f.Close(); err != nil {
		return fmt.Errorf("audit: close log for rotation: %w", err)
	}
	l.f = nil
	if err := os.Remove(rotatedPath(l.path, l.opts.Keep)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("audit: rotate: %w", err)
	}
	for i := l.opts.Keep - 1; i >= 1; i-- {
		if err := os.Rename(rotatedPath(l.path, i), rotatedPath(l.path, i+1)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("audit: rotate: %w", err)
		}
	}
	if err := os.Rename(l.path, rotatedPath(l.path, 1)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("audit: rotate: %w", err)
	}
	return l.ensureOpen()
}

// Recent returns up to n entries, newest first, from the log and its
// rotated files.
func (l *File) Recent(n int) ([]Entry, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	lk := l.lock
	if l.closed {
		lk = nil
	}
	unlock, err := lockFile(lk)
	if err != nil {
		return nil, fmt.Errorf("audit: lock: %w", err)
	}
	defer unlock()
	return readRecent(l.path, l.opts.Keep, n)
}

// Close releases the log. Further Records fail; Recent keeps working.
func (l *File) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	var errs []error
	if l.f != nil {
		errs = append(errs, l.f.Close())
		l.f = nil
	}
	if l.lock != nil {
		errs = append(errs, l.lock.Close())
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("audit: close: %w", err)
	}
	return nil
}
