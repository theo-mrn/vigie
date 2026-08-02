package audit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// readChunk is how much of a log file is read at a time, from the end.
const readChunk = 64 << 10

// maxRotated bounds the rotated files ReadRecent looks for.
const maxRotated = 100

// ReadRecent returns up to n entries, newest first, from the log at path
// ("" = DefaultPath()) and its rotated files (path.1, path.2, …), without
// opening it for writing (for `vigie audit`). Malformed lines are skipped.
func ReadRecent(path string, n int) ([]Entry, error) {
	if path == "" {
		path = DefaultPath()
	}
	return readRecent(path, maxRotated, n)
}

func readRecent(path string, keep, n int) ([]Entry, error) {
	if n <= 0 {
		return nil, nil
	}
	out := make([]Entry, 0, min(n, 1024))
	for i := 0; i <= keep && len(out) < n; i++ {
		p := path
		if i > 0 {
			p = rotatedPath(path, i)
		}
		var err error
		out, err = readFileBackwards(p, out, n)
		if errors.Is(err, fs.ErrNotExist) {
			if i == 0 {
				continue // the current log may not exist yet
			}
			break
		}
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// readFileBackwards appends the file's entries to out, last line first,
// until out holds n entries. It reads fixed-size chunks from the end so the
// cost is proportional to what is returned, not to the file size.
func readFileBackwards(path string, out []Entry, n int) ([]Entry, error) {
	f, err := os.Open(path)
	if err != nil {
		return out, fmt.Errorf("audit: open %s: %w", path, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return out, fmt.Errorf("audit: stat %s: %w", path, err)
	}
	pos := st.Size()
	var carry []byte // start of a line whose beginning is in an earlier chunk
	emit := func(line []byte) bool {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			return len(out) < n
		}
		var e Entry
		if json.Unmarshal(line, &e) == nil {
			out = append(out, e)
		}
		return len(out) < n
	}
	for pos > 0 {
		size := min(int64(readChunk), pos)
		pos -= size
		buf := make([]byte, size, size+int64(len(carry)))
		if _, err := f.ReadAt(buf, pos); err != nil {
			return out, fmt.Errorf("audit: read %s: %w", path, err)
		}
		buf = append(buf, carry...)
		for {
			i := bytes.LastIndexByte(buf, '\n')
			if i < 0 {
				break
			}
			if !emit(buf[i+1:]) {
				return out, nil
			}
			buf = buf[:i]
		}
		carry = buf
	}
	emit(carry)
	return out, nil
}
