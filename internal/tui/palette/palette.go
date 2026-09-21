package palette

import (
	"slices"
	"sort"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/sahilm/fuzzy"

	"github.com/theo-mrn/vigie/internal/tui/components/input"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// History remembers the IDs of chosen entries, most recent first.
type History struct {
	ids []string
	max int
	gen int
}

// NewHistory returns a history keeping at most n entries.
func NewHistory(n int) *History { return &History{max: n} }

// Push records a chosen entry.
func (h *History) Push(id string) {
	h.gen++
	h.ids = slices.DeleteFunc(h.ids, func(s string) bool { return s == id })
	h.ids = append([]string{id}, h.ids...)
	if h.max > 0 && len(h.ids) > h.max {
		h.ids = h.ids[:h.max]
	}
}

// Rank returns the position of an ID (0 = most recent) or -1.
func (h *History) Rank(id string) int { return slices.Index(h.ids, id) }

// IDs returns the remembered IDs, most recent first.
func (h *History) IDs() []string { return slices.Clone(h.ids) }

// Load replaces the history with persisted IDs (most recent first).
func (h *History) Load(ids []string) {
	h.ids = nil
	for i := len(ids) - 1; i >= 0; i-- {
		if ids[i] != "" {
			h.Push(ids[i])
		}
	}
	h.gen = 0
}

// Gen changes each time an entry is pushed: the root saves the history
// when it moved.
func (h *History) Gen() int { return h.gen }

// maxRecent is the number of recent entries shown with an empty query.
const maxRecent = 5

// item is one line of the result list: a category header or an entry.
type item struct {
	header  string
	entry   int   // index in entries
	matched []int // byte offsets matched in the title
}

// Model is the palette state.
type Model struct {
	th      *theme.Theme
	entries []Entry
	history *History
	input   input.Model
	items   []item
	sel     int // index in items (never a header)
	offset  int
	count   int // number of entries listed
	command bool
	listH   int // lines available for the list at last render
	listTop int // line of the first list item inside the box
}

// New opens a palette over the given entries.
func New(th *theme.Theme, entries []Entry, h *History, query string, command bool) *Model {
	m := &Model{th: th, entries: entries, history: h, command: command, listH: 12}
	prompt := "› "
	if command {
		prompt = ": "
	}
	m.input = input.New(th, prompt, "Search resources, namespaces, contexts, actions…")
	m.input.SetValue(query)
	m.refilter()
	return m
}

// Query returns the current text.
func (m *Model) Query() string { return m.input.Value() }

// Items returns the titles of the listed entries, in order (for tests).
func (m *Model) Items() []string {
	var out []string
	for _, it := range m.items {
		if it.header == "" {
			out = append(out, m.entries[it.entry].Title)
		}
	}
	return out
}

// Selected returns the highlighted entry.
func (m *Model) Selected() (Entry, bool) {
	if m.sel < 0 || m.sel >= len(m.items) || m.items[m.sel].header != "" {
		return Entry{}, false
	}
	return m.entries[m.items[m.sel].entry], true
}

// scopes restrict the search to one category: ":ns pay", ":ctx prod".
var scopes = map[string]string{
	"ns": CatNamespaces, "namespace": CatNamespaces, "namespaces": CatNamespaces,
	"ctx": CatContexts, "context": CatContexts, "contexts": CatContexts,
	">": CatCommands,
}

// parse splits the query into a category scope and the fuzzy text.
func parse(q string) (scope, text string) {
	q = strings.TrimLeft(q, ": ")
	if strings.HasPrefix(q, ">") {
		return CatCommands, strings.TrimSpace(q[1:])
	}
	head, rest, found := strings.Cut(q, " ")
	if cat, ok := scopes[strings.ToLower(head)]; ok && (found || cat != CatCommands) {
		return cat, strings.TrimSpace(rest)
	}
	return "", strings.TrimSpace(q)
}

type scored struct {
	idx     int
	score   int
	matched []int
}

// refilter recomputes the result list from the query.
func (m *Model) refilter() {
	scope, text := parse(m.input.Value())
	exactAlias := ""
	if scope == "" && text != "" && !strings.Contains(text, " ") {
		exactAlias = strings.ToLower(text)
	}
	var res []scored
	if text == "" {
		for i, e := range m.entries {
			if scope != "" && e.Category != scope {
				continue
			}
			res = append(res, scored{idx: i})
		}
	} else {
		// Fuzzy-match titles, then keywords; keep the best per entry.
		best := map[int]*scored{}
		var titles []string
		var owners []int
		for i, e := range m.entries {
			if scope != "" && e.Category != scope {
				continue
			}
			titles = append(titles, e.Title)
			owners = append(owners, i)
		}
		for _, mt := range fuzzy.Find(text, titles) {
			i := owners[mt.Index]
			best[i] = &scored{idx: i, score: mt.Score + 10, matched: mt.MatchedIndexes}
		}
		var kws []string
		var kwOwners []int
		for _, i := range owners {
			for _, k := range m.entries[i].Keywords {
				if k != "" {
					kws = append(kws, k)
					kwOwners = append(kwOwners, i)
				}
			}
		}
		for _, mt := range fuzzy.Find(text, kws) {
			i := kwOwners[mt.Index]
			sc := mt.Score
			if strings.EqualFold(mt.Str, text) {
				sc += 1000 // exact alias: ":po", ":deploy"
			}
			if b, ok := best[i]; !ok || sc > b.score {
				matched := []int(nil)
				if ok {
					matched = b.matched
				}
				best[i] = &scored{idx: i, score: sc, matched: matched}
			}
		}
		for _, s := range best {
			e := m.entries[s.idx]
			if exactAlias != "" && strings.EqualFold(e.Title, exactAlias) {
				s.score += 1000
			}
			if exactAlias != "" && slices.Contains(e.Aliases, exactAlias) {
				s.score += aliasBoost // a user alias beats a built-in one
			}
			if r := m.history.Rank(e.ID); r >= 0 {
				s.score += max(0, 40-4*r) // recent entries first
			}
			res = append(res, *s)
		}
	}
	m.items = m.group(res, text == "" && scope == "")
	m.sel = -1
	m.move(1)
	m.offset = 0
	m.ensureVisible()
}

// group orders results by category and inserts headers. With an empty
// query, recent entries come first in their own group.
func (m *Model) group(res []scored, showRecent bool) []item {
	byCat := map[string][]scored{}
	catScore := map[string]int{}
	m.count = len(res)
	var recent []scored
	if showRecent {
		for _, id := range m.history.IDs() {
			for _, r := range res {
				if m.entries[r.idx].ID == id {
					recent = append(recent, r)
					break
				}
			}
			if len(recent) == maxRecent {
				break
			}
		}
	}
	for _, r := range res {
		c := m.entries[r.idx].Category
		byCat[c] = append(byCat[c], r)
		if s, ok := catScore[c]; !ok || r.score > s {
			catScore[c] = r.score
		}
	}
	cats := make([]string, 0, len(byCat))
	for c := range byCat {
		cats = append(cats, c)
	}
	order := func(c string) int {
		if i := slices.Index(categoryOrder, c); i >= 0 {
			return i
		}
		return len(categoryOrder)
	}
	sort.SliceStable(cats, func(i, j int) bool {
		if !showRecent && catScore[cats[i]] != catScore[cats[j]] {
			return catScore[cats[i]] > catScore[cats[j]]
		}
		if order(cats[i]) != order(cats[j]) {
			return order(cats[i]) < order(cats[j])
		}
		return cats[i] < cats[j]
	})
	var out []item
	if len(recent) > 0 {
		out = append(out, item{header: CatRecent})
		for _, r := range recent {
			out = append(out, item{entry: r.idx, matched: r.matched})
		}
	}
	for _, c := range cats {
		list := byCat[c]
		if !showRecent {
			sort.SliceStable(list, func(i, j int) bool { return list[i].score > list[j].score })
		}
		out = append(out, item{header: c})
		for _, r := range list {
			out = append(out, item{entry: r.idx, matched: r.matched})
		}
	}
	return out
}

// move moves the selection by d entries, skipping headers.
func (m *Model) move(d int) {
	if len(m.items) == 0 {
		m.sel = -1
		return
	}
	i := m.sel
	for range m.items {
		i += d
		if i < 0 || i >= len(m.items) {
			return
		}
		if m.items[i].header == "" {
			m.sel = i
			m.ensureVisible()
			return
		}
	}
}

func (m *Model) ensureVisible() {
	h := max(1, m.listH)
	if m.sel < 0 || len(m.items) == 0 {
		m.offset = 0
		return
	}
	if m.sel < m.offset {
		m.offset = m.sel
		// Show the category header above the first entry.
		if m.offset > 0 && m.items[m.offset-1].header != "" {
			m.offset--
		}
	}
	if m.sel >= m.offset+h {
		m.offset = m.sel - h + 1
	}
}

// Update handles a message. closed is true when the palette must close; cmd
// then carries the chosen entry's message, if any.
func (m *Model) Update(msg tea.Msg) (cmd tea.Cmd, closed bool) {
	switch msg := msg.(type) {
	case tea.MouseWheelMsg:
		switch msg.Button {
		case tea.MouseWheelDown:
			m.move(1)
		case tea.MouseWheelUp:
			m.move(-1)
		}
	case tea.PasteMsg:
		if m.input.Update(msg) {
			m.refilter()
		}
	case tea.KeyPressMsg:
		switch msg.String() {
		case "esc", "ctrl+k", "ctrl+c":
			return nil, true
		case "enter":
			return m.choose()
		case "down", "ctrl+n", "ctrl+j", "tab":
			m.move(1)
		case "up", "ctrl+p", "shift+tab":
			m.move(-1)
		case "pgdown":
			for range max(1, m.listH-1) {
				m.move(1)
			}
		case "pgup":
			for range max(1, m.listH-1) {
				m.move(-1)
			}
		default:
			if msg.String() == "backspace" && m.input.Value() == "" && m.command {
				return nil, true // backspace on an empty ":" closes, like vim
			}
			if m.input.Update(msg) {
				m.refilter()
			}
		}
	}
	return nil, false
}

// Click selects (and runs) the entry at line y of the palette box.
func (m *Model) Click(y int) (tea.Cmd, bool) {
	i := m.offset + y - m.listTop
	if y < m.listTop || i < 0 || i >= len(m.items) || i >= m.offset+m.listH || m.items[i].header != "" {
		return nil, false
	}
	m.sel = i
	return m.choose()
}

func (m *Model) choose() (tea.Cmd, bool) {
	if text := strings.TrimSpace(strings.TrimLeft(m.input.Value(), ":")); text == "q" || text == "q!" || text == "quit" {
		return msgs.Cmd(msgs.Command{ID: msgs.CmdQuit}), true
	}
	e, ok := m.Selected()
	if !ok {
		return nil, false
	}
	m.history.Push(e.ID)
	return msgs.Cmd(e.Msg), true
}

// View renders the palette box, w wide and at most h tall.
func (m *Model) View(w, h int) string {
	th := m.th
	s := &th.S
	box := th.Icons.Box
	inner := w - 4
	bs := s.BorderFocus.Inherit(s.Surface)
	sp := s.Surface.Render(" ")

	title := " Command palette "
	if m.command {
		title = " Command "
	}
	lines := make([]string, 0, m.listH+4)
	lines = append(lines, m.inputLine(inner), s.SurfaceBorder.Foreground(th.Border).Render(strings.Repeat(box.H, inner)))
	m.listTop = 3 // border + input + separator
	m.listH = max(1, min(len(m.items), h-2-3-1))
	m.ensureVisible()
	if len(m.items) == 0 {
		lines = append(lines, padTo(th, on(th, s.SurfaceMuted, "No matching command."), inner))
	}
	for i := m.offset; i < len(m.items) && i < m.offset+m.listH; i++ {
		lines = append(lines, m.itemLine(m.items[i], i == m.sel, inner))
	}
	footer := on(th, s.SurfaceMuted, plural(m.count, "result")) + on(th, s.SurfaceMuted, "  "+th.Icons.Dot+"  ") +
		on(th, s.HelpKey, "↑↓") + on(th, s.SurfaceMuted, " move  ") + on(th, s.HelpKey, "⏎") + on(th, s.SurfaceMuted, " run  ") +
		on(th, s.HelpKey, "esc") + on(th, s.SurfaceMuted, " close")
	lines = append(lines, padTo(th, footer, inner))

	var b strings.Builder
	b.WriteString(bs.Render(box.TL + box.H))
	b.WriteString(s.SurfaceTitle.Render(title))
	b.WriteString(bs.Render(strings.Repeat(box.H, max(0, w-3-textutil.Width(title))) + box.TR))
	for _, l := range lines {
		b.WriteByte('\n')
		b.WriteString(bs.Render(box.V) + sp + padTo(th, l, inner) + sp + bs.Render(box.V))
	}
	b.WriteByte('\n')
	b.WriteString(bs.Render(box.BL + strings.Repeat(box.H, w-2) + box.BR))
	return b.String()
}

func (m *Model) inputLine(w int) string {
	m.input.Surface = &m.th.S.Surface
	return m.input.View(w, true)
}

func (m *Model) itemLine(it item, selected bool, w int) string {
	th := m.th
	s := &th.S
	if it.header != "" {
		return on(th, s.SurfaceMuted.Bold(true), strings.ToUpper(it.header))
	}
	e := m.entries[it.entry]
	base := s.Surface
	if selected {
		base = s.Selected
	}
	render := func(text string, fg lipgloss.Style) string { return fg.Inherit(base).Render(text) }
	marker := " "
	if selected {
		marker = th.Icons.Cursor
	}
	right := ""
	rw := 0
	if badge := th.Origin(e.Source); badge != "" {
		right += render(badge+"  ", s.Badge)
		rw += textutil.Width(badge) + 2
	}
	if e.Hint != "" {
		right += render(e.Hint, s.HelpKey)
		rw += textutil.Width(e.Hint)
	}
	titleW := w - 2 - rw - 1
	title := textutil.Truncate(e.Title, max(1, titleW), th.Icons.Ellipsis)
	var b strings.Builder
	b.WriteString(render(marker+" ", s.Accent))
	titleStyle := s.Base
	if e.Danger {
		titleStyle = s.Danger
	}
	b.WriteString(highlight(title, it.matched, titleStyle.Inherit(base), s.Match.Inherit(base)))
	used := 2 + textutil.Width(title)
	if e.Detail != "" && used+3 < 2+titleW {
		d := textutil.Truncate(e.Detail, 2+titleW-used-2, th.Icons.Ellipsis)
		b.WriteString(render("  "+d, s.Muted))
		used += 2 + textutil.Width(d)
	}
	if gap := w - used - rw; gap > 0 {
		b.WriteString(base.Render(strings.Repeat(" ", gap)))
	}
	b.WriteString(right)
	return b.String()
}

func highlight(text string, matched []int, base, hl lipgloss.Style) string {
	if len(matched) == 0 {
		return base.Render(text)
	}
	set := map[int]bool{}
	for _, i := range matched {
		set[i] = true
	}
	var b, seg strings.Builder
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
		if set[i] != cur {
			flush()
			cur = set[i]
		}
		seg.WriteRune(r)
	}
	flush()
	return b.String()
}

func on(th *theme.Theme, st lipgloss.Style, text string) string {
	return st.Inherit(th.S.Surface).Render(text)
}

func padTo(th *theme.Theme, l string, w int) string {
	l = textutil.TruncateStyled(l, w, th.Icons.Ellipsis)
	if gap := w - textutil.StyledWidth(l); gap > 0 {
		l += th.S.Surface.Render(strings.Repeat(" ", gap))
	}
	return l
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.Itoa(n) + " " + word + "s"
}
