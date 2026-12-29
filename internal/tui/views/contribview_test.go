package views

import (
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// TestContribViewKeepsRows checks that a list on screen survives a plugin
// that answers too late, and that a real error still replaces it.
func TestContribViewKeepsRows(t *testing.T) {
	env := testEnv(t, enginetest.New(enginetest.Deterministic(enginetest.Epoch)...), 0)
	v := NewContribView(env, engine.ViewInfo{ID: "x.y", Title: "Things"})
	seq := 0
	answer := func(snap engine.Snapshot, err error) string {
		v.Init()
		seq++
		v.Update(contribViewMsg{view: v.id, seq: seq, snap: snap, err: err})
		return ansi.Strip(v.View(120, 20))
	}
	snap := engine.Snapshot{Synced: true, Columns: []render.Column{{ID: "name", Title: "NAME", MinWidth: 10}},
		Rows: []render.Row{{UID: "1", Name: "one", Cells: []render.Cell{{Text: "first-thing"}}}}}
	if out := answer(snap, nil); !strings.Contains(out, "first-thing") {
		t.Fatalf("no row:\n%s", out)
	}
	late := fmt.Errorf("view: %w", protocol.NewError(protocol.CodeTimeout, "no answer in time"))
	for range 2 {
		if out := answer(engine.Snapshot{}, late); !strings.Contains(out, "first-thing") || !strings.Contains(out, "not refreshed") {
			t.Fatalf("the rows are gone, or nothing tells they are old:\n%s", out)
		}
	}
	if out := answer(snap, nil); strings.Contains(out, "not refreshed") {
		t.Errorf("still said to be old:\n%s", out)
	}
	if out := answer(engine.Snapshot{}, protocol.NewError(protocol.CodeForbidden, "no right")); strings.Contains(out, "first-thing") || !strings.Contains(out, "no right") {
		t.Errorf("the error is hidden:\n%s", out)
	}
}

// TestFindNamespace checks that the search starts in the namespace on
// screen, not in the one of the kubeconfig.
func TestFindNamespace(t *testing.T) {
	env := testEnv(t, enginetest.New(enginetest.Deterministic(enginetest.Epoch)...), 0)
	env.Session.Namespace = "default"
	env.Namespace = engine.AllNamespaces
	if v := NewFindView(env); !v.allNS {
		t.Error("the search is limited to a namespace nobody chose")
	}
	env.Namespace = "payments"
	if v := NewFindView(env); v.allNS || v.nsScope() != "payments" {
		t.Errorf("scope = %q", v.nsScope())
	}
}
