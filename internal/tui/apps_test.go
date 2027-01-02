package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/tui/views"
)

func showcase() *enginetest.Fake {
	return enginetest.New(append(enginetest.Deterministic(fixedNow()), enginetest.WithShowcase())...)
}

func TestAppScreensEmpty(t *testing.T) {
	f := showcase()
	f.SetApps(&engine.AppsReport{Synced: true})
	h := newHarnessSized(t, f, Options{Namespace: "payments"}, 120, 30)
	h.waitFor("Pods (")
	for range 3 {
		h.key("a")
		h.waitFor("No application here")
		for _, k := range []string{"down", "left", "right", "enter", "G", "l"} {
			h.key(k)
		}
	}
}

// Every screen fits its size exactly, in every icon set and theme, however
// small.
func TestAppScreensSizes(t *testing.T) {
	for _, o := range []Options{{}, {Icons: "ascii"}, {Theme: "no-color"}} {
		o.Namespace = "payments"
		h := newHarnessSized(t, showcase(), o, 120, 30)
		h.waitFor("Pods (")
		h.stop() // the views are drawn here, not by the program
		for _, id := range []string{views.ViewApps} {
			def, _ := h.m.viewDefs.Lookup(id)
			v := def.New(h.m.env)
			v.Init()
			for _, sz := range [][2]int{{1, 1}, {8, 3}, {20, 6}, {40, 12}, {60, 20}, {79, 24}, {120, 30}, {260, 70}} {
				lines := strings.Split(v.View(sz[0], sz[1]), "\n")
				if len(lines) != sz[1] {
					t.Fatalf("%s %v %+v: %d lines", id, sz, o, len(lines))
				}
				for _, l := range lines {
					if w := ansi.StringWidth(l); w != sz[0] {
						t.Fatalf("%s %v %+v: line of %d columns: %q", id, sz, o, w, ansi.Strip(l))
					}
					if o.Icons == "ascii" && strings.ContainsAny(ansi.Strip(l), "─│▶▲↻▆←→") {
						t.Fatalf("%s: not ASCII: %q", id, ansi.Strip(l))
					}
				}
			}
			v.Close()
		}
	}
}
