package views

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/keys"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// ShiftMouse translates a mouse message by (-dx, -dy).
func ShiftMouse(msg tea.MouseMsg, dx, dy int) tea.MouseMsg {
	return relMouse(msg, rect{x: dx, y: dy})
}

// scrollText is a read-only, vertically scrollable block of pre-styled
// lines with an optional line-number gutter. Only visible lines are sliced
// at render time.
type scrollText struct {
	lines   []string
	offset  int
	height  int
	numbers bool
}

func (s *scrollText) SetLines(lines []string, keepOffset bool) {
	s.lines = lines
	if !keepOffset {
		s.offset = 0
	}
	s.clamp()
}

func (s *scrollText) clamp() {
	s.offset = max(0, min(s.offset, len(s.lines)-max(1, s.height)))
}

func (s *scrollText) Scroll(n int) {
	s.offset += n
	s.clamp()
}

// HandleKey applies navigation keys.
func (s *scrollText) HandleKey(msg tea.KeyPressMsg, km *keys.KeyMap) bool {
	h := max(1, s.height)
	switch {
	case key.Matches(msg, km.Down):
		s.Scroll(1)
	case key.Matches(msg, km.Up):
		s.Scroll(-1)
	case key.Matches(msg, km.PageDown):
		s.Scroll(h / 2)
	case key.Matches(msg, km.PageUp):
		s.Scroll(-h / 2)
	case key.Matches(msg, km.Top):
		s.offset = 0
	case key.Matches(msg, km.Bottom):
		s.offset = len(s.lines)
		s.clamp()
	default:
		return false
	}
	return true
}

// HandleMouse applies wheel events.
func (s *scrollText) HandleMouse(msg tea.MouseMsg) {
	if w, ok := msg.(tea.MouseWheelMsg); ok {
		switch w.Button {
		case tea.MouseWheelDown:
			s.Scroll(3)
		case tea.MouseWheelUp:
			s.Scroll(-3)
		}
	}
}

// View renders the visible lines in exactly w×h.
func (s *scrollText) View(th *theme.Theme, w, h int) string {
	s.height = h
	s.clamp()
	gw := 0
	if s.numbers {
		gw = len(fmt.Sprint(len(s.lines))) + 1
	}
	var b strings.Builder
	for i := 0; i < h; i++ {
		if i > 0 {
			b.WriteByte('\n')
		}
		li := s.offset + i
		if li >= len(s.lines) {
			b.WriteString(strings.Repeat(" ", w))
			continue
		}
		if gw > 0 {
			b.WriteString(th.S.Faint.Render(fmt.Sprintf("%*d ", gw-1, li+1)))
		}
		b.WriteString(textutil.PadStyled(s.lines[li], w-gw))
	}
	return b.String()
}

// Position returns "12–40 of 240" style info, or "" when everything fits.
func (s *scrollText) Position() string {
	if len(s.lines) <= s.height || s.height <= 0 {
		return ""
	}
	pct := 100 * (s.offset + s.height) / len(s.lines)
	return fmt.Sprintf("%d%% · %d lines", min(100, pct), len(s.lines))
}
