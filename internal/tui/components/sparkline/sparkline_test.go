package sparkline

import (
	"strings"
	"testing"
	"unicode/utf8"
)

var blocks = []string{"▁", "▂", "▃", "▄", "▅", "▆", "▇", "█"}

func TestRenderOneRow(t *testing.T) {
	got := Render([]float64{0, 1, 2, 3, 4, 5, 6, 7, 8}, 9, 1, 8, blocks)
	if want := " ▁▂▃▄▅▆▇█"; got[0] != want {
		t.Fatalf("got %q, want %q", got[0], want)
	}
}

func TestRenderTwoRowsAndPadding(t *testing.T) {
	got := Render([]float64{16, 8, 1}, 5, 2, 16, blocks)
	if len(got) != 2 {
		t.Fatalf("%d rows", len(got))
	}
	if got[0] != "  █  " || got[1] != "  ██▁" {
		t.Fatalf("got %q", got)
	}
	for _, l := range got {
		if utf8.RuneCountInString(l) != 5 {
			t.Fatalf("row %q is not 5 cells", l)
		}
	}
}

func TestRenderKeepsNewest(t *testing.T) {
	vals := make([]float64, 100)
	vals[99] = 10
	got := Render(vals, 10, 1, 10, blocks)[0]
	if !strings.HasSuffix(got, "█") || strings.Count(got, "█") != 1 {
		t.Fatalf("newest sample must be the last column: %q", got)
	}
}

func TestRenderTinyPositiveVisible(t *testing.T) {
	if got := Render([]float64{0.001}, 1, 1, 1000, blocks)[0]; got != "▁" {
		t.Fatalf("a positive value must show: %q", got)
	}
}

func TestRenderDegenerate(t *testing.T) {
	if Render(nil, 0, 1, 1, blocks) != nil || Render([]float64{1}, 3, 0, 1, blocks) != nil {
		t.Fatal("empty sizes must render nothing")
	}
	if got := Render([]float64{0, 0}, 2, 1, 0, blocks)[0]; got != "  " {
		t.Fatalf("all-zero series: %q", got)
	}
	if s := Scale([]float64{1, 2}, 10); s != 10 {
		t.Fatalf("Scale floor: %v", s)
	}
}
