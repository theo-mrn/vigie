package table

import (
	"slices"

	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
)

// Layout tuning.
const (
	// sampleRows bounds the rows scanned to measure natural column widths:
	// lists up to this size are measured exactly, larger ones on an evenly
	// strided sample (plus their first rows), once per data generation.
	sampleRows = 2048
	// headRows are always measured, so the rows on screen at first are exact.
	headRows = 256
	// fixedCap caps the natural width of a fixed (Flex 0) column.
	fixedCap = 40
	// flexCap caps the natural width a flexible column asks for before the
	// remaining space is shared by Flex.
	flexCap = 64
	// flexFloor is how far a flexible column may shrink (when its MinWidth
	// is larger) before columns start being dropped.
	flexFloor = 14
)

// naturals returns the natural width of each displayed column: the widest
// cell of a bounded sample of rows, title included. It is cached until the
// rows or the columns change, so View stays independent of the list size.
func (m *Model) naturals() []int {
	if m.natValid && len(m.nat) == len(m.cols) {
		return m.nat
	}
	n := len(m.cols)
	if cap(m.nat) >= n {
		m.nat = m.nat[:n]
		clear(m.nat)
	} else {
		m.nat = make([]int, n)
	}
	pending := make([]bool, n)
	now := m.now()
	measure := func(ri int) {
		r := &m.rows[ri]
		for j := range m.cols {
			c := &m.cols[j]
			var w int
			switch {
			case c.src < 0:
				w = textutil.Width(r.Namespace)
			case c.Type == render.ColumnAge:
				w = textutil.Width(ageText(r, c.src, now))
			case c.src < len(r.Cells):
				cell := &r.Cells[c.src]
				if cell.Pending {
					pending[j] = true
					continue
				}
				w = textutil.Width(cell.Text)
				if !cell.Time.IsZero() {
					w = textutil.Width(TimeText(*cell, now)) + 1 // the age grows between renders ("3m" → "13m")
				}
			}
			if w > m.nat[j] {
				m.nat[j] = w
			}
		}
	}
	total := len(m.rows)
	if total <= sampleRows {
		for i := range total {
			measure(i)
		}
	} else {
		for i := range headRows {
			measure(i)
		}
		stride := max(1, (total-headRows)/(sampleRows-headRows))
		for i := headRows; i < total; i += stride {
			measure(i)
		}
	}
	for j, c := range m.cols {
		if pending[j] {
			// Asynchronous values reserve their MinWidth: the column does not
			// jump when they arrive (§9.11 #3).
			m.nat[j] = max(m.nat[j], c.MinWidth)
		}
	}
	m.natValid = true
	return m.nat
}

// ensureLayout recomputes the column widths when the size, the columns or
// the rows changed since the last layout.
func (m *Model) ensureLayout() {
	if m.layoutDirty {
		m.layout()
		m.layoutDirty = false
	}
}

// layout computes content-aware column widths by priority:
//
//	NAME ≥ STATUS > READY, NAMESPACE > RESTARTS > other > AGE > SEC > metrics > wide
//
// In a list of custom resources, the columns of plugins come right after
// STATUS, together with NAMESPACE.
//
//  1. every column starts at its preferred floor: STATUS keeps its full
//     text, NAME up to its MinWidth (20), fixed columns their natural width,
//     other flexible columns a small floor;
//  2. while the row does not fit, the least important column (rightmost
//     first among equals) is shrunk to its hard floor if it has one (the
//     SEC badge is cut to its MinWidth), else dropped. NAME is never
//     dropped;
//  3. dropped columns come back, most important first, while they fit;
//  4. only then are STATUS and NAME truncated, down to their hard floor;
//  5. kept columns grow back to their natural width by priority, NAME
//     last, and the flexible ones share what is left by Flex.
//
// So status words are never truncated while a lower-priority column can
// shrink or hide, and NAME (the flexible column) absorbs what remains.
func (m *Model) layout() {
	n := len(m.cols)
	if cap(m.widths) >= n {
		m.widths = m.widths[:n]
		clear(m.widths)
	} else {
		m.widths = make([]int, n)
	}
	m.hidden = 0
	if n == 0 || m.width <= 0 {
		return
	}
	avail := m.width - gutter
	nat := m.naturals()
	absorber := m.absorber()
	want := make([]int, n)
	soft := make([]int, n) // preferred minimum
	hard := make([]int, n) // last-resort minimum
	prio := make([]int, n)
	for i, c := range m.cols {
		prio[i] = m.priority(i, absorber)
		title := textutil.Width(c.Title) + 1 // +1 for the sort arrow
		if !c.Source.IsBuiltin() {
			title++ // origin marker of a plugin column
		}
		w := max(nat[i], title)
		if c.Flex > 0 {
			w = min(w, max(flexCap, title))
			want[i] = w
			hard[i] = min(w, max(title, min(c.MinWidth, flexFloor)))
			soft[i] = hard[i]
			switch {
			case i == absorber:
				soft[i] = min(w, max(title, min(c.MinWidth, nameFloor)))
			case c.ID == "status":
				soft[i] = w
				if m.custom && slices.ContainsFunc(m.cols, func(c column) bool { return !c.Source.IsBuiltin() }) {
					// The status of a custom resource can be a sentence:
					// it leaves room for what a plugin adds, and grows
					// back into what remains.
					soft[i] = min(w, max(title, sentenceFloor))
				}
			}
		} else {
			w = min(w, max(c.MinWidth, fixedCap, title))
			want[i], soft[i], hard[i] = w, w, w
			if c.ID == SecurityColumnID || prio[i] == prioPlugin {
				// Badges ("1C 2H 3M 1L") may be cut to MinWidth before the
				// column is dropped: the most severe parts come first. So
				// may what a plugin says of a custom resource.
				hard[i] = min(w, max(c.MinWidth, title))
			}
		}
	}
	cur := slices.Clone(soft)
	keep := make([]bool, n)
	for i := range keep {
		keep[i] = true
	}
	need := func() int {
		total, cnt := 0, 0
		for i := range cur {
			if keep[i] {
				total += cur[i]
				cnt++
			}
		}
		if cnt > 1 {
			total += colGap * (cnt - 1)
		}
		return total
	}
	// Least important first; rightmost first among equals.
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		if prio[a] != prio[b] {
			return prio[b] - prio[a]
		}
		return b - a
	})
	var dropped []int
	for _, i := range order {
		if need() <= avail {
			break
		}
		if i == absorber || prio[i] <= prioStatus {
			continue // NAME and STATUS are truncated, never dropped
		}
		if st := m.colIndex("status"); prio[i] == prioPlugin && st >= 0 {
			// Rather a short status than a missing column.
			cur[st] = max(hard[st], cur[st]-(need()-avail))
			if need() <= avail {
				break
			}
		}
		if cur[i] > hard[i] {
			cur[i] = hard[i]
			if need() <= avail {
				break
			}
		}
		if m.keptCount(keep) <= 1 {
			break
		}
		keep[i] = false
		dropped = append(dropped, i)
	}
	// Bring dropped columns back, most important first, while they fit.
	for k := len(dropped) - 1; k >= 0; k-- {
		i := dropped[k]
		keep[i] = true
		cur[i] = soft[i]
		if need() <= avail {
			continue
		}
		cur[i] = hard[i]
		if need() <= avail {
			continue
		}
		keep[i] = false
		break
	}
	// Truncate STATUS, then NAME, down to their hard floor.
	for _, i := range []int{m.colIndex("status"), absorber} {
		if i >= 0 && keep[i] && need() > avail {
			cur[i] = max(hard[i], cur[i]-(need()-avail))
		}
	}
	for i := range keep {
		if !keep[i] {
			m.hidden++
		}
	}
	for i := range m.widths {
		if keep[i] {
			m.widths[i] = cur[i]
		}
	}
	rem := avail - need()
	// Grow kept columns back to their natural width by priority, the
	// absorber (NAME) last.
	grow := make([]int, 0, n)
	for i := range m.cols {
		if keep[i] && i != absorber {
			grow = append(grow, i)
		}
	}
	slices.SortStableFunc(grow, func(a, b int) int { return prio[a] - prio[b] })
	if absorber >= 0 && keep[absorber] {
		grow = append(grow, absorber)
	}
	for _, i := range grow {
		if rem <= 0 {
			break
		}
		add := min(want[i]-m.widths[i], rem)
		if add > 0 {
			m.widths[i] += add
			rem -= add
		}
	}
	// Share the rest by Flex; the rounding remainder goes to the first
	// flexible column.
	if rem > 0 {
		totalFlex := 0
		for i, c := range m.cols {
			if keep[i] {
				totalFlex += c.Flex
			}
		}
		if totalFlex > 0 {
			given := 0
			for i, c := range m.cols {
				if keep[i] && c.Flex > 0 {
					add := rem * c.Flex / totalFlex
					m.widths[i] += add
					given += add
				}
			}
			for i, c := range m.cols {
				if keep[i] && c.Flex > 0 {
					m.widths[i] += rem - given
					break
				}
			}
		}
	}
	// A single column still too wide is shrunk.
	if rem < 0 {
		for i := range m.widths {
			if m.widths[i] > 0 {
				m.widths[i] = max(1, m.widths[i]+rem)
				break
			}
		}
	}
}

// Column priorities (lower is more important), see layout.
const (
	prioName = iota
	prioStatus
	prioPlugin
	prioReady
	prioRestarts
	prioOther
	prioAge
	prioSecurity
	prioMetrics
	prioWide
)

// nameFloor is how far NAME may be truncated before lower-priority columns
// are dropped (it may go down to flexFloor after that).
const nameFloor = 20

// sentenceFloor is how far the STATUS of a custom resource may be cut in
// favor of the columns of plugins.
const sentenceFloor = 16

func (m *Model) priority(i, absorber int) int {
	c := &m.cols[i]
	switch {
	case i == absorber:
		return prioName
	case c.ID == "status":
		return prioStatus
	case m.custom && c.ID == NamespaceColumnID:
		return prioPlugin // left of them, so dropped after them
	case c.ID == "ready" || c.ID == NamespaceColumnID:
		return prioReady
	case c.ID == "restarts":
		return prioRestarts
	case c.Wide:
		return prioWide
	case m.custom && !c.Source.IsBuiltin():
		return prioPlugin // a plugin installed for this very kind
	case IsMetric(c.ID):
		return prioMetrics
	case c.ID == SecurityColumnID:
		return prioSecurity
	case c.Type == render.ColumnAge:
		return prioAge
	}
	return prioOther
}

// absorber is the column truncated when space is short: NAME, else the
// most flexible column.
func (m *Model) absorber() int {
	if i := m.colIndex("name"); i >= 0 {
		return i
	}
	best, flex := -1, 0
	for i, c := range m.cols {
		if c.Flex > flex {
			best, flex = i, c.Flex
		}
	}
	return best
}

func (m *Model) keptCount(keep []bool) int {
	n := 0
	for _, k := range keep {
		if k {
			n++
		}
	}
	return n
}

// Widths returns the computed width of each displayed column (0 = hidden).
func (m *Model) Widths() []int {
	m.ensureLayout()
	out := make([]int, len(m.widths))
	copy(out, m.widths)
	return out
}
