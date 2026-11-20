package views

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/core/logs"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestLayoutDefaultSplit(t *testing.T) {
	var l Layout
	for _, tc := range []struct{ w, want int }{
		{120, 66}, // 120-54 (≤ 80)
		{200, 110},
		{100, 55},
		{60, 30}, // clamped: list ≥ 30, panel ≥ 32 → 30 when total < 62
	} {
		if got := l.ListWidth(tc.w); got != tc.want {
			t.Errorf("ListWidth(%d) = %d, want %d", tc.w, got, tc.want)
		}
	}
}

func TestLayoutResizeClamps(t *testing.T) {
	var l Layout
	for range 50 {
		l.Resize(SplitStep, 120, 27)
	}
	if lw := l.ListWidth(120); lw != 120-minPanelW || l.Split > maxRatio {
		t.Fatalf("grow must stop at the panel minimum: %d (ratio %v)", lw, l.Split)
	}
	for range 50 {
		l.Resize(-SplitStep, 120, 27)
	}
	if lw := l.ListWidth(120); lw != minListW || l.Split < minRatio {
		t.Fatalf("shrink must stop at the list minimum: %d (ratio %v)", lw, l.Split)
	}
	l.Reset()
	if l.Split != 0 || l.ListWidth(120) != 66 {
		t.Fatal("reset must restore the default split")
	}
}

func TestLayoutDragMath(t *testing.T) {
	var l Layout
	l.DragTo(60, 120, 27)
	if got := l.ListWidth(120); got != 60 {
		t.Fatalf("drag to 60: list %d (ratio %v)", got, l.Split)
	}
	// The ratio survives a resize of the terminal.
	if got := l.ListWidth(240); got != 120 {
		t.Fatalf("ratio not kept on resize: %d", got)
	}
	l.DragTo(5, 120, 27)
	if got := l.ListWidth(120); got != minListW {
		t.Fatalf("drag past the left edge: %d", got)
	}
	l.DragTo(500, 120, 27)
	if got := l.ListWidth(120); got != 120-minPanelW {
		t.Fatalf("drag past the right edge: %d", got)
	}
}

func TestLayoutStacking(t *testing.T) {
	var l Layout
	if l.Stacked(120, 40) || l.Stacked(90, 20) {
		t.Fatal("auto: side by side when wide, or narrow and short")
	}
	if !l.Stacked(90, 40) {
		t.Fatal("auto: stacked on narrow but tall terminals")
	}
	l.ToggleOrientation(90, 40)
	if l.Stacked(90, 40) || l.Orientation != OrientHorizontal {
		t.Fatal("toggle from stacked must force side by side")
	}
	l.ToggleOrientation(150, 40)
	if !l.Stacked(150, 40) {
		t.Fatal("toggle from side by side must force stacked")
	}
	l.DragTo(10, 150, 40)
	if got := l.ListHeight(40); got != 10 {
		t.Fatalf("vertical drag: %d", got)
	}
	if ParseOrientation(OrientVertical.String()) != OrientVertical || ParseOrientation("bogus") != OrientAuto {
		t.Fatal("orientation round trip")
	}
}

// TestListDragSplit drags the border between the list and the panel.
func TestListDragSplit(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	env := testEnv(t, f, 0)
	v := podList(t, env)
	v.View(120, 27)
	border := v.listRect.w - 1
	v.Update(tea.MouseClickMsg{X: border, Y: 5, Button: tea.MouseLeft})
	if !env.Layout.Dragging {
		t.Fatal("press on the border must start a drag")
	}
	frame := ansi.Strip(v.View(120, 27))
	if !strings.Contains(frame, "↔ 55%") {
		t.Fatalf("drag feedback missing:\n%s", frame)
	}
	v.Update(tea.MouseMotionMsg{X: border - 20, Y: 9, Button: tea.MouseLeft})
	_, cmd := v.Update(tea.MouseReleaseMsg{X: border - 20, Y: 9, Button: tea.MouseLeft})
	if env.Layout.Dragging || cmd == nil {
		t.Fatal("release must end the drag and report the layout change")
	}
	v.View(120, 27)
	if v.listRect.w != 46 {
		t.Fatalf("list width after drag = %d, want 46", v.listRect.w)
	}
	// A click elsewhere does not drag.
	v.Update(tea.MouseClickMsg{X: 10, Y: 5, Button: tea.MouseLeft})
	if env.Layout.Dragging {
		t.Fatal("click in the list must not drag")
	}
}

func TestListStackedView(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	env := testEnv(t, f, 0)
	v := podList(t, env)
	out := strings.Split(ansi.Strip(v.View(90, 40)), "\n")
	if len(out) != 40 || v.panelRect.y == 0 || v.panelRect.w != 90 {
		t.Fatalf("stacked layout: %d lines, panel %+v", len(out), v.panelRect)
	}
	if !strings.Contains(out[v.panelRect.y], "Details") {
		t.Fatalf("panel must start under the list:\n%s", strings.Join(out, "\n"))
	}
}

// TestDetailsMetricsReadOnlyWhenVisible checks that the details tab reads
// eng.Metrics on the tick only when it was drawn since the last one.
func TestDetailsMetricsReadOnlyWhenVisible(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	env := testEnv(t, f, 0)
	v := podList(t, env)
	v.View(120, 27)
	base := f.MetricsReads()
	if base == 0 {
		t.Fatal("details of a pod must read its metrics")
	}
	v.Update(TickMsg{Now: enginetest.Epoch})
	if got := f.MetricsReads(); got != base+1 {
		t.Fatalf("visible: %d reads after a tick, want %d", got, base+1)
	}
	// Not drawn since: no read.
	v.Update(TickMsg{Now: enginetest.Epoch})
	v.Update(TickMsg{Now: enginetest.Epoch})
	if got := f.MetricsReads(); got != base+1 {
		t.Fatalf("hidden: %d reads, want %d", got, base+1)
	}
}

func TestDetailsUsageSection(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	env := testEnv(t, f, 0)
	v := podList(t, env)
	v.View(160, 40)
	// The leaking worker is near its memory limit.
	v.Table().SelectName("payments", "worker-ttkck2rkg-kghgf")
	v.syncPanel()
	frame := ansi.Strip(v.View(160, 40))
	for _, want := range []string{"Usage", "CPU", "Memory", "near limit", "near limit", "limit 256Mi", "request 100m", "now"} {
		if !strings.Contains(frame, want) {
			t.Fatalf("usage section misses %q:\n%s", want, frame)
		}
	}
	f.SetMetricsAvailable(false)
	v.Update(TickMsg{Now: enginetest.Epoch})
	if frame := ansi.Strip(v.View(160, 40)); !strings.Contains(frame, "metrics-server unavailable") {
		t.Fatalf("no metrics must say so:\n%s", frame)
	}
}

func TestLogPrefixesNamespace(t *testing.T) {
	p := testPane(t)
	p.sources = []logs.Source{
		{Index: 0, Namespace: "payments", Pod: "api-1", Container: "api"},
		{Index: 1, Namespace: "checkout", Pod: "web-1", Container: "web"},
	}
	pfx, _ := p.prefixes(40)
	if pfx[0] != "payments/api-1" || pfx[1] != "checkout/web-1" {
		t.Fatalf("prefixes across namespaces: %v", pfx)
	}
	p.sources[1].Namespace = "payments"
	if pfx, _ := p.prefixes(40); pfx[1] != "web-1" {
		t.Fatalf("one namespace: no prefix, got %v", pfx)
	}
}

var (
	_ = engine.AllNamespaces
	_ = resource.Pods
)
