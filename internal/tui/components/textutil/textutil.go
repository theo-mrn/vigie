// Package textutil holds width-aware string helpers shared by components:
// truncation with an ellipsis, padding and fitting blocks to exact sizes.
// Plain-text helpers use go-runewidth; styled-text helpers are ANSI-aware.
package textutil

import (
	"strings"

	"github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"
)

// Width is the display width of a plain string (East Asian wide runes count 2).
func Width(s string) int { return runewidth.StringWidth(s) }

// StyledWidth is the display width of a string that may contain ANSI escapes.
func StyledWidth(s string) int { return ansi.StringWidth(s) }

// Truncate cuts a plain string to at most w cells, ending with ellipsis when cut.
func Truncate(s string, w int, ellipsis string) string {
	if w <= 0 {
		return ""
	}
	if isASCII(s) {
		if len(s) <= w {
			return s
		}
		ew := Width(ellipsis)
		if w <= ew {
			return s[:w]
		}
		return s[:w-ew] + ellipsis
	}
	if runewidth.StringWidth(s) <= w {
		return s
	}
	ew := Width(ellipsis)
	if w <= ew {
		return runewidth.Truncate(s, w, "")
	}
	return runewidth.Truncate(s, w, ellipsis)
}

// Pad pads a plain string with spaces to exactly w cells (truncating if needed).
// right aligns the text to the right.
func Pad(s string, w int, right bool, ellipsis string) string {
	s = Truncate(s, w, ellipsis)
	gap := w - Width(s)
	if gap <= 0 {
		return s
	}
	if right {
		return strings.Repeat(" ", gap) + s
	}
	return s + strings.Repeat(" ", gap)
}

// TruncateStyled cuts a styled string to at most w cells.
func TruncateStyled(s string, w int, ellipsis string) string {
	if w <= 0 {
		return ""
	}
	if ansi.StringWidth(s) <= w {
		return s
	}
	return ansi.Truncate(s, w, ellipsis)
}

// PadStyled pads a styled string with spaces to exactly w cells.
func PadStyled(s string, w int) string {
	s = TruncateStyled(s, w, "")
	if gap := w - ansi.StringWidth(s); gap > 0 {
		return s + strings.Repeat(" ", gap)
	}
	return s
}

// Fit makes a styled block exactly w×h: lines are padded or cut, missing
// lines are blank, extra lines are dropped.
func Fit(block string, w, h int) string {
	if h <= 0 || w <= 0 {
		return ""
	}
	lines := strings.Split(block, "\n")
	if len(lines) > h {
		lines = lines[:h]
	}
	var b strings.Builder
	b.Grow((w + 1) * h)
	for i := 0; i < h; i++ {
		if i > 0 {
			b.WriteByte('\n')
		}
		if i < len(lines) {
			b.WriteString(PadStyled(lines[i], w))
		} else {
			b.WriteString(strings.Repeat(" ", w))
		}
	}
	return b.String()
}

// Lines splits a block into exactly h lines of width w (see Fit).
func Lines(block string, w, h int) []string {
	return strings.Split(Fit(block, w, h), "\n")
}

// Center centers a plain string in w cells.
func Center(s string, w int) string {
	s = Truncate(s, w, "…")
	gap := w - Width(s)
	if gap <= 0 {
		return s
	}
	l := gap / 2
	return strings.Repeat(" ", l) + s + strings.Repeat(" ", gap-l)
}

// Wrap soft-wraps plain text at w cells, breaking on spaces when possible.
func Wrap(s string, w int) []string {
	if w <= 0 {
		return nil
	}
	var out []string
	for _, para := range strings.Split(s, "\n") {
		if para == "" {
			out = append(out, "")
			continue
		}
		wrapped := ansi.Wordwrap(para, w, " ")
		for _, l := range strings.Split(wrapped, "\n") {
			out = append(out, ansi.Hardwrap(l, w, true))
		}
	}
	var final []string
	for _, l := range out {
		final = append(final, strings.Split(l, "\n")...)
	}
	return final
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 || s[i] < 0x20 {
			return false
		}
	}
	return true
}

// Clean makes untrusted one-line text (plugin output) safe to draw: escape
// sequences are removed, tabs and newlines become spaces, and C0/C1
// controls and bidirectional overrides are dropped (plugin-protocol §10.5;
// the engine sanitizes too, the UI does not rely on it).
func Clean(s string) string {
	if s == "" {
		return s
	}
	s = ansi.Strip(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\t' || r == '\n' || r == '\r':
			b.WriteByte(' ')
		case r < 0x20 || (r >= 0x7f && r <= 0x9f):
		case r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069, r == 0x200e, r == 0x200f, r == 0x061c:
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
