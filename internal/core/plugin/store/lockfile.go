package store

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
)

var nameRE = regexp.MustCompile(manifest.NamePattern)

// ValidName reports whether s is a valid plugin name (manifest grammar).
func ValidName(s string) bool { return nameRE.MatchString(s) }

// maxLockSize bounds plugins.lock.
const maxLockSize = 4 << 20

// LockError is a plugins.lock that cannot be used. Vigie loads no plugin
// while the lock is unreadable (fail closed).
type LockError struct {
	Path string
	Err  error
}

// Error implements the error interface.
func (e *LockError) Error() string {
	return fmt.Sprintf("plugins.lock %s: %v (fix or remove the file; no plugin is loaded meanwhile)", e.Path, e.Err)
}

// Unwrap returns the cause.
func (e *LockError) Unwrap() error { return e.Err }

// readLock reads the lock file; a missing file is an empty lock.
func readLock(path string) (Lock, error) {
	l := Lock{Version: LockVersion, Plugins: map[string]LockEntry{}}
	data, err := readFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return l, &LockError{Path: path, Err: err}
	}
	return parseLock(path, data)
}

func parseLock(path string, data []byte) (Lock, error) {
	l := Lock{Version: LockVersion, Plugins: map[string]LockEntry{}}
	if len(data) > maxLockSize {
		return l, &LockError{Path: path, Err: fmt.Errorf("larger than %d bytes", maxLockSize)}
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return l, nil
	}
	var raw Lock
	// Unknown fields are ignored: a newer Vigie may add some, and the
	// version field guards real format changes.
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return l, &LockError{Path: path, Err: fmt.Errorf("invalid YAML: %w", err)}
	}
	switch {
	case raw.Version == 0 && len(raw.Plugins) > 0:
		return l, &LockError{Path: path, Err: errors.New("missing \"version\"")}
	case raw.Version > LockVersion:
		return l, &LockError{Path: path, Err: fmt.Errorf("format version %d is newer than this Vigie supports (%d): upgrade Vigie", raw.Version, LockVersion)}
	case raw.Version < 0:
		return l, &LockError{Path: path, Err: fmt.Errorf("invalid format version %d", raw.Version)}
	}
	var problems []string
	for name, e := range raw.Plugins {
		if !ValidName(name) {
			problems = append(problems, fmt.Sprintf("invalid plugin name %q", name))
			continue
		}
		if e.Version != "" {
			if _, err := manifest.ParseVersion(e.Version); err != nil {
				problems = append(problems, fmt.Sprintf("%s: invalid version %q", name, e.Version))
			}
		}
		for _, h := range []string{e.ManifestSHA256, e.BinarySHA256, e.ReleaseSHA256} {
			if h != "" && !validSHA256(h) {
				problems = append(problems, fmt.Sprintf("%s: invalid sha256 %q", name, h))
			}
		}
		l.Plugins[name] = e
	}
	if len(problems) > 0 {
		slices.Sort(problems)
		return l, &LockError{Path: path, Err: errors.New(strings.Join(problems, "; "))}
	}
	return l, nil
}

// ReadLockFile reads the plugins.lock of a team. Unlike the user's own
// lock, the file must exist.
func ReadLockFile(path string) (Lock, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Lock{}, err
	}
	return parseLock(path, data)
}

// Check reports why got, an entry describing actual files, is not what e
// pins: the version and the manifest must be the same, and so must the
// binary. When the two entries are for different platforms the binaries
// differ legitimately: they must then come from the same release.
func (e LockEntry) Check(got LockEntry) error {
	switch {
	case e.ManifestSHA256 == "":
		return errors.New("the lock entry has no hash: install the plugin once and share the resulting plugins.lock")
	case e.Version != got.Version:
		return fmt.Errorf("version %s, want %s", got.Version, e.Version)
	case e.ManifestSHA256 != got.ManifestSHA256:
		return fmt.Errorf("the manifest differs (sha256 %s, want %s)", short(got.ManifestSHA256), short(e.ManifestSHA256))
	case e.BinarySHA256 == got.BinarySHA256:
		return nil
	case e.Platform == "" || got.Platform == "" || e.Platform == got.Platform:
		return fmt.Errorf("the binary differs (sha256 %s, want %s)", short(got.BinarySHA256), short(e.BinarySHA256))
	case e.ReleaseSHA256 == "" || got.ReleaseSHA256 == "":
		return fmt.Errorf("the binary is pinned for %s only, and the release has no checksums.txt to check the one for %s", e.Platform, got.Platform)
	case e.ReleaseSHA256 != got.ReleaseSHA256:
		return fmt.Errorf("the release was published again with other files (sha256 %s, want %s)", short(got.ReleaseSHA256), short(e.ReleaseSHA256))
	}
	return nil
}

func validSHA256(s string) bool {
	return len(s) == 64 && strings.Trim(s, "0123456789abcdef") == ""
}

const lockHeader = `# plugins.lock — managed by "vigie plugin"; do not edit by hand.
# Records, per plugin, the source, the SHA-256 of the manifest and of the
# binary, and the permissions you consented to. Commit it in a team repository
# to share the same set of plugins (docs/plugins.md).
`

// marshalLock renders the lock deterministically: plugins sorted by name
// (yaml.v3 sorts map keys), permissions sorted, UTC times.
func marshalLock(l Lock) ([]byte, error) {
	out := Lock{Version: LockVersion, Plugins: make(map[string]LockEntry, len(l.Plugins))}
	for name, e := range l.Plugins {
		e.Granted = sortedUnique(e.Granted)
		if e.Granted == nil {
			e.Granted = []string{}
		}
		e.InstalledAt = e.InstalledAt.UTC().Truncate(1e9)
		out.Plugins[name] = e
	}
	var buf bytes.Buffer
	buf.WriteString(lockHeader)
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(out); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func sortedUnique(in []string) []string {
	if in == nil {
		return nil
	}
	out := slices.Clone(in)
	slices.Sort(out)
	return slices.Compact(out)
}

// busyTimeout bounds how long retryBusy insists.
const busyTimeout = time.Second

// retryBusy runs op until it succeeds, fails for another reason than busy, or
// busyTimeout has passed. Windows refuses to replace a file that another
// process is reading, and to open one that is being replaced; both last a
// few milliseconds.
func retryBusy(op func() error, busy func(error) bool) error {
	deadline := time.Now().Add(busyTimeout)
	for wait := time.Millisecond; ; wait = min(2*wait, 50*time.Millisecond) {
		err := op()
		if err == nil || !busy(err) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(wait)
	}
}

func readFile(path string) (data []byte, err error) {
	err = retryBusy(func() error {
		data, err = os.ReadFile(path)
		return err
	}, fileBusy)
	return data, err
}

// writeFileAtomic writes data to path through a temporary file in the same
// directory (mode 0600, directory created 0700), fsynced then renamed.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = tmp.Close()
			_ = os.Remove(name)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := retryBusy(func() error { return os.Rename(name, path) }, fileBusy); err != nil {
		return err
	}
	ok = true
	syncDir(dir)
	return nil
}
