// Package table is Vigie's list component (ARCHITECTURE.md §6.4): virtualized
// rendering (only visible rows are formatted), MinWidth/Flex column layout,
// semantic per-cell styling, age cells recomputed at display time, async
// (pending) cells, sorting with numeric/age/ready-aware comparisons, fuzzy
// and label filtering, multi-selection, and a selection that follows the
// object UID across updates rather than the row index.
package table

import (
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/tui/keys"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// NamespaceColumnID is the ID of the NAMESPACE column the table prepends to
// namespaced lists shown across all namespaces.
const NamespaceColumnID = "namespace"

// SecurityColumnID is the ID of the SEC column the engine appends to lists:
// its findings badge ("2C 1H") is drawn with one color per severity.
const SecurityColumnID = "security"

// gutter is the width of the left gutter: cursor/mark + health glyph + space.
const gutter = 3

// colGap is the number of spaces between two columns.
const colGap = 2

// column is a displayed column: a render.Column plus where its cells live.
type column struct {
	render.Column
	src int // index in Row.Cells, or -1 for the NAMESPACE pseudo-column
}

// Model is the table state. The zero value is not usable: call New.
type Model struct {
	th  *theme.Theme
	now func() time.Time

	srcCols []render.Column
	rows    []render.Row
	allNS   bool
	wide    bool
	cols    []column

	widths      []int
	hidden      int
	layoutDirty bool
	nat         []int // natural width per displayed column (see naturals)
	natValid    bool

	index []int // visible rows (filtered + sorted), as indices into rows

	filter   string
	terms    []string
	labels   []labelReq
	hay      []string // flattened searchable cells, built lazily
	hayCols  int
	hayValid bool
	matches  map[int]cellMatch

	sortID   string
	sortDesc bool

	cursor, offset int
	selUID         string // UIDs are compared as strings (the TUI never imports apimachinery)
	marked         map[string]struct{}

	width, height int
	focused       bool
	emptyText     string
	custom        bool // rows are custom resources, see SetCustom
}

// New returns an empty table drawing with th, computing ages with now.
func New(th *theme.Theme, now func() time.Time) Model {
	if now == nil {
		now = time.Now
	}
	return Model{th: th, now: now, marked: map[string]struct{}{}, focused: true}
}

// SetSize sets the outer size of the table (header included).
func (m *Model) SetSize(w, h int) {
	if w == m.width && h == m.height {
		return
	}
	m.width, m.height = w, h
	m.layoutDirty = true
	m.clampOffset()
}

// Size returns the outer size of the table.
func (m *Model) Size() (w, h int) { return m.width, m.height }

// SetFocused changes how the selected row is highlighted.
func (m *Model) SetFocused(v bool) { m.focused = v }

// SetCustom tells that the rows are custom resources: the columns of
// plugins then matter more than the ones the resource declares.
func (m *Model) SetCustom(v bool) {
	if m.custom != v {
		m.custom, m.layoutDirty = v, true
	}
}

// SetEmptyText sets the text shown when the list has no rows at all.
func (m *Model) SetEmptyText(s string) { m.emptyText = s }

// SetAllNamespaces prepends a NAMESPACE column (namespaced kinds listed
// across every namespace).
func (m *Model) SetAllNamespaces(v bool) {
	if v == m.allNS {
		return
	}
	m.allNS = v
	m.rebuildColumns()
}

// SetWide shows or hides the columns marked Wide.
func (m *Model) SetWide(v bool) {
	if v == m.wide {
		return
	}
	m.wide = v
	m.rebuildColumns()
}

// Wide reports whether wide columns are shown.
func (m *Model) Wide() bool { return m.wide }

// SetData replaces the columns and rows. The selection follows the selected
// UID; marks of rows that disappeared are dropped.
func (m *Model) SetData(cols []render.Column, rows []render.Row) {
	if !columnsEqual(cols, m.srcCols) {
		m.srcCols = slices.Clone(cols)
		m.rows = rows
		m.rebuildColumns()
	} else {
		m.rows = rows
	}
	m.hayValid = false
	m.natValid, m.layoutDirty = false, true
	if len(m.marked) > 0 {
		alive := make(map[string]struct{}, len(m.marked))
		for i := range rows {
			if _, ok := m.marked[string(rows[i].UID)]; ok {
				alive[string(rows[i].UID)] = struct{}{}
			}
		}
		m.marked = alive
	}
	m.refresh()
}

// Rows returns every row (unfiltered), as last given to SetData.
func (m *Model) Rows() []render.Row { return m.rows }

// Columns returns the displayed columns (NAMESPACE and wide handling applied).
func (m *Model) Columns() []render.Column {
	out := make([]render.Column, len(m.cols))
	for i, c := range m.cols {
		out[i] = c.Column
	}
	return out
}

// SourceColumns returns the columns as given to SetData: index i
// describes Row.Cells[i] (Columns adds the NAMESPACE pseudo-column and
// drops hidden wide columns, so it does not line up with the cells).
func (m *Model) SourceColumns() []render.Column {
	return append([]render.Column(nil), m.srcCols...)
}

// Len is the number of visible (filtered) rows.
func (m *Model) Len() int { return len(m.index) }

// Total is the number of rows before filtering.
func (m *Model) Total() int { return len(m.rows) }

// Cursor is the index of the selected row among visible rows.
func (m *Model) Cursor() int { return m.cursor }

// Offset is the index of the first visible row.
func (m *Model) Offset() int { return m.offset }

// HiddenColumns is the number of columns dropped for lack of width.
func (m *Model) HiddenColumns() int {
	m.ensureLayout()
	return m.hidden
}

// Selected returns the selected row.
func (m *Model) Selected() (render.Row, bool) {
	if m.cursor < 0 || m.cursor >= len(m.index) {
		return render.Row{}, false
	}
	return m.rows[m.index[m.cursor]], true
}

// SelectedUID returns the UID the selection follows.
func (m *Model) SelectedUID() string { return m.selUID }

// VisibleRow returns the i-th visible row.
func (m *Model) VisibleRow(i int) (render.Row, bool) {
	if i < 0 || i >= len(m.index) {
		return render.Row{}, false
	}
	return m.rows[m.index[i]], true
}

// ---- navigation -----------------------------------------------------------

func (m *Model) pageSize() int {
	if h := m.height - 1; h > 0 {
		return h
	}
	return 1
}

// Select moves the cursor to the i-th visible row (clamped).
func (m *Model) Select(i int) {
	if len(m.index) == 0 {
		m.cursor, m.offset = 0, 0
		return
	}
	m.cursor = max(0, min(i, len(m.index)-1))
	m.selUID = string(m.rows[m.index[m.cursor]].UID)
	m.clampOffset()
}

// MoveDown moves the cursor n rows down.
func (m *Model) MoveDown(n int) { m.Select(m.cursor + n) }

// MoveUp moves the cursor n rows up.
func (m *Model) MoveUp(n int) { m.Select(m.cursor - n) }

// Top selects the first row.
func (m *Model) Top() { m.Select(0) }

// Bottom selects the last row.
func (m *Model) Bottom() { m.Select(len(m.index) - 1) }

// HalfPageDown moves half a page down (Ctrl+D).
func (m *Model) HalfPageDown() { m.MoveDown(max(1, m.pageSize()/2)) }

// HalfPageUp moves half a page up (Ctrl+U).
func (m *Model) HalfPageUp() { m.MoveUp(max(1, m.pageSize()/2)) }

// SelectUID selects the row with this UID if it is visible.
func (m *Model) SelectUID(uid string) bool {
	for i, ri := range m.index {
		if string(m.rows[ri].UID) == uid {
			m.Select(i)
			return true
		}
	}
	return false
}

// SelectName selects the first visible row with this namespace and name.
func (m *Model) SelectName(ns, name string) bool {
	for i, ri := range m.index {
		if m.rows[ri].Name == name && (ns == "" || m.rows[ri].Namespace == ns) {
			m.Select(i)
			return true
		}
	}
	return false
}

// Scroll moves the viewport by delta rows, dragging the cursor along so it
// stays visible (mouse wheel).
func (m *Model) Scroll(delta int) {
	if len(m.index) == 0 {
		return
	}
	maxOff := max(0, len(m.index)-m.pageSize())
	m.offset = max(0, min(m.offset+delta, maxOff))
	if m.cursor < m.offset {
		m.Select(m.offset)
	} else if m.cursor >= m.offset+m.pageSize() {
		m.Select(m.offset + m.pageSize() - 1)
	}
}

// Click selects the row at line y of the table (0 is the header line).
// It returns false when y is not on a row.
func (m *Model) Click(y int) bool {
	if y < 1 {
		return false
	}
	i := m.offset + y - 1
	if i >= len(m.index) {
		return false
	}
	m.Select(i)
	return true
}

func (m *Model) clampOffset() {
	ps := m.pageSize()
	if m.cursor < m.offset {
		m.offset = m.cursor
	}
	if m.cursor >= m.offset+ps {
		m.offset = m.cursor - ps + 1
	}
	maxOff := max(0, len(m.index)-ps)
	m.offset = max(0, min(m.offset, maxOff))
}

// ---- marks -----------------------------------------------------------------

// ToggleMark marks or unmarks the selected row (Space) and moves down.
func (m *Model) ToggleMark() {
	r, ok := m.Selected()
	if !ok {
		return
	}
	if _, on := m.marked[string(r.UID)]; on {
		delete(m.marked, string(r.UID))
	} else {
		m.marked[string(r.UID)] = struct{}{}
	}
	m.MoveDown(1)
}

// ClearMarks unmarks every row.
func (m *Model) ClearMarks() { clear(m.marked) }

// IsMarked reports whether a row is marked.
func (m *Model) IsMarked(uid string) bool {
	_, ok := m.marked[uid]
	return ok
}

// MarkedCount is the number of marked rows.
func (m *Model) MarkedCount() int { return len(m.marked) }

// Marked returns the marked rows in source order.
func (m *Model) Marked() []render.Row {
	if len(m.marked) == 0 {
		return nil
	}
	out := make([]render.Row, 0, len(m.marked))
	for i := range m.rows {
		if _, ok := m.marked[string(m.rows[i].UID)]; ok {
			out = append(out, m.rows[i])
		}
	}
	return out
}

// ---- keys & mouse -------------------------------------------------------------

// HandleKey applies a navigation, sort or mark key. It reports whether the
// key was used.
func (m *Model) HandleKey(msg tea.KeyPressMsg, km *keys.KeyMap) bool {
	switch {
	case key.Matches(msg, km.Down):
		m.MoveDown(1)
	case key.Matches(msg, km.Up):
		m.MoveUp(1)
	case key.Matches(msg, km.Top):
		m.Top()
	case key.Matches(msg, km.Bottom):
		m.Bottom()
	case key.Matches(msg, km.PageDown):
		m.HalfPageDown()
	case key.Matches(msg, km.PageUp):
		m.HalfPageUp()
	case key.Matches(msg, km.Mark):
		m.ToggleMark()
	case key.Matches(msg, km.ClearMarks):
		m.ClearMarks()
	case key.Matches(msg, km.SortNext):
		m.SortNext()
	case key.Matches(msg, km.SortPrev):
		m.SortPrev()
	case key.Matches(msg, km.SortReverse):
		m.ReverseSort()
	default:
		return false
	}
	return true
}

// HandleMouse applies a click or wheel event at (x, y) relative to the
// table's top-left corner. It reports whether the selection may have changed.
func (m *Model) HandleMouse(msg tea.MouseMsg, y int) bool {
	switch msg := msg.(type) {
	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft {
			return m.Click(y)
		}
	case tea.MouseWheelMsg:
		switch msg.Button {
		case tea.MouseWheelDown:
			m.Scroll(3)
			return true
		case tea.MouseWheelUp:
			m.Scroll(-3)
			return true
		}
	}
	return false
}

// ---- internals ----------------------------------------------------------------

func (m *Model) rebuildColumns() {
	m.cols = m.cols[:0]
	hasNS := false
	for _, c := range m.srcCols {
		if c.ID == NamespaceColumnID {
			hasNS = true
		}
	}
	if m.allNS && !hasNS {
		m.cols = append(m.cols, column{Column: render.Column{ID: NamespaceColumnID, Title: "NAMESPACE", MinWidth: 11, Flex: 1}, src: -1})
	}
	for i, c := range m.srcCols {
		if c.Wide && !m.wide {
			continue
		}
		if IsMetric(c.ID) {
			c.Align = render.AlignRight // quantities line up on their unit
		}
		m.cols = append(m.cols, column{Column: c, src: i})
	}
	m.hayValid = false
	m.natValid, m.layoutDirty = false, true
	if m.sortID != "" && m.colIndex(m.sortID) < 0 {
		m.sortID, m.sortDesc = "", false
	}
	m.refresh()
}

func (m *Model) colIndex(id string) int {
	for i, c := range m.cols {
		if c.ID == id {
			return i
		}
	}
	return -1
}

// refresh recomputes the visible index (filter + sort) and restores the
// selection by UID, keeping the selected row at the same screen position.
func (m *Model) refresh() {
	prevCursor, prevOffset := m.cursor, m.offset
	m.index = m.filterIndex()
	m.sortIndex()
	if len(m.index) == 0 {
		m.cursor, m.offset = 0, 0
		return
	}
	found := -1
	if m.selUID != "" {
		for i, ri := range m.index {
			if string(m.rows[ri].UID) == m.selUID {
				found = i
				break
			}
		}
	}
	if found < 0 {
		found = max(0, min(prevCursor, len(m.index)-1))
	}
	m.cursor = found
	m.selUID = string(m.rows[m.index[found]].UID)
	m.offset = m.cursor - (prevCursor - prevOffset)
	m.clampOffset()
}

func (m *Model) cellText(r *render.Row, c *column, now time.Time) (string, render.Cell) {
	if c.src < 0 {
		return r.Namespace, render.Cell{Text: r.Namespace}
	}
	var cell render.Cell
	if c.src < len(r.Cells) {
		cell = r.Cells[c.src]
	}
	if c.Type == render.ColumnAge {
		return ageText(r, c.src, now), cell
	}
	if !cell.Time.IsZero() {
		return TimeText(cell, now), cell
	}
	return cell.Text, cell
}

// TimeText renders a time-relative cell at now (ADR 0004): "{age}" in the
// template (or the whole text when there is none) becomes FormatAge.
func TimeText(cell render.Cell, now time.Time) string {
	age := render.FormatAge(cell.Time, now)
	if cell.Template == "" {
		return age
	}
	return strings.Replace(cell.Template, render.AgePlaceholder, age, 1)
}

// temporal reports whether a time-relative cell is a pure age ("{age}",
// "{age} ago"): such columns sort by time. Templates starting with other
// text ("14 ({age} ago)") sort by that text.
func temporal(cell *render.Cell) bool {
	return !cell.Time.IsZero() && (cell.Template == "" || strings.HasPrefix(cell.Template, render.AgePlaceholder))
}

func columnsEqual(a, b []render.Column) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// MetricsColumnPrefix starts the IDs of the metrics-server columns the
// engine adds to pod and node lists ("metrics.cpu", "metrics.mem.limit").
const MetricsColumnPrefix = "metrics."

// IsMetric reports whether a column shows metrics-server usage: such
// columns are right-aligned and come after SEC in the width priorities.
func IsMetric(id string) bool { return strings.HasPrefix(id, MetricsColumnPrefix) }

// isLimitPercent reports whether a metrics column is a percentage of the
// limit (%CPU/L, %MEM/L), colored by the table when the engine gives no
// health.
func isLimitPercent(c *column) bool {
	return IsMetric(c.ID) && (strings.HasSuffix(c.ID, ".limit") || strings.HasSuffix(c.Title, "/L"))
}

// metricHealth derives the health of a %-of-limit cell ("97%") like the engine: from 95%
// bad, from 80% warn.
func metricHealth(text string) render.Health {
	v, ok := strings.CutSuffix(strings.TrimSpace(text), "%")
	if !ok {
		return render.HealthUnknown
	}
	p := 0
	for _, r := range v {
		if r < '0' || r > '9' {
			break
		}
		p = p*10 + int(r-'0')
	}
	switch {
	case p >= 95:
		return render.HealthBad
	case p >= 80:
		return render.HealthWarn
	}
	return render.HealthUnknown
}

// ageText is the text of an age column: the age of the row, or the cell's
// own text when the row has no date.
func ageText(r *render.Row, src int, now time.Time) string {
	if r.Created.IsZero() && src < len(r.Cells) && r.Cells[src].Text != "" {
		return r.Cells[src].Text
	}
	return render.FormatAge(r.Created, now)
}
