package views

import (
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/theo-mrn/vigie/internal/tui/components/panel"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

type tabSpan struct {
	x0, x1 int
	id     string
}

// DetailPanel is the right-hand panel: tabs from the TabRegistry showing
// the selected object (§2.1).
type DetailPanel struct {
	env    *Env
	insts  map[string]TabInstance
	active string
	// chosen is true once a tab was asked for: until then, a custom
	// resource opens on the first tab of its plugin.
	chosen bool
	target Target
	spans  []tabSpan
}

// NewDetailPanel returns a panel on the Details tab.
func NewDetailPanel(env *Env) *DetailPanel {
	return &DetailPanel{env: env, insts: map[string]TabInstance{}, active: TabDetails}
}

// tabs returns the tabs applying to the current target.
func (p *DetailPanel) tabs() []Tab { return p.env.Tabs.For(p.env, p.target) }

func (p *DetailPanel) inst(id string) TabInstance {
	if in, ok := p.insts[id]; ok {
		return in
	}
	if t, ok := p.env.Tabs.lookup(p.env, p.target, id); ok {
		in := t.New(p.env)
		p.insts[id] = in
		return in
	}
	return nil
}

// Active returns the active tab ID.
func (p *DetailPanel) Active() string { return p.active }

// Target returns the object shown.
func (p *DetailPanel) Target() Target { return p.target }

// SetTarget shows another object (or a new version of the same one).
func (p *DetailPanel) SetTarget(tg Target) tea.Cmd {
	changed := !p.target.same(tg)
	if !changed && p.preferred(tg) == p.active && tg.Row.ResourceVersion == p.target.Row.ResourceVersion && tg.Valid == p.target.Valid {
		p.target = tg
		return nil
	}
	p.target = tg
	prev := p.active
	p.active = p.preferred(tg)
	p.ensureActiveApplies()
	if prev != p.active {
		if d, ok := p.insts[prev].(tabDeactivator); ok {
			d.Deactivate()
		}
	}
	var cmds []tea.Cmd
	for id, in := range p.insts {
		cmds = append(cmds, in.SetTarget(tg, changed, id == p.active))
	}
	if _, ok := p.insts[p.active]; !ok {
		if in := p.inst(p.active); in != nil {
			cmds = append(cmds, in.SetTarget(tg, true, true))
		}
	}
	return tea.Batch(cmds...)
}

// preferred is the tab to show for a target: the active one, or the first
// one of a custom resource while none was chosen.
func (p *DetailPanel) preferred(tg Target) string {
	if p.chosen || !tg.Valid || !tg.Kind.CRD {
		return p.active
	}
	return p.env.Tabs.For(p.env, tg)[0].ID()
}

func (p *DetailPanel) ensureActiveApplies() {
	for _, t := range p.tabs() {
		if t.ID() == p.active {
			return
		}
	}
	p.active = TabDetails
}

// SetTab switches to a tab by ID (ignored when it does not apply).
func (p *DetailPanel) SetTab(id string) tea.Cmd {
	ok := false
	for _, t := range p.tabs() {
		if t.ID() == id {
			ok = true
		}
	}
	if !ok {
		return nil
	}
	if id != p.active {
		if d, isD := p.insts[p.active].(tabDeactivator); isD {
			d.Deactivate()
		}
	}
	p.active, p.chosen = id, true
	in := p.inst(id)
	return tea.Batch(in.SetTarget(p.target, false, true), in.Activate())
}

// StepTab moves to the next (d=1) or previous (d=-1) tab.
func (p *DetailPanel) StepTab(d int) tea.Cmd {
	ts := p.tabs()
	if len(ts) == 0 {
		return nil
	}
	i := 0
	for j, t := range ts {
		if t.ID() == p.active {
			i = j
		}
	}
	i = (i + d + len(ts)) % len(ts)
	return p.SetTab(ts[i].ID())
}

// Suspend deactivates the tabs: the view is hidden under another one.
func (p *DetailPanel) Suspend() {
	for _, in := range p.insts {
		if d, ok := in.(tabDeactivator); ok {
			d.Deactivate()
		}
	}
}

// Resume reactivates the visible tab.
func (p *DetailPanel) Resume() tea.Cmd {
	if in, ok := p.insts[p.active]; ok {
		return in.Activate()
	}
	return nil
}

// Capturing reports whether the active tab's input has focus.
func (p *DetailPanel) Capturing() bool {
	c, ok := p.insts[p.active].(tabCapturer)
	return ok && c.Capturing()
}

// ClaimsKey reports whether the active tab uses a global key.
func (p *DetailPanel) ClaimsKey(msg tea.KeyPressMsg) bool {
	c, ok := p.insts[p.active].(tabClaimer)
	return ok && c.ClaimsKey(msg)
}

// Update forwards asynchronous messages to the tabs.
func (p *DetailPanel) Update(msg tea.Msg) tea.Cmd {
	var cmds []tea.Cmd
	for _, in := range p.insts {
		cmds = append(cmds, in.Update(msg))
	}
	return tea.Batch(cmds...)
}

// HandleKey handles a key when the panel has focus.
func (p *DetailPanel) HandleKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	km := p.env.Keys
	if !p.Capturing() {
		switch {
		case key.Matches(msg, km.NextTab), msg.String() == "right":
			return true, p.StepTab(1)
		case key.Matches(msg, km.PrevTab), msg.String() == "left":
			return true, p.StepTab(-1)
		}
	}
	if in := p.inst(p.active); in != nil {
		return in.HandleKey(msg)
	}
	return false, nil
}

// HandleMouse handles a mouse event relative to the panel's top-left.
func (p *DetailPanel) HandleMouse(msg tea.MouseMsg) tea.Cmd {
	m := msg.Mouse()
	if _, click := msg.(tea.MouseClickMsg); click && m.Y == 0 {
		for _, s := range p.spans {
			if m.X >= s.x0 && m.X < s.x1 {
				return p.SetTab(s.id)
			}
		}
		return nil
	}
	if in := p.inst(p.active); in != nil {
		return in.HandleMouse(relMouse(msg, rect{x: 2, y: 1}))
	}
	return nil
}

// KeyHelp returns the bindings of the panel when focused.
func (p *DetailPanel) KeyHelp() []key.Binding {
	km := p.env.Keys
	out := []key.Binding{
		key.NewBinding(key.WithKeys("]"), key.WithHelp("[ ]", "tabs")),
	}
	if in := p.inst(p.active); in != nil {
		out = append(out, in.KeyHelp()...)
	}
	return append(out, km.Fullscreen, key.NewBinding(key.WithKeys("tab"), key.WithHelp("tab", "back to list")))
}

// Busy reports whether a tab is loading.
func (p *DetailPanel) Busy() bool {
	if in, ok := p.insts[p.active]; ok {
		return in.Busy()
	}
	return false
}

// Close cancels pending work of every tab.
func (p *DetailPanel) Close() {
	for _, in := range p.insts {
		in.Close()
	}
}

// View renders the bordered panel with its tab bar, w×h.
func (p *DetailPanel) View(w, h int, focused bool, grip panel.Grip) string {
	th := p.env.Theme
	s := &th.S
	iw, ih := panel.Inner(w, h)
	in := p.inst(p.active)
	body := ""
	status := ""
	if in != nil && iw > 0 && ih > 0 {
		body = in.View(iw, ih, focused)
		status = in.Status()
	}

	// Tab bar in the top border; spans record click targets.
	ts := p.tabs()
	p.spans = p.spans[:0]
	var bar strings.Builder
	x := panel.TitleX(th)
	// Flat themes draw tabs as pills (" Details "), side by side; boxed
	// ones as words separated by dots.
	sep, sepW := s.Faint.Render(" "+th.Icons.Dot+" "), 3
	active := s.TabActive
	if th.Flat {
		sep, sepW, active = " ", 1, s.TabPill
	}
	widths := make([]int, len(ts))
	idx := 0
	for i, t := range ts {
		widths[i] = tabLabelWidth(th, t, t.ID() == p.active)
		if t.ID() == p.active {
			idx = i
		}
	}
	lo, hi := tabWindow(widths, sepW, idx, w-6)
	if lo > 0 { // an arrow stands for the tabs hidden on its side
		bar.WriteString(s.Faint.Render("‹ "))
		p.spans = append(p.spans, tabSpan{x0: x, x1: x + tabArrowW, id: ts[lo-1].ID()})
		x += tabArrowW
	}
	for i := lo; i < hi; i++ {
		t := ts[i]
		if i > lo {
			bar.WriteString(sep)
			x += sepW
		}
		st := s.TabInactive
		if i == idx {
			st = active
		}
		bar.WriteString(tabLabel(th, t, st, i == idx))
		p.spans = append(p.spans, tabSpan{x0: x, x1: x + widths[i], id: t.ID()})
		x += widths[i]
	}
	if hi < len(ts) {
		bar.WriteString(s.Faint.Render(" ›"))
		p.spans = append(p.spans, tabSpan{x0: x, x1: x + tabArrowW, id: ts[hi].ID()})
	}
	right := ""
	if p.target.Valid {
		name := p.target.Ref.Name
		if p.target.Ref.Namespace != "" {
			name = p.target.Ref.Namespace + "/" + name
		}
		if room := w - 6 - textutil.StyledWidth(bar.String()) - 3; room > 8 {
			right = s.Muted.Render(textutil.Truncate(name, room, th.Icons.Ellipsis))
		}
	}
	footer := ""
	if status != "" {
		footer = s.Faint.Render(status)
	}
	return panel.Render(th, panel.Box{
		Width: w, Height: h, Title: bar.String(), Right: right, Footer: footer,
		Focused: focused, Body: body, Grip: grip, Tint: theme.TintRaised,
	})
}

// tabArrowW is the width of "‹ " and " ›".
const tabArrowW = 2

// tabWindow returns the range [lo, hi) of tabs shown in room columns: all of
// them when they fit, else the first ones, shifted just enough to the right
// to keep the active tab visible. The active tab is always in the range.
func tabWindow(widths []int, sepW, active, room int) (lo, hi int) {
	n := len(widths)
	if n == 0 {
		return 0, 0
	}
	for lo = 0; ; lo++ {
		used := widths[lo]
		if lo > 0 {
			used += tabArrowW
		}
		for hi = lo + 1; hi < n; hi++ {
			next := used + sepW + widths[hi]
			need := next
			if hi < n-1 {
				need += tabArrowW
			}
			if need > room {
				break
			}
			used = next
		}
		if active < hi || lo == active {
			return lo, hi
		}
	}
}

// tabLabel is a tab's title in the tab bar; a contributed tab carries a
// faint origin marker ("History◇").
func tabLabel(th *theme.Theme, t Tab, st lipgloss.Style, active bool) string {
	title := t.Title()
	if th.Flat && active { // the active tab is a pill
		title = " " + title + " "
	}
	if t.Source().IsBuiltin() {
		return st.Render(title)
	}
	return st.Render(title) + th.S.Faint.Render(th.Icons.Plugin)
}

func tabLabelWidth(th *theme.Theme, t Tab, active bool) int {
	w := textutil.Width(t.Title())
	if th.Flat && active {
		w += 2
	}
	if !t.Source().IsBuiltin() {
		w += textutil.Width(th.Icons.Plugin)
	}
	return w
}
