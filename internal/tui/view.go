package tui

import (
	"fmt"
	"slices"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/tui/components/header"
	"github.com/theo-mrn/vigie/internal/tui/components/helpbar"
	"github.com/theo-mrn/vigie/internal/tui/components/modal"
	"github.com/theo-mrn/vigie/internal/tui/components/panel"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/keys"
	"github.com/theo-mrn/vigie/internal/tui/theme"
	"github.com/theo-mrn/vigie/internal/tui/views"
)

// View implements tea.Model. Alt screen and mouse are declared here
// (Bubble Tea v2 declarative view).
func (m *Model) View() tea.View {
	frame := m.Render()
	m.lastFrame.Store(&frame)
	v := tea.NewView(frame)
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	v.WindowTitle = m.windowTitle()
	return v
}

func (m *Model) windowTitle() string {
	ns := m.env.Namespace
	if ns == "" {
		ns = "all"
	}
	if m.env.Session.Context == "" {
		return "vigie"
	}
	return fmt.Sprintf("vigie · %s/%s", m.env.Session.Context, ns)
}

// Render returns the full screen as a string (used by View and tests).
func (m *Model) Render() string {
	w, h := m.width, m.height
	if w <= 0 || h <= 0 {
		return ""
	}
	th := m.env.Theme
	if w < minWidth || h < minHeight {
		msg := fmt.Sprintf("Vigie needs at least %d×%d (now %d×%d)", minWidth, minHeight, w, h)
		return textutil.Fit(strings.Repeat("\n", h/2)+th.S.Muted.Render(textutil.Center(msg, w)), w, h)
	}

	bodyH := h - headerH - footerH
	var body string
	m.env.Blurred = m.drawer.Focused()
	if t := m.top(); t != nil {
		// The problems drawer at the bottom, under the view.
		m.drawerH = 0
		// The full view already lists them, and so do the application
		// screens: there the drawer only shows while it has the focus.
		_, screen := t.(views.AppScreen)
		if !views.IsProblemsView(t) && (!screen || m.drawer.Focused()) {
			m.drawerH = m.drawer.Height(bodyH)
		}
		viewH := bodyH - m.drawerH
		m.drawerTop = headerH + viewH
		body = textutil.Fit(t.View(w, viewH), w, viewH)
		if m.drawerH > 0 {
			body += "\n" + textutil.Fit(m.drawer.View(w, m.drawerH), w, m.drawerH)
		}
	} else {
		m.drawerH = 0
		body = m.noSessionView(w, bodyH)
	}
	sunk := func(s string) string { return th.Paint(s, w, theme.TintSunken) }
	base := strings.Join([]string{m.header(w), body, sunk(m.statusLine(w)), sunk(m.helpBar(w))}, "\n")

	var layers []*lipgloss.Layer
	if s := m.toasts.View(th, min(56, w-4)); s != "" {
		tw, thh := lipgloss.Size(s)
		layers = append(layers, lipgloss.NewLayer(s).X(w-tw-1).Y(max(headerH, h-footerH-thh)).Z(1))
	}
	if m.help {
		box := m.helpOverlay(w, h)
		bw, bh := lipgloss.Size(box)
		layers = append(layers, lipgloss.NewLayer(box).X((w-bw)/2).Y(max(0, (h-bh)/2)).Z(2))
	}
	if m.pal != nil {
		pw := min(84, w-8)
		ph := min(24, h-4)
		box := m.pal.View(pw, ph)
		bw, bh := lipgloss.Size(box)
		x, y := (w-bw)/2, max(1, h/8)
		m.palRect = rect{x: x, y: y, w: bw, h: bh}
		layers = append(layers, lipgloss.NewLayer(box).X(x).Y(y).Z(3))
	}
	if m.modal != nil {
		box := m.modal.View(w, h-2)
		bw, bh := lipgloss.Size(box)
		layers = append(layers, lipgloss.NewLayer(box).X((w-bw)/2).Y(max(0, (h-bh)/3)).Z(4))
	}
	if len(layers) == 0 {
		return base
	}
	layers = append([]*lipgloss.Layer{lipgloss.NewLayer(base)}, layers...)
	return lipgloss.NewCompositor(layers...).Render()
}

func (m *Model) header(w int) string {
	s := m.env.Session
	var crumbs []string
	for _, v := range m.stack {
		crumbs = append(crumbs, v.Title())
	}
	busy := ""
	if m.switching != "" {
		busy = m.env.SpinnerFrame() + " switching to " + m.switching + "…"
	}
	d := header.Data{
		Context: s.Context, Cluster: s.Cluster, Namespace: m.env.Namespace, Crumbs: crumbs,
		Protected: s.Protected, ReadOnly: s.ReadOnly, Impersonating: impersonateLabel(s), Busy: busy,
	}
	if m.noSession == nil && m.switching == "" {
		sum, synced := views.ProblemsSummary(m.env)
		d.Problems = &header.Problems{Critical: sum.Critical, Warning: sum.Warning, Synced: synced}
	}
	return header.Render(m.env.Theme, d, w)
}

func impersonateLabel(s engine.SessionInfo) string {
	u := strings.TrimSpace(s.Impersonating)
	if u != "" {
		if rest, ok := strings.CutPrefix(u, "system:serviceaccount:"); ok {
			if ns, name, ok := strings.Cut(rest, ":"); ok {
				return "sa:" + ns + "/" + name
			}
		}
		return u
	}
	if len(s.ImpersonateGroups) > 0 {
		return "group:" + strings.Join(s.ImpersonateGroups, ",")
	}
	return ""
}

// statusLine is the security line, with the status segments on its right
// (compact badges from eng.StatusSegments, re-read on the tick).
func (m *Model) statusLine(w int) string {
	segW := 0
	for _, sg := range m.segments {
		segW += 4 + textutil.Width(textutil.Truncate(textutil.Clean(sg.Text), 24, m.env.Theme.Icons.Ellipsis))
	}
	segW = min(segW, w/2)
	segs := m.segmentsView(segW, w-segW)
	if segs == "" {
		return m.securityLine(w)
	}
	sw := textutil.StyledWidth(segs)
	return m.securityLine(w-sw) + segs
}

// secLineCache keeps the security line between frames: it is rebuilt when
// the selection, the width, the theme or the second changes (findings are
// cache reads, but Render runs on every spinner frame).
type secLineCache struct {
	key  string
	line string
}

// securityLine summarizes the findings of the selection (§2.1): "◈ 2
// findings: Privileged container · Host network", or the namespace summary
// when nothing is selected.
func (m *Model) securityLine(w int) string {
	th := m.env.Theme
	var sel views.Selection
	if t := m.top(); t != nil {
		sel = t.Selection()
	}
	key := fmt.Sprintf("%d|%d|%s|%s|%s", w, m.ticks, th.Name, m.env.Namespace, m.env.Session.Context)
	if sel.Current != nil {
		key += "|" + sel.Current.Kind + "/" + sel.Current.Namespace + "/" + sel.Current.Name
	}
	if key == m.sec.key {
		return m.sec.line
	}
	m.sec.key = key
	m.sec.line = textutil.PadStyled(m.buildSecurityLine(sel, w), w)
	return m.sec.line
}

func (m *Model) buildSecurityLine(sel views.Selection, w int) string {
	th := m.env.Theme
	s := &th.S
	icon := " " + s.Accent.Render(th.Icons.Shield) + " "
	room := max(0, w-4)
	if m.noSession != nil || m.top() == nil {
		return icon + s.Faint.Render("no session")
	}
	// Rows of plugin views are not evaluated: show the overview for them too.
	if sel.Current == nil || sel.Kind.IsViewRow() {
		rep := m.eng.SecurityOverview(m.env.Namespace)
		scope := m.env.Namespace
		if scope == engine.AllNamespaces || scope == "" {
			scope = "all namespaces"
		}
		line := views.SummaryLine(th, rep.Summary) + s.Faint.Render(" in "+scope)
		if !rep.Synced {
			line += s.Faint.Render(" " + th.Icons.Dot + " evaluating…")
		}
		return icon + textutil.TruncateStyled(line, room, th.Icons.Ellipsis)
	}
	fs := m.eng.Findings(*sel.Current)
	if len(fs) == 0 {
		return icon + s.Faint.Render(textutil.Truncate("no findings for "+sel.Current.Name, room, th.Icons.Ellipsis))
	}
	fs = slices.Clone(fs)
	security.SortFindings(fs)
	head := fmt.Sprintf("%d finding", len(fs))
	if len(fs) > 1 {
		head += "s"
	}
	var b strings.Builder
	b.WriteString(th.SeverityStyle(int(fs[0].Severity)).Render(head + ":"))
	used := textutil.Width(head) + 1
	for i, f := range fs {
		sep := " "
		if i > 0 {
			sep = s.Faint.Render(" " + th.Icons.Dot + " ")
		}
		item := f.Title
		if used+3+textutil.Width(item) > room {
			if rest := len(fs) - i; rest > 0 {
				b.WriteString(s.Faint.Render(fmt.Sprintf(" +%d more", rest)))
			}
			break
		}
		b.WriteString(sep + th.SeverityStyle(int(f.Severity)).Render(item))
		used += 3 + textutil.Width(item)
	}
	return icon + textutil.TruncateStyled(b.String(), room, th.Icons.Ellipsis)
}

func (m *Model) helpBar(w int) string {
	km := m.env.Keys
	var bs []key.Binding
	switch {
	case m.modal != nil:
		switch m.modal.(type) {
		case *modal.Output:
			return textutil.PadStyled(" "+m.env.Theme.S.Muted.Render("Action output · esc closes"), w)
		case *modal.Consent:
			return textutil.PadStyled(" "+m.env.Theme.S.Muted.Render("Review the permissions before approving · esc cancels"), w)
		}
		if m.asking != nil {
			return textutil.PadStyled(" "+m.env.Theme.S.Muted.Render(pluginName(m.asking.Source)+" asks for your confirmation · esc cancels"), w)
		}
		return textutil.PadStyled(" "+m.env.Theme.S.Muted.Render("Confirm or cancel the dialog"), w)
	case m.pal != nil:
		bs = []key.Binding{
			key.NewBinding(key.WithKeys("enter"), key.WithHelp(km.Label("enter"), "run")),
			key.NewBinding(key.WithKeys("up"), key.WithHelp("↑↓", "move")),
			key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "close")),
			key.NewBinding(key.WithKeys("n"), key.WithHelp("ns …", "namespaces")),
			key.NewBinding(key.WithKeys("c"), key.WithHelp("ctx …", "contexts")),
		}
	case m.help:
		bs = []key.Binding{key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "close help"))}
	case m.drawer.Focused():
		bs = append(m.drawer.KeyHelp(), km.Palette, km.Help)
	default:
		if t := m.top(); t != nil {
			kh := t.KeyHelp()
			if len(kh) > 6 {
				kh = kh[:6]
			}
			bs = append(bs, kh...)
			if s, ok := t.(views.AppScreen); ok {
				if d, ok := m.viewDefs.Lookup(views.NextAppScreen(s.ScreenID())); ok {
					next := km.Apps
					next.SetHelp(next.Help().Key, strings.ToLower(d.Title))
					bs = append(bs, next)
				}
			}
		}
		bs = append(bs, km.Palette, km.Help)
	}
	return helpbar.Bar(m.env.Theme, bs, w)
}

func (m *Model) helpOverlay(w, h int) string {
	th := m.env.Theme
	var actions []key.Binding
	var fromPlugins []actionBinding
	for _, a := range m.selectionActions() {
		if !a.src.IsBuiltin() {
			fromPlugins = append(fromPlugins, a)
			continue
		}
		actions = append(actions, a.binding)
	}
	bw := min(w-4, 110)
	bh := h - 2
	// Plugin groups come right after the global keys: the overlay is cut
	// at the screen's height, and the last groups go first.
	groups := m.env.Keys.Groups()
	at := min(4, len(groups))
	groups = slices.Concat(groups[:at], m.pluginGroups(fromPlugins), groups[at:], m.configGroups())
	body := helpbar.Overlay(th, groups, actions, bw-4, bh-2)
	title := th.S.PanelTitleFocus.Render("Keyboard shortcuts")
	if m.opts.Version != "" {
		title += th.S.Muted.Render(" · vigie " + m.opts.Version)
	}
	_, lines := lipgloss.Size(body)
	return panel.Render(th, panel.Box{Width: bw, Height: min(bh, lines+2), Title: title, Focused: true, Body: body})
}

// configGroups are the help groups that only exist through the config:
// global commands bound in `keys`, and `aliases`.
func (m *Model) configGroups() []keys.Group {
	var out []keys.Group
	var cmds []key.Binding
	for _, c := range m.commands() {
		if ks := m.env.Keys.CommandKeys(c.ID); len(ks) > 0 {
			cmds = append(cmds, key.NewBinding(key.WithKeys(ks...), key.WithHelp(m.env.Keys.Label(ks[0]), c.Title)))
		}
	}
	if len(cmds) > 0 {
		out = append(out, keys.Group{Title: "Commands (config)", Bindings: cmds})
	}
	if len(m.opts.Aliases) > 0 {
		names := make([]string, 0, len(m.opts.Aliases))
		for a := range m.opts.Aliases {
			names = append(names, a)
		}
		slices.Sort(names)
		var bs []key.Binding
		for _, a := range names {
			bs = append(bs, key.NewBinding(key.WithKeys(a), key.WithHelp(":"+strings.TrimLeft(a, ":"), m.opts.Aliases[a])))
		}
		out = append(out, keys.Group{Title: "Aliases (palette)", Bindings: bs})
	}
	return out
}

func (m *Model) noSessionView(w, h int) string {
	s := &m.env.Theme.S
	msg := "No active Kubernetes session"
	hint := "Press c to pick a context, or ctrl+k for the palette."
	if m.noSession != nil {
		hint = m.noSession.Error() + " — " + hint
	}
	lines := []string{strings.Repeat("\n", max(0, h/3-1)), s.Bold.Render(textutil.Center(msg, w)), ""}
	for _, l := range textutil.Wrap(hint, max(10, w-10)) {
		lines = append(lines, s.Muted.Render(textutil.Center(l, w)))
	}
	return textutil.Fit(strings.Join(lines, "\n"), w, h)
}

// LastFrame returns the last frame rendered by View; safe to call from
// another goroutine (tests wait on it).
func (m *Model) LastFrame() string {
	if p := m.lastFrame.Load(); p != nil {
		return *p
	}
	return ""
}

// Stack returns the current views (tests).
func (m *Model) Stack() []views.View { return m.stack }
