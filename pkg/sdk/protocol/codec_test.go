package protocol

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
)

func frame(body string) string {
	return fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body)
}

func TestReaderReadsConsecutiveFrames(t *testing.T) {
	in := frame(`{"a":1}`) + frame(`{"b":2}`) + frame("")
	r := NewReader(strings.NewReader(in), 0)
	for _, want := range []string{`{"a":1}`, `{"b":2}`, ""} {
		got, err := r.ReadFrame()
		if err != nil {
			t.Fatalf("ReadFrame: %v", err)
		}
		if string(got) != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	if _, err := r.ReadFrame(); !errors.Is(err, io.EOF) {
		t.Fatalf("want io.EOF at end, got %v", err)
	}
}

func TestReaderPartialReads(t *testing.T) {
	in := frame(`{"jsonrpc":"2.0","method":"exit"}`) + frame(`{"x":"`+strings.Repeat("é", 3000)+`"}`)
	for name, src := range map[string]io.Reader{
		"one-byte": iotest.OneByteReader(strings.NewReader(in)),
		"half":     iotest.HalfReader(strings.NewReader(in)),
		"data-err": iotest.DataErrReader(strings.NewReader(in)),
	} {
		t.Run(name, func(t *testing.T) {
			r := NewReader(src, 0)
			for i := range 2 {
				if _, err := r.ReadFrame(); err != nil {
					t.Fatalf("frame %d: %v", i, err)
				}
			}
			if _, err := r.ReadFrame(); !errors.Is(err, io.EOF) {
				t.Fatalf("want io.EOF, got %v", err)
			}
		})
	}
}

func TestReaderAcceptedHeaders(t *testing.T) {
	for name, in := range map[string]string{
		"lower-case name":   "content-length: 2\r\n\r\n{}",
		"spaces":            "Content-Length:   2  \r\n\r\n{}",
		"no space":          "Content-Length:2\r\n\r\n{}",
		"lsp content-type":  "Content-Length: 2\r\nContent-Type: application/vscode-jsonrpc; charset=utf-8\r\n\r\n{}",
		"json content-type": "Content-Type: application/json\r\nContent-Length: 2\r\n\r\n{}",
		"utf8 spelling":     "Content-Length: 2\r\ncontent-type: Application/VSCode-JSONRPC;charset=UTF8\r\n\r\n{}",
	} {
		t.Run(name, func(t *testing.T) {
			got, err := NewReader(strings.NewReader(in), 0).ReadFrame()
			if err != nil || string(got) != "{}" {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}

func TestReaderRejectsInvalidFrames(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want error
	}{
		{"missing length", "Content-Type: application/json\r\n\r\n{}", ErrInvalidFrame},
		{"duplicate length", "Content-Length: 2\r\nContent-Length: 2\r\n\r\n{}", ErrInvalidFrame},
		{"duplicate type", "Content-Length: 2\r\nContent-Type: application/json\r\nContent-Type: application/json\r\n\r\n{}", ErrInvalidFrame},
		{"signed length", "Content-Length: +2\r\n\r\n{}", ErrInvalidFrame},
		{"negative length", "Content-Length: -2\r\n\r\n{}", ErrInvalidFrame},
		{"hex length", "Content-Length: 0x2\r\n\r\n{}", ErrInvalidFrame},
		{"empty length", "Content-Length: \r\n\r\n{}", ErrInvalidFrame},
		{"huge digits", "Content-Length: 99999999999\r\n\r\n{}", ErrInvalidFrame},
		{"too large", "Content-Length: 4194305\r\n\r\n", ErrMessageTooLarge},
		{"unknown header", "Content-Length: 2\r\nX-Foo: bar\r\n\r\n{}", ErrInvalidFrame},
		{"bad content type", "Content-Length: 2\r\nContent-Type: text/plain\r\n\r\n{}", ErrInvalidFrame},
		{"bare LF", "Content-Length: 2\n\n{}", ErrInvalidFrame},
		{"CR without LF", "Content-Length: 2\r\r\n\r\n{}", ErrInvalidFrame},
		{"no colon", "Content-Length 2\r\n\r\n{}", ErrInvalidFrame},
		{"space in name", "Content Length: 2\r\n\r\n{}", ErrInvalidFrame},
		{"empty name", ": 2\r\n\r\n{}", ErrInvalidFrame},
		{"control byte", "Content-Length: 2\x00\r\n\r\n{}", ErrInvalidFrame},
		{"leading blank line", "\r\nContent-Length: 2\r\n\r\n{}", ErrInvalidFrame},
		{"header too long", "Content-Length: 2\r\n" + strings.Repeat("X", MaxHeaderSize) + "\r\n\r\n{}", ErrInvalidFrame},
		{"eof in header", "Content-Length: 2\r\n", io.ErrUnexpectedEOF},
		{"eof in header line", "Content-Len", io.ErrUnexpectedEOF},
		{"eof after CR", "Content-Length: 2\r", io.ErrUnexpectedEOF},
		{"eof in body", "Content-Length: 10\r\n\r\n{}", io.ErrUnexpectedEOF},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewReader(strings.NewReader(tc.in), 0).ReadFrame()
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestReaderCustomLimit(t *testing.T) {
	r := NewReader(strings.NewReader(frame("12345")), 4)
	if _, err := r.ReadFrame(); !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("want ErrMessageTooLarge, got %v", err)
	}
	r = NewReader(strings.NewReader(frame("1234")), 4)
	if _, err := r.ReadFrame(); err != nil {
		t.Fatalf("a body at the limit must pass: %v", err)
	}
}

func TestWriterRefusesOversizeWithoutWriting(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf, 4)
	if err := w.WriteFrame([]byte("12345")); !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("want ErrMessageTooLarge, got %v", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("nothing must be written, got %q", buf.String())
	}
	if err := w.WriteFrame([]byte("1234")); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "Content-Length: 4\r\n\r\n1234" {
		t.Fatalf("got %q", buf.String())
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestWriterReportsWriteErrors(t *testing.T) {
	if err := NewWriter(failingWriter{}, 0).WriteFrame([]byte("{}")); err == nil {
		t.Fatal("want an error")
	}
}

// syncBuffer is a bytes.Buffer whose Write calls are recorded one by one, to
// prove frames are written atomically.
type syncBuffer struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	writes int
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes++
	return s.buf.Write(p)
}

func TestWriterConcurrentWritesNeverInterleave(t *testing.T) {
	var sb syncBuffer
	w := NewWriter(&sb, 0)
	const writers, perWriter = 16, 50
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			for j := range perWriter {
				msg, _ := NewNotification("test/n", map[string]any{"w": i, "j": j, "pad": strings.Repeat("x", (i*j)%300)})
				if err := w.WriteMessage(msg); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if sb.writes != writers*perWriter {
		t.Fatalf("each frame must be one Write call: %d writes", sb.writes)
	}
	r := NewReader(&sb.buf, 0)
	seen := map[string]bool{}
	for range writers * perWriter {
		m, _, err := r.ReadMessage()
		if err != nil {
			t.Fatalf("ReadMessage: %v", err)
		}
		seen[string(m.Params)] = true
	}
	if len(seen) != writers*perWriter {
		t.Fatalf("got %d distinct messages", len(seen))
	}
	if _, err := r.ReadFrame(); !errors.Is(err, io.EOF) {
		t.Fatalf("trailing data: %v", err)
	}
}
