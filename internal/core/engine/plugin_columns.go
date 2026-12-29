package engine

import (
	"sync"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/plugin"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Plugin columns in List (ARCHITECTURE.md §9.11 #3). Non-wide plugin
// columns go before the first wide column, wide ones at the end; a plugin
// column whose ID is already shown is skipped. Cells come from the plugin
// manager's cache (Pending until computed, "?" on failure); the decorated
// cell slices are memoized per row so a warm list allocates no cell slice.

type plugRowKey struct {
	st   *state
	kind string
}

type plugRow struct {
	base  *render.Cell // identity of the undecorated cells
	n     int
	plug  []render.Cell
	cells []render.Cell
}

type plugRows struct {
	mu   sync.Mutex
	rows map[types.UID]*plugRow
}

// pluginDecorator adds the plugin cells to the rows of one List call.
type pluginDecorator struct {
	cols    []plugin.ColumnInfo
	before  int // non-wide columns are inserted at this index
	batch   *plugin.CellBatch
	rows    *plugRows
	scratch []render.Cell
}

// pluginDecorator returns the decorator of a list, or nil when no plugin
// adds a column to the kind.
func (e *engine) pluginDecorator(st *state, k resource.Kind, cols []render.Column) *pluginDecorator {
	m := e.plug.mgr
	if m == nil || !m.HasColumns(k.ID()) {
		return nil
	}
	e.plug.nsMu.Lock()
	e.plug.colKinds[k.ID()] = true
	e.plug.nsMu.Unlock()
	taken := make(map[string]bool, len(cols))
	for _, c := range cols {
		taken[c.ID] = true
	}
	d := &pluginDecorator{before: len(cols)}
	for i, c := range cols {
		if c.Wide {
			d.before = i
			break
		}
	}
	for _, c := range m.Columns(k.ID()) {
		if !taken[c.ID] && !m.Dormant(c.Plugin, st.name) {
			taken[c.ID] = true
			d.cols = append(d.cols, c)
		}
	}
	if len(d.cols) == 0 {
		return nil
	}
	d.batch = m.ColumnCells(st.name, k, d.cols)
	key := plugRowKey{st: st, kind: k.ID()}
	v, _ := e.plug.rows.LoadOrStore(key, &plugRows{rows: map[types.UID]*plugRow{}})
	d.rows = v.(*plugRows)
	d.scratch = make([]render.Cell, len(d.cols))
	return d
}

// columns returns cols with the plugin columns inserted (a new slice).
func (d *pluginDecorator) columns(cols []render.Column) []render.Column {
	out := make([]render.Column, 0, len(cols)+len(d.cols))
	out = append(out, cols[:d.before]...)
	for _, c := range d.cols {
		if !c.Wide {
			out = append(out, c.Column())
		}
	}
	out = append(out, cols[d.before:]...)
	for _, c := range d.cols {
		if c.Wide {
			out = append(out, c.Column())
		}
	}
	return out
}

// apply decorates rows in place (rows hold cached cell slices: they are
// replaced, never mutated). objs are the listed objects.
func (d *pluginDecorator) apply(rows []render.Row, objs []runtime.Object) {
	d.rows.mu.Lock()
	defer d.rows.mu.Unlock()
	byUID := make(map[types.UID]runtime.Object, len(objs))
	for _, o := range objs {
		if m, err := meta.Accessor(o); err == nil {
			byUID[m.GetUID()] = o
		}
	}
	keep := make(map[types.UID]*plugRow, len(rows))
	for i := range rows {
		r := &rows[i]
		d.batch.Cells(r.UID, r.ResourceVersion, byUID[r.UID], d.scratch)
		var base *render.Cell
		if len(r.Cells) > 0 {
			base = &r.Cells[0]
		}
		pr := d.rows.rows[r.UID]
		if pr == nil || pr.base != base || pr.n != len(r.Cells) || !sameCells(pr.plug, d.scratch) {
			pr = &plugRow{base: base, n: len(r.Cells), plug: append([]render.Cell(nil), d.scratch...)}
			pr.cells = d.decorate(r.Cells)
		}
		if r.UID != "" {
			keep[r.UID] = pr
		}
		r.Cells = pr.cells
	}
	d.rows.rows = keep
	d.batch.Flush()
}

func (d *pluginDecorator) decorate(cells []render.Cell) []render.Cell {
	before := min(d.before, len(cells))
	out := make([]render.Cell, 0, len(cells)+len(d.cols))
	out = append(out, cells[:before]...)
	for i, c := range d.cols {
		if !c.Wide {
			out = append(out, d.scratch[i])
		}
	}
	out = append(out, cells[before:]...)
	for i, c := range d.cols {
		if c.Wide {
			out = append(out, d.scratch[i])
		}
	}
	return out
}

func sameCells(a, b []render.Cell) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Text != b[i].Text || a[i].Health != b[i].Health || a[i].Attr != b[i].Attr ||
			a[i].Pending != b[i].Pending || !a[i].Time.Equal(b[i].Time) || a[i].Template != b[i].Template {
			return false
		}
	}
	return true
}
