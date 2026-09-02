package theme

import (
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
)

func TestPaintKeepsTheLayerAfterResets(t *testing.T) {
	th := MustNew(Dark, colorprofile.TrueColor, true, "unicode")
	if !th.Flat {
		t.Fatal("dark theme should be flat")
	}
	red := lipgloss.NewStyle().Foreground(lipgloss.Color("#ff0000")).Render("x")
	got := th.Paint(red+" y\nz", 5, TintRaised)
	lines := strings.Split(got, "\n")
	seq := th.tints[TintRaised]
	for i, l := range lines {
		if !strings.HasPrefix(l, seq) || ansi.StringWidth(l) != 5 {
			t.Fatalf("line %d not painted to 5 columns: %q", i, l)
		}
	}
	// After the red segment's reset, the layer comes back.
	if !strings.Contains(lines[0], "\x1b[m"+seq+" y") {
		t.Fatalf("layer not restored after a reset: %q", lines[0])
	}
}

func TestBorderedThemesDoNotPaint(t *testing.T) {
	for _, th := range []*Theme{
		MustNew(HighContrast, colorprofile.TrueColor, true, "unicode"),
		MustNew(Dark, colorprofile.ANSI, true, "unicode"),
	} {
		if th.Flat || th.Paint("a", 3, TintCanvas) != "a" {
			t.Errorf("%s/%v: flat=%v, painted", th.Name, th.Profile, th.Flat)
		}
	}
}
