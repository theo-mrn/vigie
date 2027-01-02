package views

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/theo-mrn/vigie/internal/core/apps"
	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/tui/components/chart"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// timelineWindows are the spans the timeline can show.
var timelineWindows = []time.Duration{time.Hour, 6 * time.Hour, 24 * time.Hour}

// TimelineView shows the state of each application over time, one band
// each, with the rollouts, restarts and warnings, and what happened to the
// application under the cursor.
type TimelineView struct {
	appsBase
	window int
	// back is how far in the past the right edge is (0: now).
	back   time.Duration
	offset int // first application drawn
	area   rect
	rowH   int
}

// NewTimelineView returns the timeline of the current namespace.
func NewTimelineView(env *Env) *TimelineView {
	return &TimelineView{appsBase: newAppsBase(env), rowH: 1}
}

// Title implements View.
func (v *TimelineView) Title() string { return "Timeline" }

// ScreenID implements AppScreen.
func (v *TimelineView) ScreenID() string { return ViewTimeline }

// Selection implements View.
func (v *TimelineView) Selection() Selection { return v.selection() }

// ClaimsKey implements KeyClaimer: w changes the window here.
func (v *TimelineView) ClaimsKey(msg tea.KeyPressMsg) bool { return msg.String() == "w" }

// KeyHelp implements View.
func (v *TimelineView) KeyHelp() []key.Binding {
	next := timelineWindows[(v.window+1)%len(timelineWindows)]
	arrows := "←→"
	if v.env.Theme.Icons.Mode == theme.IconsASCII {
		arrows = "left/right"
	}
	return append([]key.Binding{
		key.NewBinding(key.WithKeys("left", "right"), key.WithHelp(arrows, "earlier / later")),
		key.NewBinding(key.WithKeys("w"), key.WithHelp("w", "window "+chart.FormatSpan(next))),
	}, v.objectHelp(v.selection())...)
}

// Update implements View.
func (v *TimelineView) Update(msg tea.Msg) (View, tea.Cmd) {
	if cmd, ok := v.update(msg); ok {
		return v, cmd
	}
	km := v.env.Keys
	win := timelineWindows[v.window]
	switch m := msg.(type) {
	case tea.KeyPressMsg:
		i := v.index()
		switch {
		case m.String() == "w":
			v.window = (v.window + 1) % len(timelineWindows)
			v.back = 0
		case m.String() == "left":
			v.back = min(v.back+win/4, max(0, 24*time.Hour-win))
		case m.String() == "right":
			v.back = max(0, v.back-win/4)
		case key.Matches(m, km.Up):
			v.moveTo(i - 1)
		case key.Matches(m, km.Down):
			v.moveTo(i + 1)
		case key.Matches(m, km.PageUp):
			v.moveTo(i - 10)
		case key.Matches(m, km.PageDown):
			v.moveTo(i + 10)
		case key.Matches(m, km.Top):
			v.moveTo(0)
		case key.Matches(m, km.Bottom):
			v.moveTo(len(v.rep.Apps) - 1)
		default:
			cmd := v.objectKey(m, v.selection())
			return v, cmd
		}
	case tea.MouseWheelMsg:
		if m.Button == tea.MouseWheelUp {
			v.moveTo(v.index() - 1)
		} else {
			v.moveTo(v.index() + 1)
		}
	case tea.MouseClickMsg:
		if v.area.contains(m.X, m.Y) {
			v.moveTo(v.offset + (m.Y-v.area.y)/v.rowH)
		}
	}
	return v, nil
}

// View implements View.
func (v *TimelineView) View(w, h int) string {
	if w <= 0 || h <= 0 {
		return ""
	}
	if len(v.rep.Apps) == 0 {
		return v.message(w, h)
	}
	th := v.env.Theme
	s := &th.S
	iw := max(1, w-4)
	nameW := 12
	for i := range v.rep.Apps {
		nameW = max(nameW, textutil.Width(v.name(v.rep.Apps[i].Ref)), textutil.Width(v.status(&v.rep.Apps[i])))
	}
	nameW = min(nameW, max(10, iw/4))
	bandW := max(1, iw-nameW-2)
	to := v.env.Now().Add(-v.back)
	from := to.Add(-timelineWindows[v.window])

	// Bands of three lines (band, marks, blank), or two when many.
	eventsH := min(10, h/3)
	room := max(1, h-3-eventsH)
	v.rowH = 3
	if 3*len(v.rep.Apps) > room {
		v.rowH = 2
	}
	shown := min(len(v.rep.Apps), max(1, room/v.rowH))
	i := v.index()
	v.offset = max(0, min(max(min(v.offset, i), i-shown+1), len(v.rep.Apps)-shown))
	v.area = rect{x: 0, y: 3, w: w, h: shown * v.rowH}

	var tabs strings.Builder
	for j, d := range timelineWindows {
		st := s.TabInactive
		if j == v.window {
			st = s.TabPill
		}
		tabs.WriteString(st.Render(" " + chart.FormatSpan(d) + " "))
	}
	lines := []string{
		"  " + spread(v.legend(), tabs.String(), iw, th.Icons.Ellipsis),
		"",
		"  " + strings.Repeat(" ", nameW+2) + s.Faint.Render(v.axis(from, to, bandW)),
	}
	for j := v.offset; j < v.offset+shown; j++ {
		a := &v.rep.Apps[j]
		name, status := textutil.Pad(v.name(a.Ref), nameW, false, th.Icons.Ellipsis), textutil.Pad(v.status(a), nameW, false, th.Icons.Ellipsis)
		edge := "  "
		st := s.Muted
		if a.Severity() > 0 {
			name, st = s.Bold.Render(name), th.HealthStyle(appHealth(a))
		}
		if j == i {
			edge = s.Accent.Render(th.Icons.Cursor) + " "
			name = s.Accent.Bold(true).Render(textutil.Pad(v.name(a.Ref), nameW, false, th.Icons.Ellipsis))
		}
		lines = append(lines,
			edge+name+"  "+v.band(a, from, to, bandW),
			edge+st.Render(status)+"  "+v.marks(a, from, to, bandW))
		if v.rowH == 3 {
			lines = append(lines, "")
		}
	}
	lines = append(lines, v.happened(&v.rep.Apps[i], from, to, iw, h-len(lines))...)
	return th.Paint(textutil.Fit(strings.Join(lines, "\n"), w, h), w, theme.TintCanvas)
}

func (v *TimelineView) status(a *apps.App) string {
	switch {
	case a.Problem != nil:
		return a.Problem.Status
	case a.Desired == 0:
		return "scaled to zero"
	}
	return "healthy"
}

// bandGlyphs are the cells of a band: healthy, at risk, failing, not
// watched. Without colors each state has its own character.
func bandGlyphs(th *theme.Theme) (ok, warn, bad, unknown string) {
	if th.Icons.Mode == theme.IconsASCII {
		return "=", "~", "x", "."
	}
	if th.Colorless() {
		return "░", "▒", "█", "·"
	}
	return "▆", "▆", "▆", "·"
}

func markGlyph(th *theme.Theme, k apps.MarkKind) string {
	ascii := th.Icons.Mode == theme.IconsASCII
	switch {
	case k == apps.MarkRollout && ascii:
		return th.S.Accent.Render("^")
	case k == apps.MarkRollout:
		return th.S.Accent.Render("▲")
	case k == apps.MarkRestart && ascii:
		return th.HealthStyle(render.HealthBad).Render("r")
	case k == apps.MarkRestart:
		return th.HealthStyle(render.HealthBad).Render("↻")
	}
	return th.HealthStyle(render.HealthWarn).Render("!")
}

func (v *TimelineView) legend() string {
	th := v.env.Theme
	_, _, _, unknown := bandGlyphs(th)
	m := th.S.Muted
	return markGlyph(th, apps.MarkRollout) + m.Render(" rollout   ") + markGlyph(th, apps.MarkRestart) + m.Render(" restart   ") +
		markGlyph(th, apps.MarkWarning) + m.Render(" warning   ") + th.S.Faint.Render(strings.Repeat(unknown, 3)) + m.Render(" before Vigie was watching")
}

// axis writes clock times under six divisions, w wide.
func (v *TimelineView) axis(from, to time.Time, w int) string {
	const n = 6
	out := ""
	for i := range n {
		at := from.Add(to.Sub(from) * time.Duration(i) / n).Local().Format("15:04")
		if pad := i*w/n - textutil.Width(out); i == 0 || pad > 0 {
			out += strings.Repeat(" ", max(0, pad)) + at
		}
	}
	end := "now"
	if v.back > 0 {
		end = to.Local().Format("15:04")
	}
	if pad := w - textutil.Width(out) - textutil.Width(end); pad > 0 {
		out += strings.Repeat(" ", pad) + end
	}
	return textutil.Truncate(out, w, "")
}

// band is the state of an application from one time to another, w wide.
func (v *TimelineView) band(a *apps.App, from, to time.Time, w int) string {
	th := v.env.Theme
	okG, warnG, badG, unknown := bandGlyphs(th)
	step := to.Sub(from) / time.Duration(w)
	overlaps := func(f, t, x, y time.Time) bool { return f.Before(y) && (t.IsZero() || !t.Before(x)) }
	return runs(w, func(i int) int {
		x := from.Add(step * time.Duration(i))
		y := x.Add(step)
		state := -1
		if !a.Created.IsZero() && a.Created.After(y) {
			return -2
		}
		for _, p := range v.rep.Observed {
			if overlaps(p.From, p.To, x, y) {
				state = 0
			}
		}
		for _, sp := range a.Spans {
			if overlaps(sp.From, sp.To, x, y) {
				state = max(state, int(sp.Severity))
			}
		}
		return state
	}, func(state, n int) string {
		g, st := unknown, th.S.Faint
		switch state {
		case -2:
			g = " "
		case 0:
			g, st = okG, th.S.ChartArea
		case int(problems.Warning):
			g, st = warnG, th.HealthStyle(render.HealthWarn)
		case int(problems.Critical):
			g, st = badG, th.HealthStyle(render.HealthBad)
		}
		return st.Render(strings.Repeat(g, n))
	})
}

// runs draws w cells, equal neighbors together.
func runs(w int, at func(int) int, draw func(state, n int) string) string {
	var b strings.Builder
	for i := 0; i < w; {
		st, j := at(i), i+1
		for j < w && at(j) == st {
			j++
		}
		b.WriteString(draw(st, j-i))
		i = j
	}
	return b.String()
}

// marks is the line of glyphs under a band. When several fall in one
// cell, the rollout wins: it is most often the cause of the others.
func (v *TimelineView) marks(a *apps.App, from, to time.Time, w int) string {
	cells := make([]string, w)
	for _, m := range slices.Backward(slices.SortedStableFunc(slices.Values(a.Marks), func(x, y apps.Mark) int { return cmp.Compare(x.Kind, y.Kind) })) {
		if m.At.Before(from) || m.At.After(to) {
			continue
		}
		i := min(w-1, int(float64(w)*float64(m.At.Sub(from))/float64(to.Sub(from))))
		cells[i] = markGlyph(v.env.Theme, m.Kind)
	}
	for i, c := range cells {
		if c == "" {
			cells[i] = " "
		}
	}
	return strings.Join(cells, "")
}

// happened lists what happened to an application in the window, in order.
func (v *TimelineView) happened(a *apps.App, from, to time.Time, w, h int) []string {
	th := v.env.Theme
	s := &th.S
	if h < 3 {
		return nil
	}
	type entry struct {
		at           time.Time
		glyph        string
		text, detail string
		st           lipgloss.Style
	}
	var es []entry
	in := func(t time.Time) bool { return !t.IsZero() && !t.Before(from) && !t.After(to) }
	for _, m := range a.Marks {
		if in(m.At) {
			es = append(es, entry{m.At, markGlyph(th, m.Kind), m.Text, m.Detail, s.Base})
		}
	}
	for _, sp := range a.Spans {
		health := render.HealthWarn
		if sp.Severity == problems.Critical {
			health = render.HealthBad
		}
		if in(sp.From) {
			detail := ""
			if sp.To.IsZero() {
				detail = v.reason(a)
			}
			es = append(es, entry{sp.From, th.HealthBadge(health), sp.Status, detail, th.HealthStyle(health)})
		}
		if in(sp.To) {
			es = append(es, entry{sp.To, th.HealthBadge(render.HealthOK), "Back to normal", "after " + render.FormatAge(sp.From, sp.To), s.Base})
		}
	}
	slices.SortStableFunc(es, func(x, y entry) int { return x.at.Compare(y.at) })
	title := s.Bold.Render("What happened to " + v.name(a.Ref))
	if u := v.usage(a); u.ok {
		const sw = 16
		health := appHealth(a)
		title = spread(title, s.Muted.Render("CPU ")+spark(th, u.cpu, sw, 1, 10, health)[0]+" "+formatCPU(last(u.cpu))+
			s.Muted.Render("   Memory ")+spark(th, u.mem, sw, 1, 16<<20, health)[0]+" "+formatMemory(last(u.mem)), w, th.Icons.Ellipsis)
	}
	out := []string{"  " + title}
	if len(es) == 0 {
		return append(out, "  "+s.Faint.Render("Nothing in this window"))
	}
	if extra := len(es) - (h - 1); extra > 0 { // the most recent ones
		es = es[extra:]
	}
	textW := 0
	for _, e := range es {
		textW = max(textW, textutil.Width(e.text))
	}
	textW = min(textW, w/3)
	for _, e := range es {
		out = append(out, "  "+textutil.TruncateStyled(s.Muted.Render(e.at.Local().Format("15:04"))+"  "+e.glyph+" "+
			e.st.Render(textutil.Pad(textutil.Clean(e.text), textW, false, th.Icons.Ellipsis))+"   "+s.Muted.Render(textutil.Clean(e.detail)), w, th.Icons.Ellipsis))
	}
	return out
}

var _ AppScreen = (*TimelineView)(nil)
