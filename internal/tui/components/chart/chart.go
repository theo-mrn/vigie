// Package chart draws a time series of percentages as a multi-row area
// chart with a fixed 0–100% scale (so two charts compare honestly), right
// aligned to "now":
//
//	100%            ▂▃▃▂
//	          ▁▃▅▆▇█████▇▅▄▃▂▂▃▄▅
//	 50% ▂▃▄▅▇███████████████████▆▅▄
//	     ████████████████████████████
//	  0% ████████████████████████████
//	     1h ago          30m       now
//
// Samples are grouped per column over the time window (the average of the
// samples falling in each column), so the chart fills its width whatever
// the sampling interval. A column without a sample holds the previous value
// when the samples around it are close enough (several columns per sample
// on a short window); a longer hole, or the time before the first sample,
// stays empty (a gap, drawn with a faint baseline). The package is pure:
// styles are applied through the Paint functions.
package chart

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/theo-mrn/vigie/internal/tui/components/sparkline"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
)

// Sample is one point of a series: a percentage at a time. NaN means no
// data (the sample is ignored).
type Sample struct {
	Time  time.Time
	Value float64
}

// ASCIILevels are the row glyphs of terminals without Unicode: a light
// ramp that keeps a filled area readable (the theme's ASCII sparkline ramp
// ends with "@", too heavy for a wall of cells).
var ASCIILevels = []string{".", ":", "|"}

// Label geometry: the y axis labels ("100%") and the space after them.
const (
	LabelW   = 4
	labelGap = 1
	// minLabeled is the width under which the y axis is left out.
	minLabeled = 16
)

// Paint holds the styling functions of a chart; nil ones leave the text
// as is.
type Paint struct {
	// Fill styles the top cell of each column: the edge of the area.
	Fill func(string) string
	// Area styles the cells under the edge (Fill when nil).
	Area func(string) string
	// Gap styles the baseline drawn where there is no data.
	Gap func(string) string
	// Axis styles the axis labels.
	Axis func(string) string
}

func (p Paint) fill(s string) string { return apply(p.Fill, s) }
func (p Paint) area(s string) string {
	if p.Area == nil {
		return p.fill(s)
	}
	return p.Area(s)
}
func (p Paint) gap(s string) string  { return apply(p.Gap, s) }
func (p Paint) axis(s string) string { return apply(p.Axis, s) }

func apply(f func(string) string, s string) string {
	if f == nil || s == "" {
		return s
	}
	return f(s)
}

// Spec describes a chart to draw.
type Spec struct {
	// Width is the total width in cells, y axis labels included.
	Width int
	// Rows is the height of the area, without the x axis line.
	Rows int
	// Window is the time span drawn, ending at Now.
	Window time.Duration
	Now    time.Time
	// Levels are the glyphs of one row, lowest first, one cell each.
	Levels []string
	// GapGlyph is drawn on the bottom row where there is no data ("" for
	// none).
	GapGlyph string
	// XAxis adds a line of time labels under the area ("1h ago … now").
	XAxis bool
	// MaxGap is the longest hole between two samples that columns bridge
	// by holding the previous value (0: 2.5 times the median interval).
	MaxGap time.Duration
	Paint  Paint
}

// PlotWidth is the width of the area of a chart w cells wide.
func PlotWidth(w int) int {
	if w >= minLabeled {
		return w - LabelW - labelGap
	}
	return max(0, w)
}

// Render draws the chart: Rows lines (plus the x axis line when asked),
// each exactly Width cells wide.
func Render(samples []Sample, sp Spec) []string {
	if sp.Width <= 0 || sp.Rows <= 0 || len(sp.Levels) == 0 {
		return nil
	}
	pw := PlotWidth(sp.Width)
	labeled := pw != sp.Width
	values := Buckets(samples, pw, sp.Now, sp.Window, sp.MaxGap)
	rows := sparkline.Render(values, pw, sp.Rows, 100, sp.Levels)
	cells := make([][]string, len(rows))
	for r, row := range rows {
		cells[r] = strings.Split(row, "") // one glyph (UTF-8 sequence) per cell
	}
	// top is the row of the edge of each column (len(rows): empty column).
	top := make([]int, pw)
	for c := range top {
		top[c] = len(rows)
		for r := range cells {
			if c < len(cells[r]) && cells[r][c] != " " {
				top[c] = r
				break
			}
		}
	}
	out := make([]string, 0, sp.Rows+1)
	for r := range rows {
		line := ""
		if labeled {
			line = sp.Paint.axis(textutil.Pad(yLabel(r, sp.Rows), LabelW, true, "")) + strings.Repeat(" ", labelGap)
		}
		line += paintRow(cells[r], r, top, values, r == sp.Rows-1, sp)
		out = append(out, line)
	}
	if sp.XAxis {
		line := ""
		if labeled {
			line = strings.Repeat(" ", LabelW+labelGap)
		}
		out = append(out, line+sp.Paint.axis(XAxis(pw, sp.Window)))
	}
	return out
}

// cellKind is how a cell of the area is painted.
type cellKind int

const (
	cellBlank cellKind = iota
	cellGap
	cellEdge
	cellArea
)

// paintRow styles row r of the area: runs of edge cells (the top of each
// column), area cells under them and gap cells of the bottom row.
func paintRow(cells []string, r int, top []int, values []float64, bottom bool, sp Spec) string {
	var b, run strings.Builder
	cur := cellBlank
	flush := func() {
		if run.Len() == 0 {
			return
		}
		switch cur {
		case cellGap:
			b.WriteString(sp.Paint.gap(run.String()))
		case cellEdge:
			b.WriteString(sp.Paint.fill(run.String()))
		case cellArea:
			b.WriteString(sp.Paint.area(run.String()))
		default:
			b.WriteString(run.String())
		}
		run.Reset()
	}
	for i, c := range cells {
		k := cellBlank
		switch {
		case bottom && sp.GapGlyph != "" && i < len(values) && math.IsNaN(values[i]):
			k, c = cellGap, sp.GapGlyph
		case c == " ":
		case i < len(top) && top[i] == r:
			k = cellEdge
		default:
			k = cellArea
		}
		if k != cur {
			flush()
			cur = k
		}
		run.WriteString(c)
	}
	flush()
	return b.String()
}

// yLabel is the axis label of row r of rows (0 = top): 100% on the top
// row, 0% on the bottom one, 50% on the row whose top edge (or middle,
// with an odd count) is half the height, when there is room.
func yLabel(r, rows int) string {
	switch {
	case r == 0 && rows > 1:
		return "100%"
	case r == rows-1:
		return "0%"
	case rows >= 4 && r == rows/2:
		return "50%"
	}
	return ""
}

// XAxis is the time axis of a plot w cells wide over window: "1h ago" on
// the left, "now" on the right and the middle of the window when it fits.
func XAxis(w int, window time.Duration) string {
	if w <= 0 {
		return ""
	}
	left, right := FormatSpan(window)+" ago", "now"
	if textutil.Width(left)+1+textutil.Width(right) > w {
		return textutil.Pad(right, w, true, "")
	}
	line := []byte(left + strings.Repeat(" ", w-len(left)-len(right)) + right)
	mid := FormatSpan(window / 2)
	if at := w/2 - len(mid)/2; at > len(left)+2 && at+len(mid) < w-len(right)-2 {
		copy(line[at:], mid)
	}
	return string(line)
}

// FormatSpan formats a window: "15m", "1h", "1h30m", "2h".
func FormatSpan(d time.Duration) string {
	if d >= time.Minute {
		d = d.Round(time.Minute)
	}
	h, m := int(d.Hours()), int(d.Minutes())%60
	switch {
	case h > 0 && m > 0:
		return fmt.Sprintf("%dh%dm", h, m)
	case h > 0:
		return fmt.Sprintf("%dh", h)
	case m > 0:
		return fmt.Sprintf("%dm", m)
	}
	return fmt.Sprintf("%ds", int(d.Seconds()))
}

// Buckets groups samples (oldest first) into n columns covering the
// window ending at now: each column is the average of its samples, NaN
// when it has none and the hole is not bridged (see Spec.MaxGap). Samples
// outside the window are only used to bridge its edges.
func Buckets(samples []Sample, n int, now time.Time, window time.Duration, maxGap time.Duration) []float64 {
	if n <= 0 {
		return nil
	}
	out := make([]float64, n)
	pts := make([]Sample, 0, len(samples))
	for _, s := range samples {
		if !math.IsNaN(s.Value) && !math.IsInf(s.Value, 0) {
			pts = append(pts, s)
		}
	}
	slices.SortStableFunc(pts, func(a, b Sample) int { return a.Time.Compare(b.Time) })
	if maxGap <= 0 {
		maxGap = autoGap(pts)
	}
	if window <= 0 {
		window = time.Duration(n) * time.Second
	}
	start := now.Add(-window)
	span := float64(window) / float64(n)
	colEnd := func(c int) time.Time { return start.Add(time.Duration(span * float64(c+1))) }

	j := 0 // first sample not yet consumed
	for j < len(pts) && !pts[j].Time.After(start) {
		j++
	}
	for c := range out {
		end := colEnd(c)
		if c == n-1 {
			end = now
		}
		sum, cnt := 0.0, 0
		for j < len(pts) && !pts[j].Time.After(end) {
			sum += pts[j].Value
			cnt++
			j++
		}
		if cnt > 0 {
			out[c] = sum / float64(cnt)
			continue
		}
		out[c] = math.NaN()
		// Bridge the hole between the previous sample and the next one
		// (or now, after the last sample) when it is short.
		if j == 0 {
			continue // nothing before this column
		}
		prev := pts[j-1]
		next := now
		if j < len(pts) {
			next = pts[j].Time
		}
		if next.Sub(prev.Time) <= maxGap {
			out[c] = prev.Value
		}
	}
	return out
}

// autoGap is 2.5 times the median interval of the samples (0 with fewer
// than two samples: only columns holding a sample are drawn).
func autoGap(pts []Sample) time.Duration {
	if len(pts) < 2 {
		return 0
	}
	d := make([]time.Duration, 0, len(pts)-1)
	for i := 1; i < len(pts); i++ {
		d = append(d, pts[i].Time.Sub(pts[i-1].Time))
	}
	slices.Sort(d)
	return d[len(d)/2] * 5 / 2
}

// Stats are the minimum, average and maximum of the samples in the window
// ending at now; ok is false when there is none.
func Stats(samples []Sample, now time.Time, window time.Duration) (lo, avg, hi float64, ok bool) {
	start := now.Add(-window)
	sum, n := 0.0, 0
	for _, s := range samples {
		if math.IsNaN(s.Value) || !s.Time.After(start) || s.Time.After(now) {
			continue
		}
		if n == 0 || s.Value < lo {
			lo = s.Value
		}
		if n == 0 || s.Value > hi {
			hi = s.Value
		}
		sum += s.Value
		n++
	}
	if n == 0 {
		return 0, 0, 0, false
	}
	return lo, sum / float64(n), hi, true
}
