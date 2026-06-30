package logs

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"
)

// DefaultMaxLineBytes is the longest line text kept; longer lines are cut
// and end with a truncation marker.
const DefaultMaxLineBytes = 64 << 10

// lineReader splits a log stream into lines of bounded length.
type lineReader struct {
	br      *bufio.Reader
	long    []byte // copy of the kept head of an over-long line
	pending error  // error seen while returning a final partial line
}

func newLineReader(r io.Reader, size int) *lineReader {
	return &lineReader{br: bufio.NewReaderSize(r, size)}
}

// next returns the next line without its trailing newline, valid until the
// following call, and how many bytes of an over-long line were discarded.
// A final line without newline is returned before the stream error (io.EOF
// at the end of the stream).
func (lr *lineReader) next() (line []byte, discarded int, err error) {
	if lr.pending != nil {
		err, lr.pending = lr.pending, nil
		return nil, 0, err
	}
	line, err = lr.br.ReadSlice('\n')
	switch {
	case err == nil:
		return line[:len(line)-1], 0, nil
	case errors.Is(err, bufio.ErrBufferFull):
		lr.long = append(lr.long[:0], line...)
		for {
			chunk, cerr := lr.br.ReadSlice('\n')
			if cerr == nil {
				discarded += len(chunk) - 1
				break
			}
			discarded += len(chunk)
			if !errors.Is(cerr, bufio.ErrBufferFull) {
				lr.pending = cerr
				break
			}
		}
		return lr.long, discarded, nil
	default:
		if len(line) > 0 {
			lr.pending = err
			return line, 0, nil
		}
		return nil, 0, err
	}
}

// cleanText sanitizes the text of a line, cutting it at maxBytes (on a
// UTF-8 boundary) and appending a marker when bytes were dropped.
func cleanText(text []byte, discarded, maxBytes int) string {
	if len(text) > maxBytes {
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		discarded += len(text) - cut
		text = text[:cut]
	}
	s := Sanitize(text)
	if discarded > 0 {
		s += fmt.Sprintf(" … [%d bytes truncated]", discarded)
	}
	return s
}
