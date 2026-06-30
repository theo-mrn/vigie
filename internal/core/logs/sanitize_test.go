package logs

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestSplitTimestamp(t *testing.T) {
	want := time.Date(2026, 12, 6, 10, 0, 1, 123456789, time.UTC)
	tests := []struct {
		in, rest string
		t        time.Time
	}{
		{"2026-12-06T10:00:01.123456789Z hello world", "hello world", want},
		{"2026-12-06T10:00:01.123456789Z ", "", want},
		{"2026-12-06T11:00:01.123456789+01:00 x", "x", want},
		{"2026-12-06T10:00:01Z x", "x", want.Truncate(time.Second)},
		{"no timestamp here", "no timestamp here", time.Time{}},
		{"2026-13-06T10:00:01Z bad month", "2026-13-06T10:00:01Z bad month", time.Time{}},
		{"", "", time.Time{}},
		{"short x", "short x", time.Time{}},
	}
	for _, tt := range tests {
		ts, rest := SplitTimestamp([]byte(tt.in))
		if !ts.Equal(tt.t) || string(rest) != tt.rest {
			t.Errorf("SplitTimestamp(%q) = %v, %q; want %v, %q", tt.in, ts, rest, tt.t, tt.rest)
		}
	}
}

func TestSanitize(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"plain", "GET /healthz 200", "GET /healthz 200"},
		{"tab kept", "a\tb", "a\tb"},
		{"colors", "\x1b[31mERROR\x1b[0m done", "ERROR done"},
		{"256 colors", "\x1b[38;5;196mred\x1b[m", "red"},
		{"cursor and clear", "\x1b[2J\x1b[H\x1b[?25lhidden", "hidden"},
		{"osc title bel", "\x1b]0;pwned\x07after", "after"},
		{"osc title st", "\x1b]2;pwned\x1b\\after", "after"},
		{"osc 8 hyperlink", "\x1b]8;;https://evil\x1b\\click\x1b]8;;\x1b\\", "click"},
		{"osc 52 clipboard", "\x1b]52;c;ZXZpbA==\x07x", "x"},
		{"unterminated osc", "ok\x1b]0;title never ends", "ok"},
		{"dcs", "\x1bPq#0;2;0;0;0\x1b\\img", "img"},
		{"two-byte escapes", "\x1bc\x1b7a\x1b8b\x1b(Bc", "abc"},
		{"lone esc at end", "abc\x1b", "abc"},
		{"c1 csi", "\u009b31mred", "red"},
		{"c1 osc", "\u009d0;t\u009cafter", "after"},
		{"c0 controls", "a\rb\x07c\x08d\x00e\x7f", "abcde"},
		{"invalid utf8", "caf\xe9 \xff", "caf� �"},
		{"raw 8-bit csi", "\x9b31mx", "�31mx"},
		{"unicode kept", "héllo 世界 🚀", "héllo 世界 🚀"},
		{"bidi override", "user\u202egnp.exe", "usergnp.exe"},
		{"replacement char kept", "a�b", "a�b"},
	}
	for _, tt := range tests {
		got := Sanitize([]byte(tt.in))
		if got != tt.want {
			t.Errorf("%s: Sanitize(%q) = %q, want %q", tt.name, tt.in, got, tt.want)
		}
		if strings.ContainsAny(got, "\x1b\u009b\u009d\r\x07") || !utf8.ValidString(got) {
			t.Errorf("%s: unsafe output %q", tt.name, got)
		}
	}
}

func FuzzSanitize(f *testing.F) {
	for _, s := range []string{"\x1b[31mx", "\x1b]0;t\x07", "\u009b1m", "caf\xe9", "a\tb"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		got := Sanitize(b)
		if !utf8.ValidString(got) {
			t.Fatalf("invalid UTF-8 %q", got)
		}
		for _, r := range got {
			if (r < 0x20 && r != '\t') || r == 0x7f || (r >= 0x80 && r <= 0x9f) || isBidiControl(r) {
				t.Fatalf("control %U in %q", r, got)
			}
		}
	})
}

func readAll(t *testing.T, in string, size, maxBytes int) []string {
	t.Helper()
	lr := newLineReader(strings.NewReader(in), size)
	var out []string
	for {
		line, discarded, err := lr.next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, cleanText(line, discarded, maxBytes))
	}
}

func TestLineReader(t *testing.T) {
	got := readAll(t, "a\nb\r\n\nlast", 64, 64)
	if strings.Join(got, "|") != "a|b||last" {
		t.Fatalf("lines = %q", got)
	}
	long := strings.Repeat("x", 100)
	got = readAll(t, "short\n"+long+"\nafter\n", 32, 32)
	if len(got) != 3 || got[0] != "short" || got[2] != "after" {
		t.Fatalf("lines = %q", got)
	}
	if want := strings.Repeat("x", 32) + " … [68 bytes truncated]"; got[1] != want {
		t.Fatalf("long line = %q, want %q", got[1], want)
	}
	// An over-long final line without newline.
	got = readAll(t, long, 16, 16)
	if len(got) != 1 || !strings.HasSuffix(got[0], "[84 bytes truncated]") {
		t.Fatalf("lines = %q", got)
	}
}

func TestCleanTextRuneBoundary(t *testing.T) {
	got := cleanText([]byte("ééé"), 0, 3) // é is 2 bytes: cut after the first
	if got != "é … [4 bytes truncated]" {
		t.Fatalf("got %q", got)
	}
}

func BenchmarkSanitizeClean(b *testing.B) {
	line := []byte(strings.Repeat("GET /api/v1/items 200 12ms ", 5))
	b.ReportAllocs()
	for b.Loop() {
		_ = Sanitize(line)
	}
}

func BenchmarkSanitizeANSI(b *testing.B) {
	line := []byte(strings.Repeat("\x1b[32mINFO\x1b[0m GET /api/v1/items 200 ", 4))
	b.ReportAllocs()
	for b.Loop() {
		_ = Sanitize(line)
	}
}
