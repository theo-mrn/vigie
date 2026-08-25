package host

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sync"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// stateFile is the file of a plugin's private storage, in its state dir.
const stateFile = "storage.json"

var storageKeyRE = regexp.MustCompile(protocol.StorageKeyPattern)

// storage is a plugin's private key-value store (protocol §12.10): one
// JSON file written atomically (0600, directory 0700), loaded lazily.
type storage struct {
	dir    string
	limits protocol.Limits

	mu     sync.Mutex
	loaded bool
	data   map[string]json.RawMessage
}

func newStorage(dir string, limits protocol.Limits) *storage {
	return &storage{dir: dir, limits: limits}
}

func (s *storage) call(req *protocol.Request) (any, error) {
	var p protocol.StorageSetParams // superset of get/delete params
	if err := req.DecodeParams(&p); err != nil {
		return nil, err
	}
	if !storageKeyRE.MatchString(p.Key) {
		return nil, protocol.Errorf(protocol.CodeInvalidParams, "invalid storage key %q", protocol.SanitizeLine(p.Key, 64))
	}
	if s.dir == "" {
		return nil, protocol.NewError(protocol.CodeUnavailable, "storage is not available for this plugin")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, protocol.Errorf(protocol.CodeInternalError, "storage: %s", err.Error())
	}
	switch req.Method {
	case protocol.MethodStorageGet:
		v, ok := s.data[p.Key]
		return protocol.StorageGetResult{Found: ok, Value: v}, nil
	case protocol.MethodStorageDelete:
		if _, ok := s.data[p.Key]; !ok {
			return nil, nil
		}
		prev := s.data[p.Key]
		delete(s.data, p.Key)
		if err := s.saveLocked(); err != nil {
			s.data[p.Key] = prev
			return nil, protocol.Errorf(protocol.CodeInternalError, "storage: %s", err.Error())
		}
		return nil, nil
	}
	if len(p.Value) == 0 || !json.Valid(p.Value) {
		return nil, protocol.NewError(protocol.CodeInvalidParams, "value must be JSON")
	}
	if len(p.Value) > s.limits.StorageMaxValueBytes {
		return nil, protocol.Errorf(protocol.CodeLimitExceeded, "value larger than %d bytes", s.limits.StorageMaxValueBytes).
			WithData(protocol.ErrorData{Limit: int64(s.limits.StorageMaxValueBytes), Reason: "storage-value"})
	}
	total := len(p.Value) + len(p.Key)
	for k, v := range s.data {
		if k != p.Key {
			total += len(v) + len(k)
		}
	}
	if total > s.limits.StorageMaxTotalBytes {
		return nil, protocol.Errorf(protocol.CodeLimitExceeded, "storage larger than %d bytes", s.limits.StorageMaxTotalBytes).
			WithData(protocol.ErrorData{Limit: int64(s.limits.StorageMaxTotalBytes), Reason: "storage-total"})
	}
	prev, had := s.data[p.Key]
	s.data[p.Key] = append(json.RawMessage(nil), p.Value...)
	if err := s.saveLocked(); err != nil {
		if had {
			s.data[p.Key] = prev
		} else {
			delete(s.data, p.Key)
		}
		return nil, protocol.Errorf(protocol.CodeInternalError, "storage: %s", err.Error())
	}
	return nil, nil
}

func (s *storage) loadLocked() error {
	if s.loaded {
		return nil
	}
	s.data = map[string]json.RawMessage{}
	b, err := os.ReadFile(filepath.Join(s.dir, stateFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return fmt.Errorf("read: %w", err)
	default:
		if err := json.Unmarshal(b, &s.data); err != nil {
			return fmt.Errorf("decode %s: %w", stateFile, err)
		}
	}
	s.loaded = true
	return nil
}

// saveLocked writes the store atomically: temp file (0600) + rename.
func (s *storage) saveLocked() error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", s.dir, err)
	}
	b, err := json.Marshal(s.data)
	if err != nil {
		return fmt.Errorf("encode: %w", err)
	}
	tmp, err := os.CreateTemp(s.dir, ".storage-*.tmp")
	if err != nil {
		return fmt.Errorf("temp file: %w", err)
	}
	name := tmp.Name()
	cleanup := func() { _ = os.Remove(name) }
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("chmod: %w", err)
	}
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("write: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("sync: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close: %w", err)
	}
	if err := os.Rename(name, filepath.Join(s.dir, stateFile)); err != nil {
		cleanup()
		return fmt.Errorf("rename: %w", err)
	}
	return nil
}
