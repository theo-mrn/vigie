// Package sparkline draws a series as a tiny chart: one sample per column,
// len(levels) steps per row (block characters ▁…█, or an ASCII ramp when
// the terminal has no Unicode). Charts start at zero so heights compare
// honestly; the newest sample is the rightmost column.
package sparkline

import (
	"math"
	"strings"
)

// Render returns h lines of exactly w cells drawing the last w values
// (oldest first) scaled to [0, maxV]; fewer values are right-aligned. A
// positive value always shows at least the lowest level. levels are the
// glyphs of one row, lowest first, each one cell wide.
func Render(values []float64, w, h int, maxV float64, levels []string) []string {
	if w <= 0 || h <= 0 || len(levels) == 0 {
		return nil
	}
	if len(values) > w {
		values = values[len(values)-w:]
	}
	pad := w - len(values)
	steps := h * len(levels)
	if maxV <= 0 {
		for _, v := range values {
			maxV = max(maxV, v)
		}
	}
	lvl := make([]int, len(values))
	for i, v := range values {
		if v <= 0 || maxV <= 0 || math.IsNaN(v) {
			continue
		}
		l := int(math.Round(v / maxV * float64(steps)))
		lvl[i] = min(max(l, 1), steps)
	}
	full := levels[len(levels)-1]
	out := make([]string, h)
	for r := range out {
		var b strings.Builder
		b.WriteString(strings.Repeat(" ", pad))
		base := (h - 1 - r) * len(levels) // levels below this row
		for _, l := range lvl {
			switch c := l - base; {
			case c <= 0:
				b.WriteByte(' ')
			case c >= len(levels):
				b.WriteString(full)
			default:
				b.WriteString(levels[c-1])
			}
		}
		out[r] = b.String()
	}
	return out
}

// Scale returns a chart maximum for values: their peak plus 10% headroom,
// at least floor (so a flat idle series does not fill the chart).
func Scale(values []float64, floor float64) float64 {
	peak := 0.0
	for _, v := range values {
		peak = max(peak, v)
	}
	return max(peak*1.1, floor)
}
