// Package state persists small UI state between sessions in
// $XDG_STATE_HOME/vigie/state.json: palette history, panel split, wide
// mode and the last kind listed per context. The file is versioned, small
// (bounded lists), written atomically with mode 0600, and corruption
// tolerant: an unreadable file is replaced by a fresh state, never fatal.
package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// Version is the version of the file format written by this build.
const Version = 1

// FileName is the name of the state file in the state directory.
const FileName = "state.json"

// Bounds keep the file small whatever happens.
const (
	MaxHistory  = 50
	MaxContexts = 64
	MaxFileSize = 256 << 10
	maxIDLen    = 256
)

// Layout is the persisted panel layout.
type Layout struct {
	// Split is the share of the width given to the list (0 = default).
	Split float64 `json:"split,omitempty"`
	// SplitV is the share of the height given to the list when stacked.
	SplitV float64 `json:"splitV,omitempty"`
	// Orientation is "auto", "horizontal" or "vertical".
	Orientation string `json:"orientation,omitempty"`
}

// State is the content of the state file.
type State struct {
	Version int `json:"version"`
	// History holds palette entry IDs, most recent first.
	History []string `json:"history,omitempty"`
	Layout  Layout   `json:"layout"`
	// Wide is the last wide mode chosen by the user (nil = config default).
	Wide *bool `json:"wide,omitempty"`
	// LastKind is the kind ID listed last, by kubeconfig context.
	LastKind map[string]string `json:"lastKind,omitempty"`
	// PinnedContexts lists up to 5 contexts pinned in the Watchdog.
	PinnedContexts []string `json:"pinnedContexts,omitempty"`
}

// Path returns the state file path in dir.
func Path(dir string) string { return filepath.Join(dir, FileName) }

// ErrCorrupt wraps the reason a state file was discarded.
var ErrCorrupt = errors.New("state file unreadable, starting fresh")

// Load reads the state file of dir. A missing file is a fresh state and no
// error; a corrupt or too large file is a fresh state and an error
// wrapping ErrCorrupt (the caller may tell the user). A file written by a
// newer version is read as far as it is understood.
func Load(dir string) (State, error) {
	fresh := State{Version: Version}
	if dir == "" {
		return fresh, nil
	}
	f, err := os.Open(Path(dir))
	if errors.Is(err, fs.ErrNotExist) {
		return fresh, nil
	}
	if err != nil {
		return fresh, fmt.Errorf("state: %w", err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, MaxFileSize+1))
	if err != nil {
		return fresh, fmt.Errorf("state: %w", err)
	}
	if len(data) > MaxFileSize {
		return fresh, fmt.Errorf("%w: larger than %d KiB", ErrCorrupt, MaxFileSize>>10)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return fresh, nil
	}
	var s State
	if err := json.Unmarshal(data, &s); err != nil {
		return fresh, fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
	s.sanitize()
	s.Version = Version
	return s, nil
}

// sanitize clamps values a hand edit or a bug could have broken.
func (s *State) sanitize() {
	var hist []string
	seen := map[string]bool{}
	for _, id := range s.History {
		if id == "" || len(id) > maxIDLen || seen[id] {
			continue
		}
		seen[id] = true
		hist = append(hist, id)
		if len(hist) == MaxHistory {
			break
		}
	}
	s.History = hist
	s.Layout.Split = clampRatio(s.Layout.Split)
	s.Layout.SplitV = clampRatio(s.Layout.SplitV)
	switch s.Layout.Orientation {
	case "", "auto", "horizontal", "vertical":
	default:
		s.Layout.Orientation = ""
	}
	for ctx, k := range s.LastKind {
		if ctx == "" || k == "" || len(ctx) > maxIDLen || len(k) > maxIDLen {
			delete(s.LastKind, ctx)
		}
	}
	for len(s.LastKind) > MaxContexts {
		for ctx := range s.LastKind {
			delete(s.LastKind, ctx)
			break
		}
	}
	var pins []string
	seenPin := map[string]bool{}
	for _, p := range s.PinnedContexts {
		if p == "" || len(p) > maxIDLen || seenPin[p] {
			continue
		}
		seenPin[p] = true
		pins = append(pins, p)
		if len(pins) == 5 {
			break
		}
	}
	s.PinnedContexts = pins
}

// clampRatio keeps a split ratio in a sane range; 0 means "default".
func clampRatio(r float64) float64 {
	if r != r || r <= 0 { // NaN or unset
		return 0
	}
	return min(max(r, 0.15), 0.85)
}

// Save writes the state atomically (temporary file + rename) with mode
// 0600, creating dir (0700) when needed.
func Save(dir string, s State) error {
	if dir == "" {
		return nil
	}
	s.Version = Version
	s.sanitize()
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("state: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".state-*.json")
	if err != nil {
		return fmt.Errorf("state: %w", err)
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }() // no-op after a successful rename
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("state: %w", err)
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	if err := os.Rename(name, Path(dir)); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	return nil
}

// Saver serializes writes from background commands: a snapshot older than
// the last one written is dropped, so out-of-order commands never roll the
// file back.
type Saver struct {
	dir     string
	mu      sync.Mutex
	written uint64
}

// NewSaver returns a saver for dir ("" disables persistence).
func NewSaver(dir string) *Saver { return &Saver{dir: dir} }

// Dir returns the state directory ("" when disabled).
func (s *Saver) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

// Save writes snapshot seq unless a newer one was written already.
func (s *Saver) Save(seq uint64, st State) error {
	if s == nil || s.dir == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if seq <= s.written {
		return nil
	}
	if err := Save(s.dir, st); err != nil {
		return err
	}
	s.written = seq
	return nil
}
