package protocol

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
)

// DefaultMaxMessageSize is the maximum size of a message body: 4 MiB.
const DefaultMaxMessageSize = 4 << 20

// MaxHeaderSize bounds the header section of a frame (all header lines and
// the blank line). Real headers are a few dozen bytes.
const MaxHeaderSize = 1024

// Frame errors. Both are fatal for the connection: the stream can no longer
// be trusted to be in sync.
var (
	// ErrMessageTooLarge reports a frame whose Content-Length exceeds the
	// limit, or an outgoing message that would exceed it (in which case
	// nothing is written and the connection stays usable).
	ErrMessageTooLarge = errors.New("protocol: message exceeds the size limit")
	// ErrInvalidFrame reports a malformed header section.
	ErrInvalidFrame = errors.New("protocol: invalid frame")
)

// Accepted values of the optional Content-Type header (compared
// case-insensitively, after removing spaces).
var acceptedContentTypes = map[string]bool{
	"application/vscode-jsonrpc;charset=utf-8": true,
	"application/vscode-jsonrpc;charset=utf8":  true,
	"application/vscode-jsonrpc":               true,
	"application/json":                         true,
	"application/json;charset=utf-8":           true,
	"application/json;charset=utf8":            true,
}

// Reader reads LSP-style frames:
//
//	Content-Length: 52\r\n
//	\r\n
//	{"jsonrpc":"2.0","id":1,"method":"shutdown"}
//
// Header parsing is strict: every line ends with CRLF, header names are
// case-insensitive, Content-Length is required exactly once and is a plain
// decimal number, Content-Type is optional and must name JSON-RPC over
// UTF-8, any other header is an error, and the header section is at most
// [MaxHeaderSize] bytes. A Reader is not safe for concurrent use.
type Reader struct {
	r   *bufio.Reader
	max int
}

// NewReader returns a Reader over r accepting bodies of at most maxSize
// bytes ([DefaultMaxMessageSize] when maxSize <= 0).
func NewReader(r io.Reader, maxSize int) *Reader {
	if maxSize <= 0 {
		maxSize = DefaultMaxMessageSize
	}
	return &Reader{r: bufio.NewReaderSize(r, 4096), max: maxSize}
}

// ReadFrame reads the next frame and returns its body. It returns io.EOF
// when the stream ends cleanly between two frames, io.ErrUnexpectedEOF
// when it ends inside a frame, and an error wrapping [ErrInvalidFrame] or
// [ErrMessageTooLarge] for invalid frames. Errors other than io.EOF leave
// the stream out of sync: the caller must close the connection.
func (r *Reader) ReadFrame() ([]byte, error) {
	length, err := r.readHeader()
	if err != nil {
		return nil, err
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(r.r, body); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, fmt.Errorf("protocol: read body: %w", err)
	}
	return body, nil
}

// ReadMessage reads the next frame and decodes it with [DecodeMessage].
// A frame error is returned as is; a decoding error is returned as an
// [*Error] together with the request ID when it could be read (the
// connection remains usable).
func (r *Reader) ReadMessage() (*Message, ID, error) {
	body, err := r.ReadFrame()
	if err != nil {
		return nil, ID{}, err
	}
	return DecodeMessage(body)
}

func (r *Reader) readHeader() (int, error) {
	var (
		budget    = MaxHeaderSize
		length    = -1
		sawType   bool
		firstByte = true
	)
	for {
		line, err := r.readLine(&budget)
		if err != nil {
			if errors.Is(err, io.EOF) {
				if firstByte && line == "" {
					return 0, io.EOF
				}
				return 0, io.ErrUnexpectedEOF
			}
			return 0, err
		}
		firstByte = false
		if line == "" {
			if length < 0 {
				return 0, fmt.Errorf("%w: missing Content-Length", ErrInvalidFrame)
			}
			return length, nil
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok || name == "" || strings.ContainsAny(name, " \t") {
			return 0, fmt.Errorf("%w: malformed header line %q", ErrInvalidFrame, clip(line))
		}
		value = strings.Trim(value, " \t")
		switch strings.ToLower(name) {
		case "content-length":
			if length >= 0 {
				return 0, fmt.Errorf("%w: duplicate Content-Length", ErrInvalidFrame)
			}
			n, err := parseLength(value)
			if err != nil {
				return 0, err
			}
			if n > r.max {
				return 0, fmt.Errorf("%w: Content-Length %d > %d", ErrMessageTooLarge, n, r.max)
			}
			length = n
		case "content-type":
			if sawType {
				return 0, fmt.Errorf("%w: duplicate Content-Type", ErrInvalidFrame)
			}
			sawType = true
			ct := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(value, " ", ""), "\t", ""))
			if !acceptedContentTypes[ct] {
				return 0, fmt.Errorf("%w: unsupported Content-Type %q", ErrInvalidFrame, clip(value))
			}
		default:
			return 0, fmt.Errorf("%w: unknown header %q", ErrInvalidFrame, clip(name))
		}
	}
}

// readLine reads one CRLF-terminated line within the remaining header
// budget and returns it without the CRLF.
func (r *Reader) readLine(budget *int) (string, error) {
	var buf []byte
	for {
		if *budget <= 0 {
			return "", fmt.Errorf("%w: header section larger than %d bytes", ErrInvalidFrame, MaxHeaderSize)
		}
		b, err := r.r.ReadByte()
		if err != nil {
			return string(buf), err
		}
		*budget--
		switch b {
		case '\r':
			if *budget <= 0 {
				return "", fmt.Errorf("%w: header section larger than %d bytes", ErrInvalidFrame, MaxHeaderSize)
			}
			nb, err := r.r.ReadByte()
			if err != nil {
				if errors.Is(err, io.EOF) {
					return "", io.ErrUnexpectedEOF
				}
				return "", err
			}
			*budget--
			if nb != '\n' {
				return "", fmt.Errorf("%w: CR not followed by LF", ErrInvalidFrame)
			}
			return string(buf), nil
		case '\n':
			return "", fmt.Errorf("%w: bare LF in header (lines end with CRLF)", ErrInvalidFrame)
		default:
			if (b < 0x20 && b != '\t') || b == 0x7f {
				return "", fmt.Errorf("%w: control byte 0x%02x in header", ErrInvalidFrame, b)
			}
			buf = append(buf, b)
		}
	}
}

func parseLength(v string) (int, error) {
	if v == "" || len(v) > 10 {
		return 0, fmt.Errorf("%w: invalid Content-Length %q", ErrInvalidFrame, clip(v))
	}
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return 0, fmt.Errorf("%w: invalid Content-Length %q", ErrInvalidFrame, clip(v))
		}
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%w: invalid Content-Length %q", ErrInvalidFrame, clip(v))
	}
	return n, nil
}

func clip(s string) string {
	if len(s) > 40 {
		return s[:40] + "…"
	}
	return s
}

// Writer writes LSP-style frames. It is safe for concurrent use: each frame
// is written with a single Write call under a mutex, so frames from
// concurrent writers never interleave.
type Writer struct {
	mu  sync.Mutex
	w   io.Writer
	max int
}

// NewWriter returns a Writer over w refusing bodies larger than maxSize
// bytes ([DefaultMaxMessageSize] when maxSize <= 0).
func NewWriter(w io.Writer, maxSize int) *Writer {
	if maxSize <= 0 {
		maxSize = DefaultMaxMessageSize
	}
	return &Writer{w: w, max: maxSize}
}

// WriteFrame writes body as one frame. A body larger than the limit is
// refused with [ErrMessageTooLarge] and nothing is written.
func (w *Writer) WriteFrame(body []byte) error {
	if len(body) > w.max {
		return fmt.Errorf("%w: %d > %d bytes", ErrMessageTooLarge, len(body), w.max)
	}
	var buf bytes.Buffer
	buf.Grow(len(body) + 32)
	buf.WriteString("Content-Length: ")
	buf.WriteString(strconv.Itoa(len(body)))
	buf.WriteString("\r\n\r\n")
	buf.Write(body)
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, err := w.w.Write(buf.Bytes()); err != nil {
		return fmt.Errorf("protocol: write frame: %w", err)
	}
	return nil
}

// WriteMessage encodes m and writes it as one frame.
func (w *Writer) WriteMessage(m *Message) error {
	body, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("protocol: encode message: %w", err)
	}
	return w.WriteFrame(body)
}
