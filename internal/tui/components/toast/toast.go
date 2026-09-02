// Package toast shows short notifications (info, success, warning, error)
// stacked at the bottom right, dismissed automatically after a delay.
package toast

import (
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// Level is the severity of a toast.
type Level int

const (
	Info Level = iota
	Success
	Warn
	Error
)

// Durations before a toast disappears, by level. Errors stay longer.
var durations = map[Level]time.Duration{
	Info: 3 * time.Second, Success: 3 * time.Second, Warn: 5 * time.Second, Error: 8 * time.Second,
}

// MaxVisible is the number of toasts shown at once.
const MaxVisible = 3

// Toast is one notification.
type Toast struct {
	ID    int
	Level Level
	Text  string
	// Count is how many identical notifications this toast stands for
	// (PushCoalesce): shown as "×3".
	Count int
}

// ExpireMsg dismisses a toast.
type ExpireMsg struct{ ID int }

// Stack holds the visible toasts.
type Stack struct {
	items  []Toast
	nextID int
}

// Push adds a toast and returns the command that will dismiss it.
func (s *Stack) Push(level Level, text string) tea.Cmd {
	s.nextID++
	t := Toast{ID: s.nextID, Level: level, Text: strings.TrimSpace(text)}
	s.items = append(s.items, t)
	if len(s.items) > MaxVisible {
		s.items = s.items[len(s.items)-MaxVisible:]
	}
	id := t.ID
	return tea.Tick(durations[level], func(time.Time) tea.Msg { return ExpireMsg{ID: id} })
}

// PushCoalesce is Push for notifications that may repeat (plugin
// ui/notify): an identical toast still visible is bumped (its count grows
// and its delay restarts) instead of stacking another one.
func (s *Stack) PushCoalesce(level Level, text string) tea.Cmd {
	text = strings.TrimSpace(text)
	for i := range s.items {
		t := &s.items[i]
		if t.Level != level || t.Text != text {
			continue
		}
		s.nextID++
		t.ID = s.nextID
		t.Count = max(1, t.Count) + 1
		id := t.ID
		return tea.Tick(durations[level], func(time.Time) tea.Msg { return ExpireMsg{ID: id} })
	}
	return s.Push(level, text)
}

// Expire removes a toast. It reports whether something changed.
func (s *Stack) Expire(id int) bool {
	for i, t := range s.items {
		if t.ID == id {
			s.items = append(s.items[:i], s.items[i+1:]...)
			return true
		}
	}
	return false
}

// DismissAll removes every toast.
func (s *Stack) DismissAll() { s.items = nil }

// Items returns the visible toasts, oldest first.
func (s *Stack) Items() []Toast { return s.items }

// Len is the number of visible toasts.
func (s *Stack) Len() int { return len(s.items) }

// View renders the toasts as boxes stacked vertically, each at most maxW
// wide. Returns "" when there is nothing to show.
func (s *Stack) View(th *theme.Theme, maxW int) string {
	if len(s.items) == 0 || maxW < 12 {
		return ""
	}
	boxes := make([]string, 0, len(s.items))
	for _, t := range s.items {
		boxes = append(boxes, render(th, t, maxW))
	}
	return lipgloss.JoinVertical(lipgloss.Right, boxes...)
}

func render(th *theme.Theme, t Toast, maxW int) string {
	var icon string
	var st lipgloss.Style
	switch t.Level {
	case Success:
		icon, st = th.Icons.Success, th.S.ToastSuccess
	case Warn:
		icon, st = th.Icons.Warn, th.S.ToastWarn
	case Error:
		icon, st = th.Icons.Error, th.S.ToastError
	default:
		icon, st = th.Icons.Info, th.S.ToastInfo
	}
	text := t.Text
	if t.Count > 1 {
		times := "×"
		if th.Icons.Mode == theme.IconsASCII {
			times = "x"
		}
		text += " (" + times + strconv.Itoa(t.Count) + ")"
	}
	textW := min(maxW-6, max(20, textutil.Width(text)))
	lines := textutil.Wrap(text, textW)
	if len(lines) > 4 {
		lines = append(lines[:3], textutil.Truncate(lines[3], textW-1, "")+th.Icons.Ellipsis)
	}
	w := 0
	for _, l := range lines {
		w = max(w, textutil.Width(l))
	}
	surface := th.S.Surface
	var body strings.Builder
	for i, l := range lines {
		if i > 0 {
			body.WriteByte('\n')
		}
		prefix := "  "
		if i == 0 {
			prefix = icon + " "
		}
		body.WriteString(st.Inherit(surface).Bold(true).Render(prefix))
		body.WriteString(surface.Render(textutil.Pad(l, w, false, "")))
	}
	box := th.Icons.Box
	border := lipgloss.Border{Top: box.H, Bottom: box.H, Left: box.V, Right: box.V, TopLeft: box.TL, TopRight: box.TR, BottomLeft: box.BL, BottomRight: box.BR}
	return lipgloss.NewStyle().
		Border(border).BorderForeground(st.GetForeground()).
		BorderBackground(th.Surface).
		Background(th.Surface).
		Padding(0, 1).
		Render(body.String())
}
