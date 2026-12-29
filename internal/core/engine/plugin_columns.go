package engine

import (
	"fmt"
	"strings"

	"github.com/theo-mrn/vigie/internal/core/plugin"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Plugin columns in List (ARCHITECTURE.md §9.11 #3). Non-wide plugin
// columns go before the first wide column, wide ones at the end; a plugin
// column whose ID is already shown is skipped. Cells come from the plugin
// manager's cache (Pending until computed, "?" on failure); the decorated
// cell slices are memoized with the row (see rowCache).

// pluginDecorator adds the plugin cells to the rows of one List call.
type pluginDecorator struct {
	cols   []plugin.ColumnInfo
	before int // non-wide columns are inserted at this index
	batch  *plugin.CellBatch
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

// signature names the plugin columns shown and their place.
func (d *pluginDecorator) signature() string {
	var b strings.Builder
	for _, c := range d.cols {
		fmt.Fprintf(&b, "%s/%s/%t ", c.Plugin, c.ID, c.Wide)
	}
	fmt.Fprint(&b, d.before)
	return b.String()
}

// decorate returns cells with the plugin cells inserted (a new slice).
func (d *pluginDecorator) decorate(cells, plug []render.Cell) []render.Cell {
	before := min(d.before, len(cells))
	out := make([]render.Cell, 0, len(cells)+len(d.cols))
	out = append(out, cells[:before]...)
	for i, c := range d.cols {
		if !c.Wide {
			out = append(out, plug[i])
		}
	}
	out = append(out, cells[before:]...)
	for i, c := range d.cols {
		if c.Wide {
			out = append(out, plug[i])
		}
	}
	return out
}
