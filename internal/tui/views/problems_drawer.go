package views

import (
	"fmt"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/components/panel"
	"github.com/theo-mrn/vigie/internal/tui/components/table"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// Drawer sizes, in lines including the borders.
const (
	drawerMinH = 4  // border, one row, border… plus the column header
	drawerMaxH = 12 // the screen above stays the main thing
)

// ProblemsDrawer is the strip at the bottom of every screen that lists
// what is failing in the namespace (eng.Problems), under whatever view is
// open. It hides itself while nothing fails. Focused (P), it is a small
// list: enter opens the object in its list, l its logs, esc gives the
// focus back.
type ProblemsDrawer struct {
	env     *Env
	src     *problemsSource
	table   table.Model
	open    bool
	focused bool
	rows    int
}

// NewProblemsDrawer returns the drawer, open.
func NewProblemsDrawer(env *Env) *ProblemsDrawer {
	d := &ProblemsDrawer{env: env, src: &problemsSource{env: env}, open: true}
	d.table = table.New(env.Theme, env.Now)
	d.table.SetWide(env.Wide)
	d.Refresh()
	return d
}

// Refresh re-reads the problems (engine cache, memoized): on the tick,
// and after a namespace or context change.
func (d *ProblemsDrawer) Refresh() {
	snap := d.src.load(d.env.Engine)
	d.table.SetAllNamespaces(d.env.Namespace == engine.AllNamespaces)
	d.table.SetWide(d.env.Wide)
	d.table.SetData(snap.Columns, snap.Rows)
	d.rows = len(snap.Rows)
	if d.rows == 0 {
		d.focused = false
	}
}

// Open reports whether the drawer is open (it may still be hidden: no
// problem).
func (d *ProblemsDrawer) Open() bool { return d.open }

// Focused reports whether the drawer has the keyboard.
func (d *ProblemsDrawer) Focused() bool { return d.focused }

// Toggle is the P key: open and focus the drawer, or, when it has the
// focus, close it.
func (d *ProblemsDrawer) Toggle() tea.Cmd {
	if d.focused {
		d.open, d.focused = false, false
		return nil
	}
	d.open = true
	d.Refresh()
	if d.rows == 0 {
		return msgs.Cmd(msgs.Toast{Level: 0, Text: d.src.emptyText(d.env)})
	}
	d.focused = true
	return nil
}

// Blur gives the focus back to the view above.
func (d *ProblemsDrawer) Blur() { d.focused = false }

// Height is the drawer's height for a body of bodyH lines: 0 when closed
// or when nothing fails, else room for every row up to a quarter of the
// body (a quarter of it, at most drawerMaxH lines).
func (d *ProblemsDrawer) Height(bodyH int) int {
	if !d.open || d.rows == 0 {
		return 0
	}
	h := d.rows + 3 // borders and column header
	limit := min(drawerMaxH, max(drawerMinH, bodyH/4))
	return max(drawerMinH, min(h, limit))
}

// Selection returns the currently highlighted problem object, if any.
func (d *ProblemsDrawer) Selection() Selection {
	r, ok := d.table.Selected()
	if !ok {
		return Selection{}
	}
	k, ok := d.src.rowKind(d.env.Engine, r)
	if !ok {
		return Selection{}
	}
	ref := r.Ref(k)
	return Selection{Kind: k, HasKind: true, Current: &ref, Refs: []resource.Ref{ref}}
}

// HandleKey handles a key while the drawer is focused. It returns false
// for keys it leaves to the root (global keys).
func (d *ProblemsDrawer) HandleKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	km := d.env.Keys
	switch {
	case key.Matches(msg, km.Back):
		d.focused = false
		return true, nil
	case key.Matches(msg, km.Enter):
		r, ok := d.table.Selected()
		if !ok {
			return true, nil
		}
		k, ok := d.src.rowKind(d.env.Engine, r)
		if !ok {
			return true, nil
		}
		d.focused = false
		return true, openObject(d.env, r.Ref(k), "")
	case key.Matches(msg, km.Logs):
		r, ok := d.table.Selected()
		if !ok {
			return true, nil
		}
		k, ok := d.src.rowKind(d.env.Engine, r)
		if !ok || !msgs.Loggable(k.ID()) {
			return true, msgs.Cmd(msgs.Toast{Level: 2, Text: "No logs for this object · select a pod or a workload"})
		}
		d.focused = false
		return true, msgs.Cmd(msgs.OpenLogs{Targets: []resource.Ref{r.Ref(k)}})
	}
	if d.table.HandleKey(msg, km) {
		return true, nil
	}
	if r, ok := d.table.Selected(); ok {
		if k, ok := d.src.rowKind(d.env.Engine, r); ok {
			if act, ok := km.MatchAction(msg, d.env.Engine.Actions(k)); ok {
				ref := r.Ref(k)
				return true, msgs.Cmd(msgs.RunAction{
					Action: act,
					Target: &action.Target{Context: d.env.Session.Context, Kind: k, Refs: []resource.Ref{ref}},
				})
			}
		}
	}
	return false, nil
}

// HandleMouse handles a mouse event at y lines below the drawer's top
// border. A click focuses the drawer and selects the row.
func (d *ProblemsDrawer) HandleMouse(msg tea.MouseMsg, y int) {
	if _, click := msg.(tea.MouseClickMsg); click {
		d.focused = true
	}
	d.table.HandleMouse(msg, y-1) // the column header line
}

// KeyHelp is the help bar while the drawer is focused.
func (d *ProblemsDrawer) KeyHelp() []key.Binding {
	km := d.env.Keys
	enter := km.Enter
	enter.SetHelp(km.Label("enter"), "open in list")
	hide := km.Problems
	hide.SetHelp(hide.Help().Key, "hide")
	return []key.Binding{enter, km.Logs,
		key.NewBinding(key.WithKeys("up"), key.WithHelp("↑↓", "move")),
		key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back to the list")), hide}
}

// View draws the drawer, w×h (h from Height).
func (d *ProblemsDrawer) View(w, h int) string {
	th := d.env.Theme
	s := &th.S
	iw, ih := panel.Inner(w, h)
	d.table.SetSize(iw, ih)
	d.table.SetFocused(d.focused)
	titleStyle := s.PanelTitle
	if d.focused {
		titleStyle = s.PanelTitleFocus
	}
	title := titleStyle.Render("Problems") + s.Muted.Render(fmt.Sprintf(" (%d)", d.rows))
	if b := d.src.badge(d.env); b != "" {
		title += s.Muted.Render(" "+th.Icons.Dot+" ") + b
	}
	right := ""
	if !d.focused {
		hint := d.env.Keys.Problems.Help().Key + " focus · :problems full view"
		right = s.Faint.Render(hint)
	}
	footer := ""
	switch {
	case d.focused && d.table.Len() > 0:
		footer = s.Faint.Render(fmt.Sprintf("%d of %d", d.table.Cursor()+1, d.table.Len()))
	case d.rows >= ih: // the column header takes a line
		footer = s.Faint.Render(fmt.Sprintf("+%d more", d.rows-(ih-1)))
	}
	return panel.Render(th, panel.Box{
		Width: w, Height: h, Title: title, Right: right, Footer: footer,
		Focused: d.focused, Body: d.table.View(), Tint: theme.TintSunken,
	})
}
