package views

import (
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/logs"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/components/panel"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
)

// LogsView is the full-screen logs view (§5.6): pods, containers,
// workloads or services, merged with colored per-source prefixes.
type LogsView struct {
	env   *Env
	id    int
	title string
	pane  *logPane
}

// NewLogsView returns the logs view of targets (container "" = all).
func NewLogsView(env *Env, targets []resource.Ref, container, title string) *LogsView {
	v := &LogsView{env: env, id: env.NewID(), title: title, pane: newLogPane(env, false)}
	v.pane.req = logs.Request{Targets: targets, Container: container, TailLines: logs.DefaultTailLines}
	if v.title == "" && len(targets) > 0 {
		v.title = targets[0].Name
		if len(targets) > 1 {
			v.title = plural(len(targets), "object")
		}
		if container != "" {
			v.title += "/" + container
		}
	}
	return v
}

// ID implements View.
func (v *LogsView) ID() int { return v.id }

// Title implements View.
func (v *LogsView) Title() string { return "logs " + v.title }

// Capturing implements View.
func (v *LogsView) Capturing() bool { return v.pane.capturing() }

// ClaimsKey implements KeyClaimer: n/N, c, w… are log keys here.
func (v *LogsView) ClaimsKey(msg tea.KeyPressMsg) bool { return v.pane.claims(msg) }

// Busy implements View.
func (v *LogsView) Busy() bool { return v.pane.starting }

// Selection implements View: the first target, for the security line.
func (v *LogsView) Selection() Selection {
	if len(v.pane.req.Targets) == 0 {
		return Selection{}
	}
	return refSelection(v.pane.req.Targets[0])
}

// Pane exposes the pane state (tests).
func (v *LogsView) Pane() *logPane { return v.pane }

// Init implements View.
func (v *LogsView) Init() tea.Cmd { return v.pane.start() }

// Close implements View: the stream is closed, no goroutine survives.
func (v *LogsView) Close() { v.pane.stop() }

// Update implements View.
func (v *LogsView) Update(msg tea.Msg) (View, tea.Cmd) {
	switch m := msg.(type) {
	case tea.KeyPressMsg:
		if !v.pane.capturing() && key.Matches(m, v.env.Keys.Back) {
			switch {
			case v.pane.needle != "":
				v.pane.setSearch("")
				return v, nil
			case v.pane.filterRe != nil:
				v.pane.setFilter("")
				return v, nil
			}
			return v, msgs.Cmd(msgs.Pop{})
		}
		_, cmd := v.pane.handleKey(m)
		return v, cmd
	case tea.MouseMsg:
		v.pane.handleMouse(m)
		return v, nil
	case tea.PasteMsg:
		v.pane.paste(m)
		return v, nil
	}
	return v, v.pane.update(msg)
}

// KeyHelp implements View.
func (v *LogsView) KeyHelp() []key.Binding {
	out := v.pane.keyHelp()
	if !v.pane.capturing() {
		out = append(out, key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back")))
	}
	return out
}

// View implements View.
func (v *LogsView) View(w, h int) string {
	if w <= 0 || h <= 0 {
		return ""
	}
	th := v.env.Theme
	s := &th.S
	iw, ih := panel.Inner(w, h)
	p := v.pane
	title := s.PanelTitleFocus.Render("Logs") + s.Muted.Render(" "+th.Icons.Dot+" ") + s.Accent.Render(v.title)
	for _, f := range p.flags() {
		title += s.Muted.Render(" "+th.Icons.Dot+" ") + s.Muted.Render(f)
	}
	right := ""
	if sum, errs := p.sourceSummary(); sum != "" {
		st := s.Muted
		if errs > 0 {
			st = s.Danger
		}
		right = st.Render(sum)
	}
	var body []string
	bodyH := ih
	if len(p.sources) > 1 || hasSourceError(p.sources) {
		body = append(body, p.sourceStateLine(iw))
		bodyH--
	}
	body = append(body, p.view(iw, max(1, bodyH)))
	footerSt := s.Faint
	if p.paused {
		footerSt = th.HealthStyle(2)
	}
	return panel.Render(th, panel.Box{
		Width: w, Height: h, Title: title, Right: right, Footer: footerSt.Render(p.status()),
		Focused: true, Body: strings.Join(body, "\n"),
	})
}

func hasSourceError(srcs []logs.Source) bool {
	for _, s := range srcs {
		if s.State == logs.SourceError {
			return true
		}
	}
	return false
}

var _ View = (*LogsView)(nil)

// ---- Logs tab ---------------------------------------------------------------------

// logRequest returns the log request of a target (ok false when the
// target has no logs).
func logRequest(tg Target) (logs.Request, bool) {
	if !tg.Valid {
		return logs.Request{}, false
	}
	if tg.Pseudo {
		if tg.Owner.Name == "" {
			return logs.Request{}, false
		}
		return logs.Request{Targets: []resource.Ref{tg.Owner}, Container: tg.Ref.Name, TailLines: logs.DefaultTailLines}, true
	}
	if !msgs.Loggable(tg.Ref.Kind) {
		return logs.Request{}, false
	}
	return logs.Request{Targets: []resource.Ref{tg.Ref}, TailLines: logs.DefaultTailLines}, true
}

type logsTab struct {
	env    *Env
	target Target
	pane   *logPane
	active bool
}

func newLogsTab(e *Env) *logsTab { return &logsTab{env: e, pane: newLogPane(e, true)} }

func sameRequest(a, b logs.Request) bool {
	if a.Container != b.Container || len(a.Targets) != len(b.Targets) {
		return false
	}
	for i := range a.Targets {
		if a.Targets[i].Kind != b.Targets[i].Kind || a.Targets[i].Namespace != b.Targets[i].Namespace || a.Targets[i].Name != b.Targets[i].Name {
			return false
		}
	}
	return true
}

func (t *logsTab) SetTarget(tg Target, changed, active bool) tea.Cmd {
	t.target = tg
	t.active = active
	req, ok := logRequest(tg)
	if !ok {
		t.pane.stop()
		t.pane.req = logs.Request{}
		t.pane.reset()
		return nil
	}
	req.Previous = t.pane.req.Previous && !changed
	if sameRequest(req, t.pane.req) && t.pane.running() {
		return nil
	}
	t.pane.req = req
	if !active {
		t.pane.stop()
		return nil
	}
	return t.pane.start()
}

func (t *logsTab) Activate() tea.Cmd {
	t.active = true
	if t.pane.running() || len(t.pane.req.Targets) == 0 {
		return nil
	}
	return t.pane.start()
}

// Deactivate stops streaming when another tab is shown.
func (t *logsTab) Deactivate() {
	t.active = false
	t.pane.stop()
}

func (t *logsTab) Update(msg tea.Msg) tea.Cmd { return t.pane.update(msg) }

func (t *logsTab) HandleKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	if !t.pane.capturing() && key.Matches(msg, t.env.Keys.Back) {
		switch {
		case t.pane.needle != "":
			t.pane.setSearch("")
			return true, nil
		case t.pane.filterRe != nil:
			t.pane.setFilter("")
			return true, nil
		}
		return false, nil
	}
	return t.pane.handleKey(msg)
}

func (t *logsTab) HandleMouse(msg tea.MouseMsg) tea.Cmd { t.pane.handleMouse(msg); return nil }

// Capturing reports whether the search or filter input has focus.
func (t *logsTab) Capturing() bool { return t.pane.capturing() }

// ClaimsKey reports whether the tab uses a key the root treats as global.
func (t *logsTab) ClaimsKey(msg tea.KeyPressMsg) bool { return t.pane.claims(msg) }

func (t *logsTab) View(w, h int, _ bool) string {
	if !t.target.Valid {
		return noSelection(t.env, w, h)
	}
	s := &t.env.Theme.S
	if len(t.pane.req.Targets) == 0 {
		return textutil.Fit("\n"+s.Muted.Render(textutil.Center("No logs for this object", w)), w, h)
	}
	head := ""
	if sum, errs := t.pane.sourceSummary(); sum != "" {
		st := s.Faint
		if errs > 0 {
			st = s.Danger
		}
		head = st.Render(textutil.Truncate(sum, w, t.env.Theme.Icons.Ellipsis))
		if fl := t.pane.flags(); len(fl) > 0 {
			head += s.Faint.Render(" " + t.env.Theme.Icons.Dot + " " + strings.Join(fl, " "))
		}
	}
	if head == "" || h < 4 {
		return t.pane.view(w, h)
	}
	return textutil.TruncateStyled(head, w, t.env.Theme.Icons.Ellipsis) + "\n" + t.pane.view(w, h-1)
}

func (t *logsTab) Status() string {
	if len(t.pane.req.Targets) == 0 {
		return ""
	}
	return t.pane.status()
}

func (t *logsTab) KeyHelp() []key.Binding {
	out := t.pane.keyHelp()
	if len(out) > 4 {
		out = out[:4]
	}
	return out
}
func (t *logsTab) Busy() bool { return t.pane.starting }
func (t *logsTab) Close()     { t.pane.stop() }
