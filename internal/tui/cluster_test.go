package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
)

// The cluster view (ADR 0010): charts, disk, nodes and volumes.

// openCluster opens the cluster view from the palette.
func (h *harness) openCluster() {
	h.t.Helper()
	h.waitFor("Pods (")
	h.command("cluster")
	h.waitFor("Nodes (") // the nodes panel (the sidebar entry has no parenthesis)
}

// checkWidths fails when a line of the frame is not exactly w cells wide.
func checkWidths(t *testing.T, frame string, w int) {
	t.Helper()
	for i, l := range strings.Split(frame, "\n") {
		if got := ansi.StringWidth(l); got != w {
			t.Fatalf("line %d is %d cells wide, want %d: %q", i, got, w, ansi.Strip(l))
		}
	}
}

func TestClusterViewRenders(t *testing.T) {
	for _, size := range []struct{ w, h int }{{150, 40}, {144, 30}, {100, 30}, {80, 24}} {
		h := newHarnessSized(t, deterministic(), Options{Namespace: "payments"}, size.w, size.h)
		h.openCluster()
		h.waitFor("Cluster · 3 nodes", "collecting since", "CPU", "Memory", "Disk", "Nodes (3)", "kind-worker2")
		checkWidths(t, h.m.LastFrame(), size.w)
		frame := ansi.Strip(h.m.LastFrame())
		if size.h >= 30 && !strings.Contains(frame, "data-postgres-0") {
			t.Errorf("%dx%d: the fullest volume is not listed:\n%s", size.w, size.h, frame)
		}
	}
}

func TestClusterViewContent(t *testing.T) {
	h := newHarnessSized(t, deterministic(), Options{Namespace: "payments"}, 150, 40)
	h.openCluster()
	h.waitFor("9.8 / 24 cores", "/ 48Gi", "173 / 280Gi", "1h ago", "min ", "avg ", "max ",
		"control-plane", "88%", "Volumes (4)", "fullest first", "9.3 / 10Gi", "CPU 1h")
	// Side by side from 120 columns: both chart titles on one line.
	if !lineWith(h, "CPU ", "Memory ") {
		t.Fatalf("charts not side by side:\n%s", ansi.Strip(h.m.LastFrame()))
	}
}

func TestClusterViewStacksOnNarrowScreens(t *testing.T) {
	h := newHarnessSized(t, deterministic(), Options{Namespace: "payments"}, 100, 30)
	h.openCluster()
	h.waitFor("Memory", "Nodes (3)")
	if lineWith(h, "CPU ", "Memory ") {
		t.Fatalf("charts side by side on 100 columns:\n%s", ansi.Strip(h.m.LastFrame()))
	}
	// One time axis for the two stacked charts.
	if n := strings.Count(ansi.Strip(h.m.LastFrame()), "1h ago"); n != 1 {
		t.Fatalf("%d time axes", n)
	}
}

func TestClusterViewWindowCycles(t *testing.T) {
	h := newHarnessSized(t, deterministic(), Options{Namespace: "payments"}, 150, 40)
	h.openCluster()
	h.waitFor("1h ago", "CPU 1h")
	h.key("w")
	h.waitFor("2h ago", "CPU 2h", "window 15m")
	h.key("w")
	h.waitFor("15m ago", "CPU 15m")
	h.key("w")
	h.waitFor("1h ago")
	if h.m.env.Wide {
		t.Fatal("w toggled wide columns in the cluster view")
	}
}

func TestClusterViewOpensNodeAndClaim(t *testing.T) {
	h := newHarnessSized(t, deterministic(), Options{Namespace: "payments"}, 150, 40)
	h.openCluster()
	h.waitFor("Volumes (4)", "open node")
	h.key("j")
	h.key("enter")
	h.waitFor("Cluster › Nodes")
	h.waitFor("▌● kind-worker ") // selected in the node list
	h.key("esc")
	h.waitFor("collecting since")
	h.key("tab")
	h.waitFor("open claim")
	h.key("enter") // the fullest claim: data/data-postgres-0
	h.waitFor("Cluster › PersistentVolumeClaims", "data-postgres-0", "Bound")
}

func TestClusterViewSourceStates(t *testing.T) {
	f := deterministic()
	f.SetClusterSources(engine.SourceUnavailable, engine.SourceForbidden, "nodes/proxy is forbidden")
	h := newHarnessSized(t, f, Options{Namespace: "payments"}, 150, 40)
	h.openCluster()
	h.waitFor("metrics-server is not installed", "disk usage needs the nodes/proxy permission", "Nodes (3)")
	checkWidths(t, h.m.LastFrame(), 150)
	if strings.Contains(ansi.Strip(h.m.LastFrame()), "1h ago") {
		t.Fatal("an empty chart is drawn without metrics")
	}

	f.SetClusterSources(engine.SourceForbidden, engine.SourceUnavailable, "kubelet stats unreachable")
	h.waitFor("Node metrics are forbidden", "kubelet stats API is unreachable")

	f.SetClusterSources(engine.SourcePending, engine.SourcePending, "")
	h.waitFor("Collecting CPU and memory", "Collecting disk usage")
}

func TestClusterViewDiskWithoutMetrics(t *testing.T) {
	// metrics-server missing: no cluster history, the disk line is summed
	// from the nodes.
	f := deterministic()
	f.SetMetricsAvailable(false)
	h := newHarnessSized(t, f, Options{Namespace: "payments"}, 150, 40)
	h.openCluster()
	h.waitFor("metrics-server is not installed", "173 / 280Gi", "in 1h")
}

func TestClusterViewASCII(t *testing.T) {
	h := newHarnessSized(t, deterministic(), Options{Namespace: "payments", Icons: "ascii"}, 150, 40)
	h.openCluster()
	h.waitFor("collecting since", "Volumes (4)")
	frame := h.m.LastFrame()
	checkWidths(t, frame, 150)
	// The view's lines, above the problems drawer (whose hint keeps a
	// Unicode dot in ASCII mode, outside this view).
	for i, l := range strings.Split(ansi.Strip(frame), "\n") {
		if strings.Contains(l, "Problems (3)") {
			break
		}
		for _, r := range l {
			if r > 127 {
				t.Fatalf("line %d has a non-ASCII rune %q: %q", i, r, l)
			}
		}
	}
}

func TestClusterViewThemes(t *testing.T) {
	for _, th := range []string{"light", "high-contrast"} {
		h := newHarnessSized(t, deterministic(), Options{Namespace: "payments", Theme: th}, 150, 40)
		h.openCluster()
		h.waitFor("collecting since", "Volumes (4)")
		checkWidths(t, h.m.LastFrame(), 150)
	}
}

func TestClusterViewReadsOnlyOnScreen(t *testing.T) {
	f := deterministic()
	h := newHarnessSized(t, f, Options{Namespace: "payments"}, 150, 40)
	h.waitFor("Pods (6)")
	if n := f.ClusterReads(); n != 0 {
		t.Fatalf("%d cluster reads before the view opened", n)
	}
	h.openCluster()
	h.waitFor("collecting since")
	if f.ClusterReads() == 0 {
		t.Fatal("the view did not read the cluster usage")
	}
	h.key("esc")
	h.waitGone("collecting since")
	n := f.ClusterReads()
	time.Sleep(1500 * time.Millisecond) // more than a tick
	if got := f.ClusterReads(); got != n {
		t.Fatalf("cluster read %d times after the view closed", got-n)
	}
}

// lineWith reports whether one line of the frame holds every string.
func lineWith(h *harness, subs ...string) bool {
	for _, l := range strings.Split(ansi.Strip(h.m.LastFrame()), "\n") {
		ok := true
		for _, s := range subs {
			ok = ok && strings.Contains(l, s)
		}
		if ok {
			return true
		}
	}
	return false
}

var _ = enginetest.Epoch
