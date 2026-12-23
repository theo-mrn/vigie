package table

import (
	"strings"
	"time"

	"charm.land/lipgloss/v2"

	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
)

// View renders the header and the visible rows, exactly width×height.
// Only the rows on screen are formatted: the cost does not depend on the
// size of the list.
func (m *Model) View() string {
	if m.width <= 0 || m.height <= 0 {
		return ""
	}
	m.ensureLayout()
	var b strings.Builder
	b.Grow((m.width + 32) * m.height)
	b.WriteString(m.header())
	rowsH := m.height - 1
	if len(m.index) == 0 {
		msg := m.emptyText
		if msg == "" {
			msg = "Nothing to show"
		}
		if m.Filtering() && len(m.rows) > 0 {
			msg = "No match for “" + m.filter + "”"
		}
		text := strings.Split(msg, "\n")
		for i := 0; i < rowsH; i++ {
			b.WriteByte('\n')
			if j := i - rowsH/3; j >= 0 && j < len(text) {
				b.WriteString(m.th.S.Muted.Render(textutil.Center(text[j], m.width)))
				continue
			}
			b.WriteString(strings.Repeat(" ", m.width))
		}
		return b.String()
	}
	now := m.now()
	for i := 0; i < rowsH; i++ {
		b.WriteByte('\n')
		vi := m.offset + i
		if vi >= len(m.index) {
			b.WriteString(strings.Repeat(" ", m.width))
			continue
		}
		m.renderRow(&b, vi, now)
	}
	return b.String()
}

func (m *Model) header() string {
	s := &m.th.S
	var b strings.Builder
	b.WriteString(strings.Repeat(" ", gutter))
	used := gutter
	first := true
	for j, c := range m.cols {
		w := m.widths[j]
		if w == 0 {
			continue
		}
		if !first {
			b.WriteString(strings.Repeat(" ", colGap))
			used += colGap
		}
		first = false
		title := c.Title
		st := s.TableHeader
		if c.ID == m.sortID {
			arrow := m.th.Icons.SortAsc
			if m.sortDesc {
				arrow = m.th.Icons.SortDesc
			}
			title += arrow
			st = s.TableHeaderSort
		}
		// A plugin column carries a faint origin marker after its title
		// ("LAST SYNC◇"), dropped first when the column is too narrow.
		if tw := textutil.Width(title); !c.Source.IsBuiltin() && tw < w {
			cell := st.Render(title) + s.Faint.Render(m.th.Icons.Plugin)
			if c.Align == render.AlignRight {
				cell = strings.Repeat(" ", w-tw-1) + cell
			} else {
				cell += strings.Repeat(" ", w-tw-1)
			}
			b.WriteString(cell)
		} else {
			b.WriteString(st.Render(textutil.Pad(title, w, c.Align == render.AlignRight, m.th.Icons.Ellipsis)))
		}
		used += w
	}
	if used < m.width {
		b.WriteString(strings.Repeat(" ", m.width-used))
	}
	return b.String()
}

func (m *Model) renderRow(b *strings.Builder, vi int, now time.Time) {
	th := m.th
	s := &th.S
	ri := m.index[vi]
	r := &m.rows[ri]
	selected := vi == m.cursor
	_, marked := m.marked[string(r.UID)]

	var rowStyle lipgloss.Style
	hasRow := false
	switch {
	case selected && m.focused:
		rowStyle, hasRow = s.Selected, true
	case selected, marked:
		rowStyle, hasRow = s.SelectedDim, true
	}
	style := func(st lipgloss.Style) lipgloss.Style {
		if hasRow {
			return st.Inherit(rowStyle)
		}
		return st
	}
	pad := func(n int) {
		if n <= 0 {
			return
		}
		sp := strings.Repeat(" ", n)
		if hasRow {
			b.WriteString(rowStyle.Render(sp))
		} else {
			b.WriteString(sp)
		}
	}

	// Gutter: cursor or mark, health glyph, space.
	switch {
	case marked:
		b.WriteString(style(s.Marked).Render(th.Icons.Marked))
	case selected:
		b.WriteString(style(s.Accent).Render(th.Icons.Cursor))
	default:
		pad(1)
	}
	b.WriteString(style(th.HealthStyle(r.Health)).Render(th.Icons.HealthGlyph(r.Health)))
	pad(1)
	used := gutter

	hl, hasHL := m.matches[ri]
	first := true
	for j := range m.cols {
		c := &m.cols[j]
		w := m.widths[j]
		if w == 0 {
			continue
		}
		if !first {
			pad(colGap)
			used += colGap
		}
		first = false
		txt, cell := m.cellText(r, c, now)
		var st lipgloss.Style
		switch {
		case cell.Pending:
			// Subtle placeholder in the column's reserved width: no jump
			// when the value arrives (§9.11 #3).
			txt, st = th.Icons.Pending, s.Faint
		case c.src < 0:
			st = s.Muted
		case cell.Health == render.HealthUnknown && isLimitPercent(c):
			st = th.CellStyle(metricHealth(txt), cell.Attr)
		default:
			st = th.CellStyle(cell.Health, cell.Attr)
		}
		right := c.Align == render.AlignRight
		if c.ID == SecurityColumnID && !cell.Pending {
			txt = fitBadge(txt, w, th.Icons.Ellipsis)
		}
		padded := textutil.Pad(txt, w, right, th.Icons.Ellipsis)
		switch {
		case hasHL && hl.col == j && !cell.Pending && cell.Time.IsZero():
			lead := 0
			if right {
				lead = len(padded) - len(strings.TrimLeft(padded, " "))
			}
			m.renderHighlighted(b, padded, lead, hl.idx, style(st), style(s.Match))
		case c.ID == SecurityColumnID && !cell.Pending:
			m.renderBadge(b, padded, style, st)
		default:
			b.WriteString(style(st).Render(padded))
		}
		used += w
	}
	pad(m.width - used)
}

// renderHighlighted writes text with the fuzzy-matched bytes emphasized.
// offsets are byte positions in the original cell text; lead is the left
// padding added for right alignment.
func (m *Model) renderHighlighted(b *strings.Builder, text string, lead int, offsets []int, base, hl lipgloss.Style) {
	if len(offsets) == 0 {
		b.WriteString(base.Render(text))
		return
	}
	set := make(map[int]bool, len(offsets))
	for _, o := range offsets {
		set[o+lead] = true
	}
	var seg strings.Builder
	cur := false
	flush := func() {
		if seg.Len() == 0 {
			return
		}
		if cur {
			b.WriteString(hl.Render(seg.String()))
		} else {
			b.WriteString(base.Render(seg.String()))
		}
		seg.Reset()
	}
	for i, r := range text {
		on := set[i]
		if on != cur {
			flush()
			cur = on
		}
		seg.WriteRune(r)
	}
	flush()
}

// renderBadge writes a findings badge ("2C 1H 3M") with one color per
// severity letter: critical and high in the "bad" color (critical bold),
// medium in the "warn" color, low and info muted. The counts and letters
// are the text: color is never the only signal.
func (m *Model) renderBadge(b *strings.Builder, padded string, style func(lipgloss.Style) lipgloss.Style, base lipgloss.Style) {
	s := &m.th.S
	start := 0
	flush := func(end int, word bool) {
		if end <= start {
			return
		}
		seg := padded[start:end]
		st := base
		if word {
			switch seg[len(seg)-1] {
			case 'C':
				st = m.th.HealthStyle(render.HealthBad).Bold(true)
			case 'H':
				st = m.th.HealthStyle(render.HealthBad)
			case 'M':
				st = m.th.HealthStyle(render.HealthWarn)
			case 'L':
				st = s.Muted
			case 'I':
				st = s.Faint
			}
		}
		b.WriteString(style(st).Render(seg))
		start = end
	}
	inWord := false
	for i := 0; i < len(padded); i++ {
		sp := padded[i] == ' '
		if sp == inWord { // boundary
			flush(i, inWord)
			inWord = !sp
		}
	}
	flush(len(padded), inWord)
}

// fitBadge cuts a badge at part boundaries ("1C 1H …") rather than in the
// middle of a count.
func fitBadge(txt string, w int, ellipsis string) string {
	if textutil.Width(txt) <= w {
		return txt
	}
	parts := strings.Fields(txt)
	for n := len(parts) - 1; n > 0; n-- {
		cut := strings.Join(parts[:n], " ") + " " + ellipsis
		if textutil.Width(cut) <= w {
			return cut
		}
	}
	return txt
}
