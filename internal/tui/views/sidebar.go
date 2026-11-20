package views

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// Sidebar geometry: its width, and the screen width under which it hides
// (the list keeps room for its columns).
const (
	SidebarW         = 24
	SidebarMinScreen = 110
)

// sideEntry is a line of the sidebar that opens something: a kind list or
// a view.
type sideEntry struct {
	section string
	label   string
	kind    resource.Kind // set for kind lists
	view    string        // set for views (problems, security overview)
}

// id identifies the entry, as ActiveID does for the views on screen.
func (e sideEntry) id() string {
	if e.view != "" {
		return "view:" + e.view
	}
	return "kind:" + e.kind.ID()
}

// sideSections lists the kinds of the sidebar, by section, as lookups:
// kinds the cluster does not serve (no Argo CD) are left out.
var sideSections = []struct {
	title string
	kinds []struct{ lookup, label string }
}{
	{"Workloads", []struct{ lookup, label string }{
		{"pods", "Pods"}, {"deployments", "Deployments"}, {"statefulsets", "StatefulSets"},
		{"daemonsets", "DaemonSets"}, {"jobs", "Jobs"}, {"cronjobs", "CronJobs"},
	}},
	{"Network", []struct{ lookup, label string }{
		{"services", "Services"}, {"ingresses", "Ingresses"}, {"networkpolicies", "NetworkPolicies"},
	}},
	{"Config", []struct{ lookup, label string }{
		{"configmaps", "ConfigMaps"}, {"secrets", "Secrets"}, {"serviceaccounts", "ServiceAccounts"},
	}},
	{"Storage", []struct{ lookup, label string }{
		{"persistentvolumeclaims", "PVCs"}, {"persistentvolumes", "PVs"},
	}},
	{"GitOps", []struct{ lookup, label string }{
		{problems.ArgoApplications, "Applications"},
	}},
	{"Cluster", []struct{ lookup, label string }{
		{"nodes", "Nodes"}, {"namespaces", "Namespaces"}, {"events", "Events"},
	}},
}

// Sidebar is the navigation column on the left: an overview (cluster,
// problems, security), then the kinds grouped by section, with their count when the
// cache already holds them and their worst problem.
type Sidebar struct {
	env     *Env
	entries []sideEntry
	cursor  int
	offset  int
	focused bool
	hidden  bool
	// rows maps the lines of the last frame to entries (-1: none).
	rows []int
}

// NewSidebar builds the sidebar for the kinds of the current session.
func NewSidebar(env *Env) *Sidebar {
	s := &Sidebar{env: env}
	s.Rebuild()
	return s
}

// Rebuild lists the entries again (after a context switch: the new
// cluster may serve other kinds).
func (s *Sidebar) Rebuild() {
	s.entries = []sideEntry{
		{section: "Overview", label: "Cluster", view: ViewCluster},
		{section: "Overview", label: "Problems", view: ViewProblems},
		{section: "Overview", label: "Security", view: ViewSecurityOverview},
	}
	for _, sec := range sideSections {
		for _, k := range sec.kinds {
			kind, ok := s.env.Engine.LookupKind(k.lookup)
			if !ok || kind.GVR.Resource == "" {
				continue
			}
			s.entries = append(s.entries, sideEntry{section: sec.title, label: k.label, kind: kind})
		}
	}
	s.cursor = min(s.cursor, max(0, len(s.entries)-1))
}

// Width is the sidebar's width on a screen w wide: 0 when hidden or when
// the screen is too narrow.
func (s *Sidebar) Width(w int) int {
	if s.hidden || w < SidebarMinScreen {
		return 0
	}
	return SidebarW
}

// Focused reports whether the sidebar has the keyboard.
func (s *Sidebar) Focused() bool { return s.focused }

// Blur gives the keyboard back to the view.
func (s *Sidebar) Blur() { s.focused = false }

// Focus takes the keyboard, the cursor on the open entry; a hidden sidebar
// shows again.
func (s *Sidebar) Focus(active string) {
	s.hidden = false
	s.focused = true
	for i, e := range s.entries {
		if e.id() == active {
			s.cursor = i
		}
	}
}

// ToggleHidden hides or shows the sidebar.
func (s *Sidebar) ToggleHidden() {
	s.hidden = !s.hidden
	if s.hidden {
		s.focused = false
	}
}

// HandleKey handles a key while focused; false lets global keys through.
func (s *Sidebar) HandleKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	km := s.env.Keys
	switch {
	case key.Matches(msg, km.Back):
		s.focused = false
		return true, nil
	case key.Matches(msg, km.Up):
		s.cursor = max(0, s.cursor-1)
		return true, nil
	case key.Matches(msg, km.Down):
		s.cursor = min(len(s.entries)-1, s.cursor+1)
		return true, nil
	case key.Matches(msg, km.Top):
		s.cursor = 0
		return true, nil
	case key.Matches(msg, km.Bottom):
		s.cursor = max(0, len(s.entries)-1)
		return true, nil
	case key.Matches(msg, km.Enter), msg.String() == "right", msg.String() == "l":
		s.focused = false
		return true, s.open(s.cursor)
	}
	return false, nil
}

// Click opens the entry on line y of the sidebar (0 = its first line).
func (s *Sidebar) Click(y int) tea.Cmd {
	if y < 0 || y >= len(s.rows) || s.rows[y] < 0 {
		return nil
	}
	s.cursor = s.rows[y]
	s.focused = false
	return s.open(s.cursor)
}

func (s *Sidebar) open(i int) tea.Cmd {
	if i < 0 || i >= len(s.entries) {
		return nil
	}
	e := s.entries[i]
	if e.view != "" {
		return func() tea.Msg { return msgs.OpenView{ID: e.view} }
	}
	return func() tea.Msg { return msgs.OpenKind{Kind: e.kind} }
}

// KeyHelp is the help bar while the sidebar has the keyboard.
func (s *Sidebar) KeyHelp() []key.Binding {
	km := s.env.Keys
	return []key.Binding{
		key.NewBinding(key.WithKeys("enter"), key.WithHelp("⏎", "open")),
		key.NewBinding(key.WithKeys("up"), key.WithHelp("↑↓", "move")),
		key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back to the view")),
		km.SidebarToggle,
	}
}

// ActiveID is the sidebar entry of what is on screen: the topmost view of
// the stack that has one (a security overview opened over the problems
// marks Security; a drill-down list keeps the entry of its root).
func ActiveID(stack []View) string {
	for i := len(stack) - 1; i >= 0; i-- {
		if id := sideID(stack[i], i == 0); id != "" {
			return id
		}
	}
	return ""
}

// sideID is the sidebar entry of one view; only a root list stands for
// its kind (a pushed list is a drill-down: pods of a deployment).
func sideID(v View, root bool) string {
	switch t := v.(type) {
	case *TableView:
		return t.spec.sideID
	case *ClusterView:
		return "view:" + ViewCluster
	case *ListView:
		switch {
		case IsProblemsView(t):
			return "view:" + ViewProblems
		case root && t.Kind().GVR.Resource != "":
			return "kind:" + t.Kind().ID()
		}
	}
	return ""
}

// View draws the sidebar, w×h, with the entry of the root view (active)
// marked.
func (s *Sidebar) View(w, h int, active string) string {
	th := s.env.Theme
	st := &th.S
	ns := s.env.Namespace
	rep := s.env.Engine.Problems(ns)
	worst := map[string]problems.Severity{}
	for _, p := range rep.Problems {
		worst[p.Ref.Kind] = max(worst[p.Ref.Kind], p.Severity)
	}

	// Lines: a blank line and a title before each section.
	type line struct {
		text  string
		entry int
	}
	sections := 0
	for i, e := range s.entries {
		if i == 0 || e.section != s.entries[i-1].section {
			sections++
		}
	}
	// A blank line between sections, unless the screen is too short.
	spaced := len(s.entries)+2*sections-1 <= h
	var lines []line
	cur := -1
	section := ""
	for i, e := range s.entries {
		if e.section != section {
			section = e.section
			if len(lines) > 0 && spaced {
				lines = append(lines, line{"", -1})
			}
			lines = append(lines, line{"  " + st.SideSection.Render(strings.ToUpper(section)), -1})
		}
		if (s.focused && i == s.cursor) || (!s.focused && e.id() == active) {
			cur = len(lines)
		}
		lines = append(lines, line{s.entryLine(e, i, w, active, rep.Summary, worst), i})
	}

	// Scroll so the cursor (or the open entry) stays in sight.
	if cur >= 0 {
		if cur < s.offset {
			s.offset = max(0, cur-1)
		}
		if cur >= s.offset+h {
			s.offset = cur - h + 2
		}
	}
	s.offset = max(0, min(s.offset, len(lines)-h))
	var b strings.Builder
	s.rows = s.rows[:0]
	for y := 0; y < h; y++ {
		if y > 0 {
			b.WriteByte('\n')
		}
		i := s.offset + y
		if i >= len(lines) {
			s.rows = append(s.rows, -1)
			continue
		}
		b.WriteString(lines[i].text)
		s.rows = append(s.rows, lines[i].entry)
	}
	return th.Paint(textutil.Fit(b.String(), w, h), w, theme.TintSunken)
}

// entryLine is " ▍Pods            6 ✗ ": the rail and a light background on
// the open entry, the cursor's selection while focused, the cached count
// and the health of the worst problem of the kind.
func (s *Sidebar) entryLine(e sideEntry, i, w int, active string, sum problems.Summary, worst map[string]problems.Severity) string {
	th := s.env.Theme
	st := &th.S
	count, health := "", render.HealthUnknown
	switch e.view {
	case ViewProblems:
		if n := sum.Total(); n > 0 {
			count = fmt.Sprint(n)
		}
		health = sevHealth(problemSeverity(sum)) // nothing when all is well
	case "":
		if n, ok := s.env.Engine.Count(e.kind, s.env.Namespace); ok {
			count = fmt.Sprint(n)
		}
		health = sevHealth(worst[e.kind.ID()])
	}
	isActive := e.id() == active
	cursor := s.focused && i == s.cursor
	labelW := max(1, w-10) // rail, space, label, count (4), space, space, glyph, space
	itemSt, countSt := st.SideItem, st.SideCount
	switch {
	case cursor:
		itemSt, countSt = st.Selected, st.Selected
	case isActive:
		itemSt, countSt = st.SideActive, st.SideActive.Bold(false).Foreground(th.Muted)
	}
	rail := " "
	if isActive {
		rail = st.Rail.Render(th.Icons.RailThick())
	}
	// The highlight of the open entry or of the cursor runs to the edge,
	// glyph included.
	glyph := itemSt.Render(" ")
	if health != render.HealthUnknown {
		glyph = th.HealthStyle(health).Inherit(itemSt).Render(th.Icons.HealthGlyph(health))
	}
	return rail + itemSt.Render(" "+textutil.Pad(e.label, labelW, false, th.Icons.Ellipsis)) +
		countSt.Render(textutil.Pad(count, 4, true, "")+" ") + itemSt.Render(" ") + glyph + itemSt.Render(" ")
}

// problemSeverity is the worst severity of a summary (0 when none).
func problemSeverity(sum problems.Summary) problems.Severity {
	switch {
	case sum.Critical > 0:
		return problems.Critical
	case sum.Warning > 0:
		return problems.Warning
	}
	return 0
}

// sevHealth maps a problem severity onto a health color.
func sevHealth(s problems.Severity) render.Health {
	switch s {
	case problems.Critical:
		return render.HealthBad
	case problems.Warning:
		return render.HealthWarn
	}
	return render.HealthUnknown
}
