package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
)

// The sidebar: kinds by section, with cached counts and their problems.

func TestSidebarShowsSectionsAndCounts(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("OVERVIEW", "WORKLOADS", "NETWORK", "CLUSTER", "Deployments", "Problems")
	// Pods is the open list: 6 in payments, with a critical problem.
	line := sidebarLine(t, h, "Pods")
	if !strings.Contains(line, "6") || !strings.Contains(line, "✗") {
		t.Fatalf("pods entry: %q", line)
	}
	// The glyph stays inside the sidebar, a space before the main area.
	for _, label := range []string{"Pods", "Problems"} {
		r := []rune(sidebarLine(t, h, label))
		if r[22] == ' ' || r[23] != ' ' {
			t.Errorf("%s: glyph not in column 22: %q", label, string(r))
		}
	}
}

func TestSidebarMarksTheViewOnScreen(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.command("problems")
	h.waitGone("Pods (6)") // the drawer title also reads "Problems (3)"
	if l := sidebarLine(t, h, "Problems"); !strings.HasPrefix(l, "▍") {
		t.Fatalf("problems not marked: %q\n%s", l, ansi.Strip(h.m.LastFrame()))
	}
	h.command("sec")
	h.waitFor("Security overview (")
	if l := sidebarLine(t, h, "Security"); !strings.HasPrefix(l, "▍") {
		t.Fatalf("security not marked: %q", l)
	}
	if l := sidebarLine(t, h, "Problems"); strings.HasPrefix(l, "▍") {
		t.Fatalf("problems still marked: %q", l)
	}
}

func TestSidebarKeyboard(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)", "WORKLOADS")
	h.key("b")
	h.waitFor("back to the view")
	h.key("j") // Pods → Deployments
	h.key("enter")
	h.waitFor("Deployments (")
	h.waitGone("back to the view")
	h.waitGone("Pods (6)")
	// Keys reach the view again.
	h.key("b")
	h.waitFor("back to the view")
	h.key("esc")
	h.waitGone("back to the view")
}

func TestSidebarClick(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)", "Services")
	y := -1
	for i, l := range strings.Split(ansi.Strip(h.m.LastFrame()), "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "Services") {
			y = i
		}
	}
	if y < 0 {
		t.Fatal("no Services entry")
	}
	h.tm.Send(tea.MouseClickMsg{X: 4, Y: y, Button: tea.MouseLeft})
	h.waitFor("Services (")
}

func TestSidebarHides(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("WORKLOADS")
	h.key("B")
	h.waitGone("WORKLOADS")
	h.key("b") // focusing shows it again
	h.waitFor("WORKLOADS", "back to the view")
}

func TestSidebarHiddenOnNarrowScreens(t *testing.T) {
	h := newHarnessSized(t, deterministic(), Options{Namespace: "payments"}, 100, 30)
	h.waitFor("Pods (6)")
	h.waitGone("WORKLOADS")
	h.key("b")
	h.waitFor("sidebar needs 110 columns")
}

func TestSidebarProblemsEntryOpensFullView(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key("b")
	h.key("g") // the first entry: Cluster
	h.key("j") // Problems
	h.key("enter")
	h.waitFor("Problems (3) · 1 critical")
	h.waitGone("Pods (6)")
	h.waitGone("collecting since")
}

func TestSidebarClusterEntryFirst(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)", "OVERVIEW")
	lines := strings.Split(ansi.Strip(h.m.LastFrame()), "\n")
	for i, l := range lines {
		if strings.Contains(l, "OVERVIEW") {
			if !strings.HasPrefix(strings.TrimSpace(lines[i+1]), "Cluster") {
				t.Fatalf("first overview entry: %q", lines[i+1])
			}
		}
	}
	h.key("b")
	h.key("g")
	h.key("enter")
	h.waitFor("collecting since", "Volumes (4)")
	if l := sidebarLine(t, h, "Cluster"); !strings.HasPrefix(l, "▍") {
		t.Fatalf("cluster not marked: %q", l)
	}
}

// sidebarLine is the sidebar part of the frame line holding label.
func sidebarLine(t *testing.T, h *harness, label string) string {
	t.Helper()
	for _, l := range strings.Split(ansi.Strip(h.m.LastFrame()), "\n") {
		r := []rune(l)
		if len(r) < 24 {
			continue
		}
		side := string(r[:24])
		if strings.HasPrefix(strings.TrimLeft(side, " ▍"), label+" ") {
			return side
		}
	}
	t.Fatalf("no sidebar entry %q", label)
	return ""
}

func TestSidebarNoBadgeWhenHealthy(t *testing.T) {
	f := enginetest.New(append(enginetest.Deterministic(fixedNow()), enginetest.WithoutSeed())...)
	h := newHarness(t, f, Options{Namespace: "default"})
	h.waitFor("Pods (", "WORKLOADS", "healthy")
	if l := sidebarLine(t, h, "Problems"); strings.ContainsAny(l, "●✗◐") {
		t.Fatalf("badge on a healthy namespace: %q", l)
	}
}
