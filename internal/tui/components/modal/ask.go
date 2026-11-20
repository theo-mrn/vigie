package modal

import (
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// Ask is a plain yes/no question from a plugin (ui/confirm): a title, a
// message, who asks, and when it is cancelled automatically. It never
// approves a write: writes have their own confirmation (Confirm).
type Ask struct {
	th       *theme.Theme
	title    string
	message  string
	src      contrib.Source
	deadline time.Time
	now      func() time.Time
	answer   func(ok bool) tea.Msg
	focusOK  bool
}

// NewAsk builds the dialog; answer(ok) is the message sent when the user
// answers (ok false on n, esc or the cancel button).
func NewAsk(th *theme.Theme, src contrib.Source, title, message string, deadline time.Time, now func() time.Time, answer func(ok bool) tea.Msg) *Ask {
	if title == "" {
		title = "Confirmation requested"
	}
	return &Ask{th: th, src: src, title: title, message: message, deadline: deadline, now: now, answer: answer}
}

func (a *Ask) reply(ok bool) tea.Cmd {
	answer := a.answer
	return func() tea.Msg { return answer(ok) }
}

// Update implements Modal.
func (a *Ask) Update(msg tea.Msg) (tea.Cmd, bool) {
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil, false
	}
	switch k.String() {
	case "esc", "ctrl+c", "n", "N", "q":
		return a.reply(false), true
	case "y", "Y":
		return a.reply(true), true
	case "left", "right", "tab", "shift+tab", "h", "l":
		a.focusOK = !a.focusOK
	case "enter", "space":
		return a.reply(a.focusOK), true
	}
	return nil, false
}

// View implements Modal.
func (a *Ask) View(maxW, _ int) string {
	th := a.th
	s := &th.S
	w := min(70, maxW-4)
	inner := w - 4
	lines := []string{on(th, s.SurfaceMuted, th.Origin(a.src)+" asks:"), ""}
	if a.message != "" {
		lines = append(lines, wrap(th, s.Base, a.message, inner)...)
		lines = append(lines, "")
	}
	lines = append(lines, wrap(th, s.SurfaceMuted, "Answering does not approve any change to the cluster: writes are always confirmed separately.", inner)...)
	lines = append(lines, "", a.buttons(), "",
		keyHints(th, "y", "yes", "n", "no", "⇆", "focus")+countdown(th, a.deadline, a.now))
	return frame(th, a.title, s.BorderFocus, lines, w)
}

func (a *Ask) buttons() string {
	s := &a.th.S
	btn := func(label string, focused bool) string {
		if !focused {
			return on(a.th, s.SurfaceMuted, "  "+label+"  ")
		}
		st := lipgloss.NewStyle().Background(a.th.Accent).Foreground(a.th.Surface).Bold(true)
		if a.th.LowColor() {
			st = lipgloss.NewStyle().Reverse(true).Bold(true)
		}
		return st.Render("[ " + label + " ]")
	}
	return btn("No", !a.focusOK) + on(a.th, s.Base, "   ") + btn("Yes", a.focusOK)
}

// countdown renders "  ·  auto-cancels in 4:59" for a deadline ("" when
// there is none).
func countdown(th *theme.Theme, deadline time.Time, now func() time.Time) string {
	if deadline.IsZero() || now == nil {
		return ""
	}
	left := max(0, deadline.Sub(now()))
	secs := int((left + time.Second - 1) / time.Second)
	st := th.S.SurfaceMuted
	if secs <= 30 {
		st = th.HealthStyle(render.HealthWarn).Inherit(th.S.Surface) // warn: about to expire
	}
	return on(th, th.S.SurfaceMuted, "  "+th.Icons.Dot+"  ") + on(th, st, fmt.Sprintf("auto-cancels in %d:%02d", secs/60, secs%60))
}
