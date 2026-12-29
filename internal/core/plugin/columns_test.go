package plugin

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// TestCellRef checks that a row that keeps its cells between lists sees every
// change, and never holds an entry that left the cache: nothing would compute
// it.
func TestCellRef(t *testing.T) {
	m := New(Options{Actions: action.NewRegistry(), VigieVersion: "0.6.0"})
	defer m.Close()
	c := m.columns
	cols := []ColumnInfo{{Plugin: "p", ID: "p.col"}}
	key := colKey{context: "alpha", column: "p.col"}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "u", ResourceVersion: "1"}}
	var ref CellRef
	list := func(between func()) bool {
		b := m.ColumnCells("alpha", resource.Pods, cols)
		between()
		b.Lock()
		defer b.Unlock()
		changed := b.Cells(pod.UID, pod.ResourceVersion, pod, &ref)
		if e := c.entries[key][pod.UID]; e == nil || e != ref.entries[0] || c.count != 1 {
			t.Fatalf("the row holds %p, the cache %p (%d entries)", ref.entries[0], e, c.count)
		}
		return changed
	}
	none := func() {}
	if !list(none) || !ref.Cells[0].Pending || list(none) {
		t.Fatalf("first lists = %+v, want pending, once", ref.Cells)
	}
	c.mu.Lock()
	e := c.entries[key][pod.UID]
	e.cell, e.ver, e.rv, e.computed, e.queued = render.Cell{Text: "ok"}, c.nextVer, "1", true, ""
	c.nextVer++
	c.mu.Unlock()
	if !list(none) || ref.Cells[0].Text != "ok" || list(none) {
		t.Fatalf("computed cell = %+v, want ok, once", ref.Cells)
	}
	pod.ResourceVersion = "2"
	if list(none) || c.entries[key][pod.UID].queued != "2" {
		t.Fatalf("changed object: %+v, want the old cell and a new computation", ref.Cells)
	}
	// The plugin goes away before a list, then in the middle of one.
	c.dropPlugin("p")
	if !list(none) || !ref.Cells[0].Pending {
		t.Fatalf("after a drop = %+v, want pending", ref.Cells)
	}
	list(func() { c.dropPlugin("p") })
	list(none)
}

// TestFailedCells checks that a plugin that does not answer in time neither
// hides a known value nor leaves a quiet list without a new attempt.
func TestFailedCells(t *testing.T) {
	m := New(Options{Actions: action.NewRegistry(), VigieVersion: "0.6.0"})
	defer m.Close()
	c := m.columns
	woken := make(chan string, 100)
	c.notify.fn = func(key string) { woken <- key }
	cols := []ColumnInfo{{Plugin: "gone", ID: "gone.col"}}
	bk := batchKey{context: "alpha", plugin: "gone", column: "gone.col", kind: resource.Pods.ID()}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "u", ResourceVersion: "1"}}
	var ref CellRef
	list := func() render.Cell {
		b := m.ColumnCells("alpha", resource.Pods, cols)
		b.Lock()
		defer b.Unlock()
		b.Cells(pod.UID, pod.ResourceVersion, pod, &ref)
		return ref.Cells[0]
	}
	fail := func() { // no such plugin: every batch fails
		c.compute(t.Context(), bk, resource.Pods, map[types.UID]runtime.Object{pod.UID: pod})
	}

	list()
	fail()
	if cell := list(); !cell.Pending {
		t.Fatalf("after one failure = %+v, want pending", cell)
	}
	for i, why := range []string{"the failure", "the retry"} {
		select {
		case <-woken:
		case <-time.After(5 * time.Second):
			t.Fatalf("the list was not woken up for %s (%d)", why, i)
		}
	}
	list()
	if e := c.entries[colKey{context: "alpha", column: "gone.col"}][pod.UID]; e.queued == "" {
		t.Fatal("the cell is not queued again")
	}

	for range cellQuickTries {
		fail()
	}
	if cell := list(); cell.Text != UnknownCellText {
		t.Fatalf("after many failures = %+v, want %q", cell, UnknownCellText)
	}

	c.mu.Lock()
	e := c.entries[colKey{context: "alpha", column: "gone.col"}][pod.UID]
	e.cell, e.ver, e.computed, e.failed, e.tries = render.Cell{Text: "16h ago"}, c.nextVer, true, false, 0
	c.nextVer++
	c.mu.Unlock()
	list()
	fail()
	if cell := list(); cell.Text != "16h ago" {
		t.Fatalf("a known value must stay after a failure: %+v", cell)
	}
}
