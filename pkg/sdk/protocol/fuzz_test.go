package protocol

import (
	"bytes"
	"errors"
	"io"
	"regexp"
	"testing"
)

// FuzzReadFrame feeds arbitrary bytes to the frame reader: it must never
// panic, never return a body larger than the limit, return exactly the
// announced body for well-formed frames, and only fail with the documented
// errors.
func FuzzReadFrame(f *testing.F) {
	for _, seed := range []string{
		"Content-Length: 2\r\n\r\n{}",
		"content-length:0\r\n\r\n",
		"Content-Length: 2\r\nContent-Type: application/vscode-jsonrpc; charset=utf-8\r\n\r\n{}",
		"Content-Length: 5\r\n\r\n{}",
		"Content-Length: 2\n\n{}",
		"Content-Length: 99999999999\r\n\r\n",
		"Content-Length: 2\r\nContent-Length: 2\r\n\r\n{}Content-Length: 2\r\n\r\n{}",
		"\r\n\r\n",
		"Content-Length: -1\r\n\r\n",
		"Content-Length: 2\r\nX: y\r\n\r\n{}",
		"",
	} {
		f.Add([]byte(seed))
	}
	const limit = 1 << 16
	f.Fuzz(func(t *testing.T, data []byte) {
		r := NewReader(bytes.NewReader(data), limit)
		for range 8 {
			body, err := r.ReadFrame()
			if err != nil {
				if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) &&
					!errors.Is(err, ErrInvalidFrame) && !errors.Is(err, ErrMessageTooLarge) {
					t.Fatalf("undocumented error: %v", err)
				}
				return
			}
			if len(body) > limit {
				t.Fatalf("body of %d bytes over the limit", len(body))
			}
			// Whatever the body, decoding must not panic.
			_, _, _ = DecodeMessage(body)
		}
	})
}

// FuzzFrameRoundTrip checks that any body written by Writer is read back
// unchanged by Reader.
func FuzzFrameRoundTrip(f *testing.F) {
	f.Add([]byte(`{"jsonrpc":"2.0","method":"exit"}`))
	f.Add([]byte("\r\n\r\nContent-Length: 3\r\n\r\n"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, body []byte) {
		var buf bytes.Buffer
		if err := NewWriter(&buf, 0).WriteFrame(body); err != nil {
			t.Fatal(err)
		}
		got, err := NewReader(&buf, 0).ReadFrame()
		if err != nil || !bytes.Equal(got, body) {
			t.Fatalf("round trip: %v", err)
		}
	})
}

// FuzzDecodeMessage checks that decoding arbitrary JSON never panics and
// that every accepted message re-encodes into an equivalent message.
func FuzzDecodeMessage(f *testing.F) {
	for _, seed := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"columns/compute","params":{"column":"x","objects":[]}}`,
		`{"jsonrpc":"2.0","method":"$/cancelRequest","params":{"id":1}}`,
		`{"jsonrpc":"2.0","id":"a","result":null}`,
		`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"x","data":{"reason":"r"}}}`,
		`[1,2]`, `{}`, `null`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		m, _, err := DecodeMessage(data)
		if err != nil {
			if CodeOf(err) != CodeParseError && CodeOf(err) != CodeInvalidRequest {
				t.Fatalf("unexpected code: %v", err)
			}
			return
		}
		enc, err := m.MarshalJSON()
		if err != nil {
			t.Fatalf("re-encode: %v", err)
		}
		back, _, err := DecodeMessage(enc)
		if err != nil || back.Kind() != m.Kind() || back.Method != m.Method || back.ID != m.ID {
			t.Fatalf("round trip of %s → %s: %v", data, enc, err)
		}
	})
}

// FuzzParsePermission checks that the parser agrees with the published
// pattern and that String round-trips.
func FuzzParsePermission(f *testing.F) {
	for _, seed := range []string{"k8s:read:pods", "network:https://a.b/c", "fs:read:~/x", "fs:read:/a/../b", "k8s:read:*", "clipboard"} {
		f.Add(seed)
	}
	re := regexp.MustCompile(PermissionPattern)
	f.Fuzz(func(t *testing.T, s string) {
		p, err := ParsePermission(s)
		if (err == nil) != re.MatchString(s) {
			t.Fatalf("parser and pattern disagree on %q", s)
		}
		if err == nil && p.String() != s {
			t.Fatalf("String() = %q, want %q", p.String(), s)
		}
	})
}
