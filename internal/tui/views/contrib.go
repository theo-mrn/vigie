package views

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/components/table"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
	"github.com/theo-mrn/vigie/internal/tui/theme"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// Contributions served by the engine (§9.3): detail tabs (eng.DetailTabs →
// eng.RenderTab) and whole views (eng.Views → eng.ViewRows). The UI does
// not know whether they come from a plugin, except for the origin badge
// their Source carries.

// TabTimeout bounds eng.RenderTab from the UI side (the engine bounds the
// plugin call itself).
var TabTimeout = 5 * time.Second

// ViewTimeout bounds eng.ViewRows from the UI side.
var ViewTimeout = 10 * time.Second

// ViewRefreshTicks is how often (in one-second ticks) a contributed view
// re-reads its rows while it is on top of the stack.
const ViewRefreshTicks = 5

// contribTabs is the TabRegistry provider of the engine's detail tabs.
func contribTabs(env *Env, tg Target) []Tab {
	if !tg.Valid || (tg.Pseudo && !tg.Kind.IsViewRow()) || tg.Kind.GVR.Resource == "" || env.Engine == nil {
		return nil
	}
	infos := env.Engine.DetailTabs(tg.Kind)
	out := make([]Tab, 0, len(infos))
	for _, in := range infos {
		out = append(out, contribTabDef{info: in})
	}
	return out
}

// contribTabID is the panel ID of a contributed tab (kept apart from the
// built-in IDs).
func contribTabID(id string) string { return "contrib:" + id }

type contribTabDef struct{ info engine.TabInfo }

func (d contribTabDef) ID() string             { return contribTabID(d.info.ID) }
func (d contribTabDef) Title() string          { return textutil.Clean(d.info.Title) }
func (d contribTabDef) Source() contrib.Source { return d.info.Source }
func (d contribTabDef) Applies(tg Target) bool {
	return tg.Valid && (!tg.Pseudo || tg.Kind.IsViewRow())
}
func (d contribTabDef) New(e *Env) TabInstance {
	return &contribTab{env: e, id: e.NewID(), info: d.info, sel: -1}
}

// contribTabMsg carries the result of an asynchronous RenderTab.
type contribTabMsg struct {
	tab     int
	seq     int
	session uint64
	key     string
	content engine.TabContent
	err     error
}

// contribTab renders an engine tab: asynchronous (spinner), cancelled when
// the selection changes, re-rendered when the object changes while shown.
type contribTab struct {
	env     *Env
	id      int
	info    engine.TabInfo
	target  Target
	seq     int
	cancel  context.CancelFunc
	loading bool
	active  bool
	loaded  string // key (uid/resourceVersion) of the content shown
	content engine.TabContent
	err     error
	scroll  scrollText
	links   []int
	linkRef []resource.Ref
	sel     int
}

func (t *contribTab) key() string {
	return string(t.target.Row.UID) + "/" + t.target.Row.ResourceVersion
}

func (t *contribTab) SetTarget(tg Target, changed, active bool) tea.Cmd {
	t.target, t.active = tg, active
	if changed {
		t.stop()
		t.loaded, t.err, t.content = "", nil, engine.TabContent{}
		t.sel = -1
		t.scroll.SetLines(nil, false)
	}
	if active {
		return t.start(false)
	}
	return nil
}

func (t *contribTab) stop() {
	if t.cancel != nil {
		t.cancel()
		t.cancel = nil
	}
	t.loading = false
}

// start renders the tab for the current object unless it is already shown
// (or loading); force re-renders it (r).
func (t *contribTab) start(force bool) tea.Cmd {
	if !t.target.Valid || (!force && (t.loading || t.loaded == t.key())) {
		return nil
	}
	t.stop()
	t.seq++
	ctx, cancel := context.WithTimeout(t.env.Ctx, TabTimeout)
	t.cancel = cancel
	t.loading = true
	t.err = nil
	eng, ref, seq, id, sid, k, tabID := t.env.Engine, t.target.Ref, t.seq, t.id, t.env.Session.ID, t.key(), t.info.ID
	run := func() tea.Msg {
		defer cancel()
		c, err := eng.RenderTab(ctx, tabID, ref)
		if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = errTabTimeout
		}
		return contribTabMsg{tab: id, seq: seq, session: sid, key: k, content: c, err: err}
	}
	return tea.Batch(run, msgs.Cmd(msgs.Spin{}))
}

var errTabTimeout = errors.New("timed out")

// contribTabRefreshMsg renders the tab again: its content asked for it.
type contribTabRefreshMsg struct{ tab, seq int }

func (t *contribTab) Activate() tea.Cmd {
	t.active = true
	// A content that changes by itself is out of date after a while hidden.
	return t.start(t.content.Details.RefreshAfter > 0)
}

// Deactivate stops a pending render: hidden tabs do not call plugins.
func (t *contribTab) Deactivate() {
	t.active = false
	if t.loading {
		t.stop()
	}
}

func (t *contribTab) Update(msg tea.Msg) tea.Cmd {
	if m, ok := msg.(contribTabRefreshMsg); ok && m.tab == t.id && m.seq == t.seq && t.active && !t.loading {
		return t.start(true)
	}
	m, ok := msg.(contribTabMsg)
	if !ok || m.tab != t.id || m.seq != t.seq || m.session != t.env.Session.ID {
		return nil // stale: another selection, or another session
	}
	t.loading = false
	t.cancel = nil
	if m.err != nil {
		if errors.Is(m.err, context.Canceled) {
			return nil
		}
		t.err = m.err
		t.loaded = m.key // do not retry on every frame: r does
		return nil
	}
	t.err = nil
	t.loaded = m.key
	t.content = m.content
	if after := m.content.Details.RefreshAfter; after > 0 {
		refresh := contribTabRefreshMsg{tab: t.id, seq: t.seq}
		return tea.Tick(after, func(time.Time) tea.Msg { return refresh })
	}
	return nil
}

func (t *contribTab) HandleKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	km := t.env.Keys
	switch {
	case msg.String() == "r":
		return true, t.start(true)
	case len(t.links) > 0 && key.Matches(msg, km.Down):
		if t.sel < len(t.links)-1 {
			t.sel++
			return true, nil
		}
		t.scroll.Scroll(1)
		return true, nil
	case len(t.links) > 0 && key.Matches(msg, km.Up):
		if t.sel > 0 {
			t.sel--
			return true, nil
		}
		t.scroll.Scroll(-1)
		return true, nil
	case key.Matches(msg, km.Enter) && t.sel >= 0 && t.sel < len(t.linkRef):
		return true, followLink(t.env, t.linkRef[t.sel])
	}
	return t.scroll.HandleKey(msg, km), nil
}

func (t *contribTab) HandleMouse(msg tea.MouseMsg) tea.Cmd { t.scroll.HandleMouse(msg); return nil }

func (t *contribTab) View(w, h int, focused bool) string {
	th := t.env.Theme
	s := &th.S
	name := textutil.Clean(t.info.Title)
	switch {
	case !t.target.Valid:
		return noSelection(t.env, w, h)
	case t.loading && t.loaded != t.key():
		msg := t.env.SpinnerFrame() + " Loading " + name
		if o := th.Origin(t.info.Source); o != "" {
			msg += " from " + strings.TrimSpace(strings.TrimPrefix(o, th.Icons.Plugin))
		}
		return textutil.Fit("\n"+s.Muted.Render(textutil.Center(msg+"…", w)), w, h)
	case errors.Is(t.err, errTabTimeout):
		return stateMessage(t.env, w, h, th.HealthStyle(render.HealthWarn).Render(th.Icons.Warn+" "+name+" timed out"),
			fmt.Sprintf("No answer within %s.", TabTimeout), "Press r to try again.")
	case t.err != nil:
		return stateMessage(t.env, w, h, s.Danger.Render(th.Icons.Error+" "+name+" failed"),
			textutil.Clean(t.err.Error()), "Press r to try again.")
	}
	lines, links, refs := contentLines(t.env, t.content, w, focused, t.sel)
	t.links, t.linkRef = links, refs
	if t.sel >= len(t.links) {
		t.sel = len(t.links) - 1
	}
	if len(lines) == 0 {
		lines = []string{s.Muted.Render("Nothing to show")}
	}
	t.scroll.SetLines(lines, true)
	return t.scroll.View(th, w, h)
}

func (t *contribTab) Status() string {
	parts := []string{}
	if o := t.env.Theme.Origin(t.info.Source); o != "" {
		parts = append(parts, o)
	}
	if p := t.scroll.Position(); p != "" {
		parts = append(parts, p)
	}
	return strings.Join(parts, " "+t.env.Theme.Icons.Dot+" ")
}

func (t *contribTab) KeyHelp() []key.Binding {
	km := t.env.Keys
	out := []key.Binding{}
	if len(t.links) > 0 {
		out = append(out, key.NewBinding(key.WithKeys("enter"), key.WithHelp(km.Label("enter"), "follow link")))
	}
	return append(out, km.Down, key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "reload")))
}

func (t *contribTab) Busy() bool { return t.loading }
func (t *contribTab) Close()     { t.stop() }

// contentLines renders a TabContent: its sections like the Details tab,
// then its semantic text lines. Every string is untrusted and cleaned.
// links are the line indexes of link fields, refs their targets.
func contentLines(env *Env, c engine.TabContent, w int, focused bool, sel int) (lines []string, links []int, refs []resource.Ref) {
	th := env.Theme
	s := &th.S
	keyW := 0
	for _, sec := range c.Details.Sections {
		for _, f := range sec.Fields {
			keyW = max(keyW, textutil.Width(textutil.Clean(f.Key)))
		}
	}
	keyW = min(keyW+1, max(8, w/3))
	for si, sec := range c.Details.Sections {
		if si > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, s.Accent.Bold(true).Render(textutil.Truncate(textutil.Clean(sec.Title), w, th.Icons.Ellipsis)))
		for _, f := range sec.Fields {
			valW := max(4, w-keyW-2)
			prefix := ""
			if f.Health != render.HealthUnknown {
				prefix = th.HealthBadge(f.Health) + " "
				valW -= 2
			}
			st := th.CellStyle(f.Health, f.Attr)
			isLink := f.Link != nil
			if isLink {
				st = st.Underline(true)
				if f.Health == render.HealthUnknown && !f.Attr.Has(render.AttrCode) {
					st = st.Foreground(th.Accent)
				}
			}
			wrapped := textutil.Wrap(textutil.Clean(f.Value), valW)
			if len(wrapped) == 0 {
				wrapped = []string{""}
			}
			for i, part := range wrapped {
				k := ""
				if i == 0 {
					k = textutil.Clean(f.Key)
				}
				line := s.Muted.Render(textutil.Pad(k, keyW, false, th.Icons.Ellipsis)) + "  "
				if i == 0 {
					line += prefix
				} else if prefix != "" {
					line += "  "
				}
				line += st.Render(part)
				if isLink && i == len(wrapped)-1 {
					line += s.Faint.Render(" " + th.Icons.Link)
				}
				if isLink && i == 0 {
					links = append(links, len(lines))
					refs = append(refs, *f.Link)
					if focused && sel == len(links)-1 {
						line = s.Selected.Render(ansiStripPad(line, w))
					}
				}
				lines = append(lines, line)
			}
		}
	}
	if len(c.Details.Sections) > 0 && len(c.Lines) > 0 {
		lines = append(lines, "")
	}
	now := env.Now()
	for _, l := range c.Lines {
		lines = append(lines, textutil.TruncateStyled(TextLine(th, l.Spans, now), w, th.Icons.Ellipsis))
	}
	return lines, links, refs
}

// TextLine renders semantic spans (Text + Health + Attr, Pending and
// time-relative cells allowed): colors come from the theme, never from the
// contributor.
func TextLine(th *theme.Theme, spans []render.Cell, now time.Time) string {
	var b strings.Builder
	for _, sp := range spans {
		switch {
		case sp.Pending:
			b.WriteString(th.S.Faint.Render(th.Icons.Pending))
		case !sp.Time.IsZero():
			b.WriteString(th.CellStyle(sp.Health, sp.Attr).Render(textutil.Clean(table.TimeText(sp, now))))
		default:
			b.WriteString(th.CellStyle(sp.Health, sp.Attr).Render(textutil.Clean(sp.Text)))
		}
	}
	return b.String()
}

// ---- contributed views --------------------------------------------------------

// contribViewMsg carries the result of an asynchronous ViewRows.
type contribViewMsg struct {
	view int
	seq  int
	snap engine.Snapshot
	err  error
}

type contribViewState struct {
	info    engine.ViewInfo
	seq     int
	cancel  context.CancelFunc
	loading bool
	loaded  bool
	snap    engine.Snapshot
	err     error
	ticks   int
	late    bool // the last refresh got no answer: snap is older
}

// errLate is the answer of a plugin that did not come in time.
var errLate = errors.New("timed out")

func late(err error) bool {
	return errors.Is(err, errLate) || errors.Is(err, protocol.NewError(protocol.CodeTimeout, ""))
}

// NewContribView returns a contributed view: a table fed by eng.ViewRows,
// refreshed with r and every ViewRefreshTicks seconds while it is on top.
// Enter opens the object behind a row (Snapshot.Refs, or the row itself
// when Snapshot.Kind is an API kind). Actions apply to that object, or to
// the rows when the plugin has actions or tabs for them (Snapshot.Kind is
// then the pseudo-kind of the rows); such tabs show in a detail panel.
func NewContribView(env *Env, info engine.ViewInfo) *TableView {
	st := &contribViewState{info: info}
	v := newTableView(env, tableSpec{
		title: textutil.Clean(info.Title),
		badge: env.Theme.Origin(info.Source),
		empty: "Nothing to show",
		load:  func(v *TableView) tableData { return st.data(v) },
		init:  func(v *TableView) tea.Cmd { return st.fetch(v) },
		update: func(v *TableView, msg tea.Msg) tea.Cmd {
			switch m := msg.(type) {
			case TickMsg:
				st.ticks++
				if st.ticks >= ViewRefreshTicks && !st.loading {
					return st.fetch(v)
				}
			case contribViewMsg:
				if m.view != v.id || m.seq != st.seq {
					return nil
				}
				st.loading, st.cancel, st.ticks = false, nil, 0
				if errors.Is(m.err, context.Canceled) {
					return nil
				}
				st.late = m.err != nil && st.loaded && st.err == nil && late(m.err)
				if st.late {
					v.reload() // the rows of last time are better than none
					return nil
				}
				st.loaded = true
				st.err = m.err
				if m.err == nil {
					st.snap = m.snap
				}
				v.reload()
			}
			return nil
		},
		keys: func(v *TableView, msg tea.KeyPressMsg) (bool, tea.Cmd) {
			if msg.String() == "r" {
				return true, st.fetch(v)
			}
			return false, nil
		},
		help: func(v *TableView) []key.Binding {
			out := []key.Binding{key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "refresh"))}
			if r, ok := v.table.Selected(); ok {
				if _, opens := st.object(r); !opens {
					return out
				}
				out = append([]key.Binding{key.NewBinding(key.WithKeys("enter"), key.WithHelp(v.env.Keys.Label("enter"), "open"))}, out...)
			}
			return out
		},
		enter: func(v *TableView, r render.Row) tea.Cmd {
			ref, ok := st.object(r)
			if !ok {
				return v.focusPanel() // no object: the row's own details
			}
			return openObject(v.env, ref, "")
		},
		selection: func(v *TableView, r render.Row) Selection { return st.selection(v, r) },
		detail: func(v *TableView, r render.Row) (Target, bool) {
			k := st.snap.Kind
			if !k.IsViewRow() || len(v.env.Engine.DetailTabs(k)) == 0 {
				return Target{}, false
			}
			r.ResourceVersion = rowVersion(r)
			return Target{Kind: k, Ref: r.Ref(k), Row: r, Columns: st.snap.Columns, Pseudo: true, Valid: true}, true
		},
		closer: func(*TableView) {
			if st.cancel != nil {
				st.cancel()
			}
		},
	})
	return v
}

// object is the Kubernetes object behind a row, if any.
func (st *contribViewState) object(r render.Row) (resource.Ref, bool) {
	if ref, ok := st.snap.Refs[r.UID]; ok {
		return ref, true
	}
	k := st.snap.Kind
	if k.GVR.Resource == "" || k.IsViewRow() || r.Name == "" {
		return resource.Ref{}, false
	}
	return r.Ref(k), true
}

// selection is what actions apply to: the marked rows, else the selected
// one. Rows standing for objects of several kinds only give those of the
// selected row's kind.
func (st *contribViewState) selection(v *TableView, cur render.Row) Selection {
	marked := v.table.Marked()
	if len(marked) == 0 {
		marked = []render.Row{cur}
	}
	if k := st.snap.Kind; k.IsViewRow() {
		ref := cur.Ref(k)
		sel := Selection{Kind: k, HasKind: true, Current: &ref}
		for _, r := range marked {
			sel.Refs = append(sel.Refs, r.Ref(k))
		}
		return sel
	}
	ref, ok := st.object(cur)
	if !ok {
		return Selection{}
	}
	k, ok := v.env.Engine.LookupKind(ref.Kind)
	if !ok {
		if k = st.snap.Kind; k.ID() != ref.Kind {
			return Selection{} // a kind this cluster does not serve
		}
	}
	sel := Selection{Kind: k, HasKind: true, Current: &ref}
	for _, r := range marked {
		if o, ok := st.object(r); ok && o.Kind == ref.Kind {
			sel.Refs = append(sel.Refs, o)
		}
	}
	return sel
}

// rowVersion changes when the row does: its tabs are then rendered again.
func rowVersion(r render.Row) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%v", r.Health)
	for _, c := range r.Cells {
		fmt.Fprintf(&b, "|%s%v%d", c.Text, c.Health, c.Time.Unix())
	}
	return b.String()
}

func (st *contribViewState) fetch(v *TableView) tea.Cmd {
	if st.cancel != nil {
		st.cancel()
	}
	st.seq++
	st.loading = true
	st.ticks = 0
	ctx, cancel := context.WithTimeout(v.env.Ctx, ViewTimeout)
	st.cancel = cancel
	eng, id, seq, viewID, name := v.env.Engine, v.id, st.seq, st.info.ID, st.info.Source.PluginName()
	run := func() tea.Msg {
		defer cancel()
		snap, err := eng.ViewRows(ctx, viewID)
		if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			who := "the view"
			if name != "" {
				who = name
			}
			err = fmt.Errorf("%w: %s did not answer within %s", errLate, who, ViewTimeout)
		}
		return contribViewMsg{view: id, seq: seq, snap: snap, err: err}
	}
	v.reload()
	return tea.Batch(run, msgs.Cmd(msgs.Spin{}))
}

func (st *contribViewState) data(v *TableView) tableData {
	d := tableData{loading: st.loading && !st.loaded, err: st.err}
	if st.err != nil {
		return d
	}
	d.cols = make([]render.Column, len(st.snap.Columns))
	for i, c := range st.snap.Columns {
		c.Title = textutil.Clean(c.Title)
		d.cols[i] = c
	}
	d.rows = make([]render.Row, len(st.snap.Rows))
	for i, r := range st.snap.Rows {
		r.Cells = cleanCells(r.Cells)
		d.rows[i] = r
	}
	switch {
	case st.late:
		d.right = v.env.Theme.HealthStyle(render.HealthWarn).Render(v.env.Theme.Icons.Warn + " not refreshed: the plugin is busy")
	case st.loading && st.loaded:
		d.right = v.env.Theme.S.Faint.Render(v.env.SpinnerFrame() + " refreshing")
	}
	return d
}

// cleanCells sanitizes untrusted cells (plugin rows and columns).
func cleanCells(cs []render.Cell) []render.Cell {
	out := make([]render.Cell, len(cs))
	for i, c := range cs {
		c.Text = textutil.Clean(c.Text)
		c.Template = textutil.Clean(c.Template)
		out[i] = c
	}
	return out
}
