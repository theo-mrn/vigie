package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/exp/teatest/v2"
)

// The problems drawer: what is failing, at the bottom of every screen.

func TestGoldenProblemsDrawer(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)", "Problems (3)", "1 critical", "CrashLoopBackOff", "P focus")
	h.golden()
}

func TestGoldenProblemsDrawerFocused(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)", "Problems (3)")
	h.key("P")
	h.waitFor("back to the list", "1 of 3")
	h.golden()
}

func TestProblemsDrawerOpensObject(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Problems (3)")
	h.key("P")
	h.waitFor("back to the list")
	h.key("enter") // the first row: the crash-looping api pod
	h.waitFor("Pods › Pods", "api-cd4dcnnpd-qjvl2")
	h.waitGone("back to the list") // the focus went to the opened list
	h.key("esc")
	h.waitGone("Pods › Pods")
}

func TestProblemsDrawerLogs(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Problems (3)")
	h.key("P")
	h.waitFor("back to the list")
	h.key("l")
	h.waitFor("logs api-cd4dcnnpd-qjvl2")
}

func TestProblemsDrawerEscGivesFocusBack(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)", "Problems (3)")
	h.key("P")
	h.waitFor("1 of 3")
	h.key("j") // moves in the drawer, not in the list
	h.waitFor("2 of 3", "1 of 6")
	h.key("esc")
	h.waitGone("back to the list")
	h.key("j") // now the list
	h.waitFor("2 of 6")
}

func TestProblemsDrawerHides(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Problems (3)")
	h.key("P")
	h.waitFor("back to the list")
	h.key("P")
	h.waitGone("Problems (3)")
	// The header still counts them.
	h.waitFor("1 critical")
	h.key("P")
	h.waitFor("Problems (3)", "back to the list")
}

func TestProblemsDrawerFollowsNamespace(t *testing.T) {
	h := newHarness(t, deterministic(), Options{AllNamespaces: true})
	h.waitFor("Pods (23)", "Problems (13)", "6 critical")
}

// The full problems view (":problems") stays available for long lists.

func TestGoldenProblemsView(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.command("problems")
	// The drawer's title also reads "Problems (3)": wait for the list to go.
	h.waitGone("Pods (6)")
	h.waitFor("Problems (3) · 1 critical", "Metadata")
	h.waitGone("Pods ›") // a root view, not stacked on the pods
	h.golden()
}

func TestProblemsViewEnterOpensObjectInItsList(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.command("problems")
	h.waitGone("Pods (6)")
	h.waitFor("Problems (3) · 1 critical")
	h.key("enter")
	h.waitFor("Problems › Pods", "Pods (6)")
}

func TestProblemsViewRestoredAtStart(t *testing.T) {
	dir := t.TempDir()
	h := newHarness(t, deterministic(), Options{Namespace: "payments", StateDir: dir})
	h.waitFor("Pods (6)")
	h.command("problems")
	h.waitGone("Pods (6)")
	h.waitFor("Problems (3) · 1 critical")
	// Stop the program before touching the model from the test goroutine.
	if err := h.tm.Quit(); err != nil {
		t.Fatal(err)
	}
	h.tm.WaitFinished(t, teatest.WithFinalTimeout(5*time.Second))
	if err := h.m.flushState(); err != nil {
		t.Fatal(err)
	}
	h2 := newHarness(t, deterministic(), Options{Namespace: "payments", StateDir: dir})
	h2.waitFor("Problems (3) · 1 critical")
	if strings.Contains(h2.m.LastFrame(), "Pods (6)") {
		t.Fatal("started on the pods list")
	}
}

// command runs ":<c>" from the palette.
func (h *harness) command(c string) {
	h.t.Helper()
	h.key(":")
	h.typeText(c)
	h.waitFor(": " + c)
	h.key("enter")
}
