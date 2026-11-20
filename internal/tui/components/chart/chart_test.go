package chart

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
)

var (
	t0     = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	blocks = []string{"▁", "▂", "▃", "▄", "▅", "▆", "▇", "█"}
)

// series returns n samples every step ending at end, valued by f(i).
func series(n int, step time.Duration, end time.Time, f func(i int) float64) []Sample {
	out := make([]Sample, n)
	for i := range out {
		out[i] = Sample{Time: end.Add(-time.Duration(n-1-i) * step), Value: f(i)}
	}
	return out
}

func TestBucketsAverageSamplesPerColumn(t *testing.T) {
	// 8 samples every 15s over a 2m window drawn on 4 columns: two
	// samples per column, averaged.
	s := series(8, 15*time.Second, t0, func(i int) float64 { return float64(i * 10) })
	got := Buckets(s, 4, t0, 2*time.Minute, 0)
	want := []float64{5, 25, 45, 65}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("buckets = %v, want %v", got, want)
		}
	}
}

func TestBucketsGapBeforeFirstSample(t *testing.T) {
	// Five minutes of data on a 1h window: the left of the chart is empty.
	s := series(20, 15*time.Second, t0, func(int) float64 { return 40 })
	got := Buckets(s, 60, t0, time.Hour, 0)
	for i, v := range got {
		switch {
		case i < 55 && !math.IsNaN(v):
			t.Fatalf("column %d = %v before the first sample, want a gap", i, v)
		case i >= 55 && v != 40:
			t.Fatalf("column %d = %v, want 40", i, v)
		}
	}
}

func TestBucketsHoldOnShortWindows(t *testing.T) {
	// 15s samples on a 15m window drawn 120 columns wide: two columns per
	// sample, no column left empty between samples.
	s := series(60, 15*time.Second, t0, func(i int) float64 { return float64(i) })
	got := Buckets(s, 120, t0, 15*time.Minute, 0)
	// The first column (15m ago) is before the first sample (14m45s ago).
	for i, v := range got[1:] {
		if math.IsNaN(v) {
			t.Fatalf("column %d is a gap inside the series: %v", i+1, got)
		}
	}
	if got[119] != 59 {
		t.Fatalf("last column = %v, want the newest sample", got[119])
	}
}

func TestBucketsLongHoleStaysEmpty(t *testing.T) {
	// Collection stopped for 10 minutes in the middle: a real gap.
	var s []Sample
	s = append(s, series(20, 15*time.Second, t0.Add(-15*time.Minute), func(int) float64 { return 30 })...)
	s = append(s, series(20, 15*time.Second, t0, func(int) float64 { return 60 })...)
	got := Buckets(s, 30, t0, 30*time.Minute, 0)
	gaps := 0
	for _, v := range got {
		if math.IsNaN(v) {
			gaps++
		}
	}
	// 30 columns of 1 minute: data covers ~5m + ~5m, the rest is empty.
	if gaps < 15 || gaps > 22 {
		t.Fatalf("%d gap columns, want the 10m hole and the time before the data: %v", gaps, got)
	}
	if got[29] != 60 {
		t.Fatalf("last column = %v", got[29])
	}
}

func TestBucketsStaleDataIsNotExtended(t *testing.T) {
	// The newest sample is 10 minutes old: columns after it stay empty.
	s := series(20, 15*time.Second, t0.Add(-10*time.Minute), func(int) float64 { return 50 })
	got := Buckets(s, 15, t0, 15*time.Minute, 0)
	if !math.IsNaN(got[14]) {
		t.Fatalf("stale data extended to now: %v", got)
	}
}

func TestBucketsIgnoreNaNAndUnsorted(t *testing.T) {
	s := []Sample{
		{Time: t0, Value: 80},
		{Time: t0.Add(-30 * time.Second), Value: math.NaN()},
		{Time: t0.Add(-45 * time.Second), Value: 20},
	}
	got := Buckets(s, 1, t0, time.Minute, 0)
	if got[0] != 50 {
		t.Fatalf("got %v, want the average of the valid samples", got)
	}
}

func TestRenderWidthsAreExact(t *testing.T) {
	s := series(480, 15*time.Second, t0, func(i int) float64 { return 50 + 40*math.Sin(float64(i)/30) })
	for _, w := range []int{1, 8, 15, 16, 17, 40, 61, 120} {
		for _, rows := range []int{1, 2, 5, 8} {
			lines := Render(s, Spec{Width: w, Rows: rows, Window: time.Hour, Now: t0, Levels: blocks, GapGlyph: "·", XAxis: true})
			if len(lines) != rows+1 {
				t.Fatalf("w=%d rows=%d: %d lines", w, rows, len(lines))
			}
			for i, l := range lines {
				if got := textutil.StyledWidth(l); got != w {
					t.Fatalf("w=%d rows=%d line %d is %d wide: %q", w, rows, i, got, l)
				}
			}
		}
	}
}

func TestRenderFixedScale(t *testing.T) {
	// 25% fills a quarter of the height whatever the data: the scale is
	// always 0–100%.
	s := series(240, 15*time.Second, t0, func(int) float64 { return 25 })
	lines := Render(s, Spec{Width: 20, Rows: 4, Window: time.Hour, Now: t0, Levels: blocks})
	plot := func(l string) string { return l[LabelW+labelGap:] }
	if strings.TrimSpace(plot(lines[0])) != "" || strings.TrimSpace(plot(lines[2])) != "" {
		t.Fatalf("25%% reaches the upper rows:\n%s", strings.Join(lines, "\n"))
	}
	if !strings.Contains(lines[3], strings.Repeat("█", 15)) {
		t.Fatalf("bottom row not full:\n%s", strings.Join(lines, "\n"))
	}
	if !strings.HasPrefix(lines[0], "100%") || !strings.HasPrefix(lines[3], "  0%") {
		t.Fatalf("y axis labels:\n%s", strings.Join(lines, "\n"))
	}
}

func TestRenderGapBaselineAndPaint(t *testing.T) {
	s := series(4, 15*time.Second, t0, func(int) float64 { return 100 })
	paint := Paint{
		Fill: func(s string) string { return "<" + s + ">" },
		Gap:  func(s string) string { return "[" + s + "]" },
	}
	lines := Render(s, Spec{Width: 10, Rows: 1, Window: 10 * time.Minute, Now: t0, Levels: []string{"#"}, GapGlyph: ".", Paint: paint})
	if lines[0] != "[.........]<#>" {
		t.Fatalf("got %q", lines[0])
	}
}

func TestXAxis(t *testing.T) {
	if got := XAxis(30, time.Hour); got != "1h ago        30m          now" {
		t.Fatalf("got %q", got)
	}
	if got := XAxis(12, 15*time.Minute); got != "15m ago  now" {
		t.Fatalf("got %q", got)
	}
	if got := XAxis(5, 2*time.Hour); got != "  now" {
		t.Fatalf("got %q", got)
	}
}

func TestStats(t *testing.T) {
	s := series(8, 15*time.Second, t0, func(i int) float64 { return float64(i) })
	s = append(s, Sample{Time: t0.Add(-time.Hour), Value: 99}) // outside the window
	lo, avg, hi, ok := Stats(s, t0, time.Minute)
	if !ok || lo != 4 || hi != 7 || avg != 5.5 {
		t.Fatalf("stats = %v %v %v %v", lo, avg, hi, ok)
	}
	if _, _, _, ok := Stats(nil, t0, time.Minute); ok {
		t.Fatal("stats of nothing")
	}
}

func TestFormatSpan(t *testing.T) {
	for d, want := range map[time.Duration]string{
		15 * time.Minute: "15m", time.Hour: "1h", 90 * time.Minute: "1h30m", 2 * time.Hour: "2h", 30 * time.Second: "30s",
	} {
		if got := FormatSpan(d); got != want {
			t.Errorf("FormatSpan(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestRenderEdgeAndArea(t *testing.T) {
	// A full column: the top cell is the edge, the cells under it the area.
	s := series(4, 15*time.Second, t0, func(int) float64 { return 100 })
	paint := Paint{
		Fill: func(s string) string { return "<" + s + ">" },
		Area: func(s string) string { return "(" + s + ")" },
	}
	lines := Render(s, Spec{Width: 2, Rows: 2, Window: 30 * time.Second, Now: t0, Levels: []string{"#"}, Paint: paint})
	if lines[0] != "<##>" || lines[1] != "(##)" {
		t.Fatalf("got %q", lines)
	}
}
