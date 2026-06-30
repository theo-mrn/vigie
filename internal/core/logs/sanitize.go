package logs

import (
	"bytes"
	"strings"
	"time"
	"unicode/utf8"
)

// timestampMaxLen bounds the RFC3339Nano prefix the API server adds when
// Timestamps is requested ("2026-01-02T15:04:05.123456789+00:00 ").
const timestampMaxLen = 40

// SplitTimestamp parses the RFC3339Nano timestamp the API server prepends to
// each line (PodLogOptions.Timestamps) and returns it with the rest of the
// line. When the line has no valid timestamp, t is zero and rest is line.
func SplitTimestamp(line []byte) (t time.Time, rest []byte) {
	limit := min(len(line), timestampMaxLen)
	sp := bytes.IndexByte(line[:limit], ' ')
	if sp < len("2006-01-02T15:04:05Z") {
		return time.Time{}, line
	}
	t, err := time.Parse(time.RFC3339Nano, string(line[:sp]))
	if err != nil {
		return time.Time{}, line
	}
	return t, line[sp+1:]
}

// Sanitize makes container output safe to print in a terminal (no terminal
// injection, ARCHITECTURE.md §9.6 spirit):
//   - ANSI/VT escape sequences are removed: CSI (colors, cursor moves), OSC
//     (window title, hyperlinks, clipboard), DCS/SOS/PM/APC strings and
//     two-byte escapes, in their 7-bit (ESC …) and UTF-8 C1 (U+009B …) forms;
//   - other C0/C1 control characters and DEL are dropped (tab is kept);
//   - Unicode bidirectional overrides/isolates are dropped (no visual
//     spoofing of the surrounding text);
//   - invalid UTF-8 bytes become U+FFFD.
//
// Colors from containers are therefore not rendered: the UI applies its own.
func Sanitize(b []byte) string {
	if isClean(b) {
		return string(b)
	}
	var sb strings.Builder
	sb.Grow(len(b))
	for i := 0; i < len(b); {
		c := b[i]
		switch {
		case c == 0x1b:
			i = skipEscape(b, i+1)
		case c == '\t' || (c >= 0x20 && c < 0x7f):
			sb.WriteByte(c)
			i++
		case c < 0x80: // C0 controls (CR, BEL, BS…) and DEL
			i++
		default:
			r, size := utf8.DecodeRune(b[i:])
			switch {
			case r == utf8.RuneError && size <= 1:
				sb.WriteRune(utf8.RuneError)
				i++
			case r >= 0x80 && r <= 0x9f: // C1 controls
				i = skipC1(b, r, i+size)
			case isBidiControl(r):
				i += size
			default:
				sb.Write(b[i : i+size])
				i += size
			}
		}
	}
	return sb.String()
}

// isClean reports whether b is printable ASCII (plus tab): the fast path.
func isClean(b []byte) bool {
	for _, c := range b {
		if (c < 0x20 && c != '\t') || c >= 0x7f {
			return false
		}
	}
	return true
}

func isBidiControl(r rune) bool {
	return (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) || r == 0x200e || r == 0x200f || r == 0x061c
}

// skipEscape skips an escape sequence whose ESC is just before b[i] and
// returns the index after it.
func skipEscape(b []byte, i int) int {
	if i >= len(b) {
		return i
	}
	switch c := b[i]; {
	case c == '[':
		return skipCSI(b, i+1)
	case c == ']' || c == 'P' || c == 'X' || c == '^' || c == '_':
		return skipString(b, i+1)
	case c >= 0x20 && c <= 0x2f: // intermediates, then a final byte
		for i < len(b) && b[i] >= 0x20 && b[i] <= 0x2f {
			i++
		}
		if i < len(b) && b[i] >= 0x30 && b[i] <= 0x7e {
			i++
		}
		return i
	case c >= 0x30 && c <= 0x7e: // two-byte escape (ESC c, ESC 7…)
		return i + 1
	default: // lone ESC
		return i
	}
}

// skipC1 skips a C1 control (already decoded as r, ending before b[i]) and
// the sequence it introduces.
func skipC1(b []byte, r rune, i int) int {
	switch r {
	case 0x9b: // CSI
		return skipCSI(b, i)
	case 0x90, 0x98, 0x9d, 0x9e, 0x9f: // DCS, SOS, OSC, PM, APC
		return skipString(b, i)
	default:
		return i
	}
}

// skipCSI skips the parameters, intermediates and final byte of a CSI
// sequence. A malformed sequence stops at the first unexpected byte.
func skipCSI(b []byte, i int) int {
	for i < len(b) && b[i] >= 0x20 && b[i] <= 0x3f {
		i++
	}
	if i < len(b) && b[i] >= 0x40 && b[i] <= 0x7e {
		i++
	}
	return i
}

// skipString skips a control string up to its terminator (BEL, ESC \ or C1
// ST); an unterminated string runs to the end of the line.
func skipString(b []byte, i int) int {
	for i < len(b) {
		switch {
		case b[i] == 0x07:
			return i + 1
		case b[i] == 0x1b && i+1 < len(b) && b[i+1] == '\\':
			return i + 2
		case b[i] == 0xc2 && i+1 < len(b) && b[i+1] == 0x9c:
			return i + 2
		}
		i++
	}
	return i
}
