package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
)

// DebounceDelay is how long Watch waits after the last file event before
// reloading: editors save in several steps (write temp, rename, chmod).
const DebounceDelay = 200 * time.Millisecond

// Update is a hot-reload outcome. Exactly one of Config and Err is set.
// On Err the previous Config stays in effect: the caller keeps using it and
// shows the error.
type Update struct {
	Config *Config
	Err    error
}

// Watch reloads the config file at path ("" = Path()) whenever it changes
// and sends the outcome on the returned channel, which is closed when ctx is
// done. It watches the file's directory rather than the file, because
// editors save by renaming a temporary file over the original; if path is a
// symlink, the target's directory is watched too. The directory is created
// (0700) if missing. Watch does not send the initial configuration: call
// Load first. Identical successive contents are reported once. Only the
// latest update is kept if the receiver falls behind.
func Watch(ctx context.Context, path string) (<-chan Update, error) {
	return watch(ctx, path, DebounceDelay)
}

func watch(ctx context.Context, path string, debounce time.Duration) (<-chan Update, error) {
	if path == "" {
		path = Path()
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("watch config: %w", err)
	}
	dir := filepath.Dir(abs)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("watch config: create %s: %w", dir, err)
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("watch config: %w", err)
	}
	targets := map[string]bool{abs: true}
	if err := w.Add(dir); err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("watch config: watch %s: %w", dir, err)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil && resolved != abs {
		targets[resolved] = true
		if rd := filepath.Dir(resolved); rd != dir {
			if err := w.Add(rd); err != nil {
				_ = w.Close()
				return nil, fmt.Errorf("watch config: watch %s: %w", rd, err)
			}
		}
	}

	out := make(chan Update, 1)
	cw := &configWatcher{path: abs, out: out}
	// Baseline: the content the caller has just loaded (empty sum = missing
	// file, i.e. defaults; nil = unknown, so the first event always reloads).
	if data, err := readFile(abs); err == nil {
		cw.last = checksum(data)
	} else if errors.Is(err, fs.ErrNotExist) {
		cw.last = []byte{}
	}
	go cw.run(ctx, w, targets, debounce)
	return out, nil
}

type configWatcher struct {
	path    string
	out     chan Update
	last    []byte // checksum of the last content reported (or loaded)
	lastErr bool   // whether the last report was an error
}

func (cw *configWatcher) run(ctx context.Context, w *fsnotify.Watcher, targets map[string]bool, debounce time.Duration) {
	defer close(cw.out)
	defer w.Close()
	timer := time.NewTimer(debounce)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-w.Events:
			if !ok {
				return
			}
			if targets[filepath.Clean(ev.Name)] {
				timer.Reset(debounce)
			}
		case err, ok := <-w.Errors:
			if !ok {
				return
			}
			cw.send(ctx, Update{Err: fmt.Errorf("watch config: %w", err)})
		case <-timer.C:
			cw.reload(ctx)
		}
	}
}

func (cw *configWatcher) reload(ctx context.Context) {
	data, err := readFile(cw.path)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		cw.fail(ctx, err)
		return
	}
	sum := []byte{}
	if !missing {
		sum = checksum(data)
	}
	if !cw.lastErr && cw.last != nil && bytes.Equal(sum, cw.last) {
		return // same content as the configuration in effect
	}
	cfg := Default()
	if !missing {
		if cfg, err = parseConfig(data, cw.path); err != nil {
			cw.fail(ctx, err)
			return
		}
	}
	cw.last, cw.lastErr = sum, false
	cw.send(ctx, Update{Config: cfg})
}

func (cw *configWatcher) fail(ctx context.Context, err error) {
	cw.lastErr = true
	cw.send(ctx, Update{Err: err})
}

// send delivers u, replacing an update the receiver has not taken yet.
func (cw *configWatcher) send(ctx context.Context, u Update) {
	select {
	case cw.out <- u:
		return
	default:
	}
	select {
	case <-cw.out:
	default:
	}
	select {
	case cw.out <- u:
	case <-ctx.Done():
	}
}

func checksum(data []byte) []byte {
	s := sha256.Sum256(data)
	return s[:]
}
