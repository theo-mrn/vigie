package views

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/components/input"
	"github.com/theo-mrn/vigie/internal/tui/components/panel"
	"github.com/theo-mrn/vigie/internal/tui/components/table"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
)

// tableData is what a table view shows.
type tableData struct {
	cols    []render.Column
	rows    []render.Row
	err     error
	loading bool
	// header lines above the table (summary, filters), pre-styled.
	header []string
	// right is shown in the top border (counts, scanner…).
	right string
	// empty overrides the spec's empty text.
	empty string
}

// tableSpec configures a TableView: a bordered table fed by load, used by
// the port-forwards, audit, security overview and who-can views.
type tableSpec struct {
	title string
	// badge is shown after the title, faint (origin of a contributed view).
	badge string
	empty string
	// load returns the data; it runs on the UI goroutine and must only read
	// caches (asynchronous sources set loading and reload on their message).
	load func(v *TableView) tableData
	// onTick reloads on the root's one-second tick (polled engine state).
	onTick bool
	// keys handles view-specific keys before the table.
	keys func(v *TableView, msg tea.KeyPressMsg) (bool, tea.Cmd)
	// update handles the view's asynchronous messages.
	update func(v *TableView, msg tea.Msg) tea.Cmd
	help   func(v *TableView) []key.Binding
	// enter is called with the selected row.
	enter func(v *TableView, row render.Row) tea.Cmd
	// selection maps the selected row to a selection (security line).
	selection func(v *TableView, row render.Row) Selection
	// detail, when set, shows a detail panel for the rows it returns a
	// target for (beside the table, or under it when the view is narrow).
	detail func(v *TableView, row render.Row) (Target, bool)
	// query, when set, is an always-available input above the table ("verb
	// resource [namespace]"); submit runs on enter.
	query  *queryInput
	init   func(v *TableView) tea.Cmd
	closer func(v *TableView)
}

type queryInput struct {
	prompt, placeholder string
	submit              func(v *TableView, q string) tea.Cmd
}

// TableView is a generic bordered table screen.
type TableView struct {
	env  *Env
	id   int
	spec tableSpec

	table     table.Model
	data      tableData
	filter    input.Model
	filtering bool
	query     input.Model
	querying  bool
	state     any // view-specific state

	panel      *DetailPanel // nil until a row has details
	panelShown bool         // the panel has a target
	panelFocus bool
	panelBox   rect
}

func newTableView(env *Env, spec tableSpec) *TableView {
	v := &TableView{env: env, id: env.NewID(), spec: spec}
	v.table = table.New(env.Theme, env.Now)
	v.table.SetEmptyText(spec.empty)
	v.filter = input.New(env.Theme, "/ ", "fuzzy filter")
	if spec.query != nil {
		v.query = input.New(env.Theme, spec.query.prompt, spec.query.placeholder)
		v.querying = true
	}
	return v
}

// ID implements View.
func (v *TableView) ID() int { return v.id }

// Title implements View.
func (v *TableView) Title() string { return v.spec.title }

// Table exposes the table (tests).
func (v *TableView) Table() *table.Model { return &v.table }

// Capturing implements View.
func (v *TableView) Capturing() bool {
	return v.filtering || v.querying || (v.panelFocus && v.panel.Capturing())
}

// Suspend is called when another view is pushed on top.
func (v *TableView) Suspend() {
	if v.panel != nil {
		v.panel.Suspend()
	}
}

// Resume is called when the view is on top again.
func (v *TableView) Resume() tea.Cmd {
	if v.panel != nil && v.panelShown {
		return v.panel.Resume()
	}
	return nil
}

// syncPanel points the detail panel at the selected row.
func (v *TableView) syncPanel() tea.Cmd {
	if v.spec.detail == nil {
		return nil
	}
	tg, shown := Target{}, false
	if r, ok := v.table.Selected(); ok {
		tg, shown = v.spec.detail(v, r)
	}
	v.panelShown = shown
	if !shown {
		v.panelFocus = false
		if v.panel == nil {
			return nil
		}
		return v.panel.SetTarget(Target{})
	}
	if v.panel == nil {
		v.panel = NewDetailPanel(v.env)
		if ts := v.env.Tabs.For(v.env, tg); len(ts) > 1 {
			v.panel.active = ts[len(ts)-1].ID()
			for _, t := range ts { // the contributed tab: the row is already on screen
				if !t.Source().IsBuiltin() {
					v.panel.active = t.ID()
					break
				}
			}
		}
	}
	return v.panel.SetTarget(tg)
}

// panelVisible reports whether the detail panel is drawn.
func (v *TableView) panelVisible() bool { return v.panelShown && !v.env.Layout.Collapsed }

// focusPanel shows the detail panel, if any, and gives it the keyboard.
func (v *TableView) focusPanel() tea.Cmd {
	if !v.panelShown {
		return nil
	}
	v.env.Layout.Collapsed = false
	v.panelFocus = true
	return nil
}

// Busy implements View.
func (v *TableView) Busy() bool {
	return v.data.loading || (v.panel != nil && v.panelVisible() && v.panel.Busy())
}

// Selection implements View.
func (v *TableView) Selection() Selection {
	r, ok := v.table.Selected()
	if !ok || v.spec.selection == nil {
		return Selection{}
	}
	return v.spec.selection(v, r)
}

// Init implements View.
func (v *TableView) Init() tea.Cmd {
	v.reload()
	if v.spec.init != nil {
		return v.spec.init(v)
	}
	return nil
}

// Close implements View.
func (v *TableView) Close() {
	if v.spec.closer != nil {
		v.spec.closer(v)
	}
	if v.panel != nil {
		v.panel.Close()
	}
}

// ClearMarks unmarks every row (after a bulk action).
func (v *TableView) ClearMarks() { v.table.ClearMarks() }

func (v *TableView) reload() {
	if v.spec.load == nil {
		return
	}
	v.data = v.spec.load(v)
	if v.data.empty != "" {
		v.table.SetEmptyText(v.data.empty)
	} else {
		v.table.SetEmptyText(v.spec.empty)
	}
	v.table.SetData(v.data.cols, v.data.rows)
}

// Update implements View.
func (v *TableView) Update(msg tea.Msg) (View, tea.Cmd) {
	cmd := v.update(msg)
	if v.spec.detail == nil {
		return v, cmd
	}
	// Any message may change the rows or the selection.
	cmds := []tea.Cmd{cmd, v.syncPanel()}
	if v.panel != nil {
		switch msg.(type) {
		case tea.KeyPressMsg, tea.MouseMsg, tea.PasteMsg:
		default:
			cmds = append(cmds, v.panel.Update(msg))
		}
	}
	return v, tea.Batch(cmds...)
}

func (v *TableView) update(msg tea.Msg) tea.Cmd {
	switch m := msg.(type) {
	case TickMsg:
		if v.spec.onTick {
			v.reload()
		}
	case tea.KeyPressMsg:
		return v.handleKey(m)
	case tea.MouseMsg:
		return v.handleMouse(m)
	case tea.PasteMsg:
		switch {
		case v.panelFocus && v.panel.Capturing():
			return v.panel.Update(m)
		case v.querying:
			v.query.Update(m)
		case v.filtering:
			if v.filter.Update(m) {
				v.table.SetFilter(v.filter.Value())
			}
		}
		return nil
	}
	if v.spec.update != nil {
		return v.spec.update(v, msg)
	}
	return nil
}

func (v *TableView) handleMouse(m tea.MouseMsg) tea.Cmd {
	ms := m.Mouse()
	_, click := m.(tea.MouseClickMsg)
	if v.panelVisible() && v.panelBox.contains(ms.X, ms.Y) {
		if click {
			v.panelFocus = true
		}
		return v.panel.HandleMouse(relMouse(m, v.panelBox))
	}
	if click {
		v.panelFocus = false
	}
	v.table.HandleMouse(m, ms.Y-1-len(v.data.header)-v.inputLines())
	return nil
}

func (v *TableView) inputLines() int {
	n := 0
	if v.spec.query != nil {
		n++
	}
	if v.filtering {
		n++
	}
	return n
}

func (v *TableView) handleKey(msg tea.KeyPressMsg) tea.Cmd {
	km := v.env.Keys
	if v.querying {
		switch msg.String() {
		case "esc":
			if v.query.Value() != "" && len(v.table.Rows()) == 0 {
				v.query.Reset()
				return nil
			}
			if len(v.table.Rows()) == 0 && v.query.Value() == "" {
				return msgs.Cmd(msgs.Pop{})
			}
			v.querying = false
			return nil
		case "enter":
			q := strings.TrimSpace(v.query.Value())
			if q == "" {
				return nil
			}
			v.querying = false
			return v.spec.query.submit(v, q)
		case "down", "tab":
			v.querying = false
			return nil
		}
		v.query.Update(msg)
		return nil
	}
	if v.filtering {
		switch msg.String() {
		case "esc":
			v.filtering = false
			v.filter.Reset()
			v.table.SetFilter("")
		case "enter":
			v.filtering = false
		default:
			if v.filter.Update(msg) {
				v.table.SetFilter(v.filter.Value())
			}
		}
		return nil
	}
	if v.panelShown {
		switch {
		case v.panelFocus && v.panel.Capturing():
			_, cmd := v.panel.HandleKey(msg)
			return cmd
		case key.Matches(msg, km.NextPanel):
			if v.panelFocus {
				v.panelFocus = false
				return nil
			}
			return v.focusPanel()
		case key.Matches(msg, km.Collapse):
			v.env.Layout.Collapsed = !v.env.Layout.Collapsed
			v.panelFocus = v.panelFocus && !v.env.Layout.Collapsed
			return nil
		case v.panelFocus:
			if ok, cmd := v.panel.HandleKey(msg); ok {
				return cmd
			}
			if key.Matches(msg, km.Back) {
				v.panelFocus = false
				return nil
			}
			return v.actionKey(msg)
		case key.Matches(msg, km.PrevTab):
			return v.panel.StepTab(-1)
		case key.Matches(msg, km.NextTab):
			return v.panel.StepTab(1)
		}
	}
	if v.spec.keys != nil {
		if ok, cmd := v.spec.keys(v, msg); ok {
			return cmd
		}
	}
	switch {
	case v.spec.query != nil && (msg.String() == "e" || msg.String() == "tab"):
		v.querying = true
		return nil
	case key.Matches(msg, km.Filter):
		v.filtering = true
		v.filter.SetValue(v.table.Filter())
		return nil
	case key.Matches(msg, km.Enter):
		if r, ok := v.table.Selected(); ok && v.spec.enter != nil {
			return v.spec.enter(v, r)
		}
		return nil
	case key.Matches(msg, km.Back):
		if v.table.Filter() != "" {
			v.filter.Reset()
			v.table.SetFilter("")
			return nil
		}
		if v.table.MarkedCount() > 0 {
			v.table.ClearMarks()
			return nil
		}
		return msgs.Cmd(msgs.Pop{})
	}
	if v.table.HandleKey(msg, km) {
		return nil
	}
	return v.actionKey(msg)
}

// actionKey runs the action of the selection bound to a key.
func (v *TableView) actionKey(msg tea.KeyPressMsg) tea.Cmd {
	sel := v.Selection()
	if !sel.HasKind || len(sel.Refs) == 0 {
		return nil
	}
	d, ok := v.env.Keys.MatchAction(msg, v.env.Engine.Actions(sel.Kind))
	if !ok {
		return nil
	}
	return msgs.Cmd(msgs.RunAction{Action: d})
}

// KeyHelp implements View.
func (v *TableView) KeyHelp() []key.Binding {
	km := v.env.Keys
	if v.querying {
		return []key.Binding{
			key.NewBinding(key.WithKeys("enter"), key.WithHelp(km.Label("enter"), "ask")),
			key.NewBinding(key.WithKeys("down"), key.WithHelp("↓", "results")),
			key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back")),
		}
	}
	if v.filtering {
		return []key.Binding{
			key.NewBinding(key.WithKeys("enter"), key.WithHelp(km.Label("enter"), "apply")),
			key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "clear")),
		}
	}
	if v.panelFocus && v.panelVisible() {
		return v.panel.KeyHelp()
	}
	var out []key.Binding
	if v.spec.help != nil {
		out = append(out, v.spec.help(v)...)
	}
	if v.spec.query != nil {
		out = append(out, key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "edit query")))
	}
	return append(out, km.Filter, key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back")))
}

// View implements View.
func (v *TableView) View(w, h int) string {
	if w <= 0 || h <= 0 {
		return ""
	}
	v.panelBox = rect{}
	if !v.panelVisible() {
		return v.tableBox(w, h)
	}
	lay := &v.env.Layout
	if lay.Stacked(w, h) {
		top := lay.ListHeight(h)
		v.panelBox = rect{y: top, w: w, h: h - top}
		return v.tableBox(w, top) + "\n" + v.panel.View(w, h-top, v.panelFocus && !v.env.Blurred, panel.GripNone)
	}
	left := lay.ListWidth(w)
	v.panelBox = rect{x: left, w: w - left, h: h}
	return joinH(v.tableBox(left, h), v.panel.View(w-left, h, v.panelFocus && !v.env.Blurred, panel.GripNone))
}

// tableBox renders the bordered table.
func (v *TableView) tableBox(w, h int) string {
	th := v.env.Theme
	s := &th.S
	iw, ih := panel.Inner(w, h)
	title := s.PanelTitleFocus.Render(v.spec.title)
	if n := v.table.Total(); n > 0 || v.data.err == nil {
		count := fmt.Sprintf(" (%d)", v.table.Total())
		if v.table.Filtering() {
			count = fmt.Sprintf(" (%d/%d)", v.table.Len(), v.table.Total())
		}
		title += s.Muted.Render(count)
	}
	if f := v.table.Filter(); f != "" && !v.filtering {
		title += s.Muted.Render(" "+th.Icons.Dot+" ") + s.Accent.Render(th.Icons.Filter+" "+f)
	}
	if n := v.table.MarkedCount(); n > 0 {
		title += s.Muted.Render(" "+th.Icons.Dot+" ") + s.Marked.Render(fmt.Sprintf("%s %d marked", th.Icons.Marked, n))
	}
	if v.spec.badge != "" {
		title += "  " + s.Badge.Render(v.spec.badge)
	}
	footer := ""
	if v.table.Len() > 0 {
		footer = s.Faint.Render(fmt.Sprintf("%d of %d", v.table.Cursor()+1, v.table.Len()))
	}
	footerLeft := ""
	if n := v.table.HiddenColumns(); n > 0 {
		footerLeft = s.Faint.Render(fmt.Sprintf("+%d columns", n))
	}

	var lines []string
	if v.spec.query != nil {
		lines = append(lines, v.query.View(iw, v.querying))
	}
	for _, l := range v.data.header {
		lines = append(lines, textutil.TruncateStyled(l, iw, th.Icons.Ellipsis))
	}
	if v.filtering {
		lines = append(lines, v.filter.View(iw, true))
	}
	rest := max(1, ih-len(lines))
	switch {
	case v.data.err != nil:
		lines = append(lines, stateMessage(v.env, iw, rest, s.Danger.Render(th.Icons.Error+" "+errHeadline(v.data.err)), errText(v.data.err), ""))
	case v.data.loading && len(v.data.rows) == 0:
		lines = append(lines, stateMessage(v.env, iw, rest, s.Accent.Render(v.env.SpinnerFrame())+" "+s.Muted.Render("Loading…"), "", ""))
	default:
		v.table.SetSize(iw, rest)
		v.table.SetFocused(!v.querying && !v.panelFocus)
		lines = append(lines, v.table.View())
	}
	return panel.Render(th, panel.Box{
		Width: w, Height: h, Title: title, Right: v.data.right, Footer: footer, FooterLeft: footerLeft,
		Focused: !v.panelFocus, Body: strings.Join(lines, "\n"),
	})
}

func errHeadline(err error) string {
	msg := err.Error()
	if i := strings.Index(msg, ":"); i > 0 && i < 40 {
		return strings.TrimSpace(msg[:i])
	}
	return "Error"
}

// errText is the error below its headline.
func errText(err error) string {
	return strings.TrimSpace(strings.TrimPrefix(err.Error(), errHeadline(err)+":"))
}

// stateMessage renders a centered state message w×h.
func stateMessage(env *Env, w, h int, headline, text, hint string) string {
	s := &env.Theme.S
	lines := make([]string, 0, 8)
	for range max(0, h/3-1) {
		lines = append(lines, "")
	}
	lines = append(lines, centerStyled(headline, w))
	if text != "" {
		lines = append(lines, "")
		for _, l := range textutil.Wrap(text, max(10, w-6)) {
			lines = append(lines, s.Base.Render(textutil.Center(l, w)))
		}
	}
	if hint != "" {
		lines = append(lines, "")
		for _, l := range textutil.Wrap(hint, max(10, w-6)) {
			lines = append(lines, s.Muted.Render(textutil.Center(l, w)))
		}
	}
	return textutil.Fit(strings.Join(lines, "\n"), w, h)
}

// col is a text column; flex columns share the remaining width.
func col(id, title string, minW, flex int) render.Column {
	return render.Column{ID: id, Title: title, MinWidth: minW, Flex: flex}
}

// rowOf builds a table row; uid must be unique in the table.
func rowOf(uid, ns, name string, h render.Health, cells ...render.Cell) render.Row {
	return render.Row{UID: types.UID(uid), Namespace: ns, Name: name, Cells: cells, Health: h}
}

// refSelection is the selection of a row naming an object.
func refSelection(ref resource.Ref) Selection {
	return Selection{Current: &ref}
}

var _ View = (*TableView)(nil)
