// Package input is a minimal single-line text editor used by the filter,
// the palette and prompts. Unlike bubbles/textinput it has no blinking
// cursor: nothing ticks while the UI is idle (CPU ~0, §10) and rendering is
// deterministic for golden tests.
package input

import (
	"strings"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/mattn/go-runewidth"

	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// Model is a single-line editor.
type Model struct {
	Prompt      string
	Placeholder string
	CharLimit   int
	// Surface, when set, is the background of the text (inputs in dialogs).
	Surface *lipgloss.Style

	value []rune
	pos   int
	th    *theme.Theme
}

// New returns an empty input.
func New(th *theme.Theme, prompt, placeholder string) Model {
	return Model{th: th, Prompt: prompt, Placeholder: placeholder}
}

// Value returns the text.
func (m *Model) Value() string { return string(m.value) }

// SetValue replaces the text and moves the cursor to the end.
func (m *Model) SetValue(s string) {
	m.value = []rune(s)
	m.pos = len(m.value)
}

// Reset clears the text.
func (m *Model) Reset() { m.value, m.pos = nil, 0 }

// Update applies a key press or a paste. It reports whether the value changed.
func (m *Model) Update(msg tea.Msg) (changed bool) {
	before := string(m.value)
	switch msg := msg.(type) {
	case tea.PasteMsg:
		m.insert([]rune(strings.ReplaceAll(msg.Content, "\n", " ")))
	case tea.KeyPressMsg:
		switch msg.String() {
		case "left", "ctrl+b":
			m.pos = max(0, m.pos-1)
		case "right", "ctrl+f":
			m.pos = min(len(m.value), m.pos+1)
		case "home", "ctrl+a":
			m.pos = 0
		case "end", "ctrl+e":
			m.pos = len(m.value)
		case "backspace", "ctrl+h":
			if m.pos > 0 {
				m.value = append(m.value[:m.pos-1], m.value[m.pos:]...)
				m.pos--
			}
		case "delete", "ctrl+d":
			if m.pos < len(m.value) {
				m.value = append(m.value[:m.pos], m.value[m.pos+1:]...)
			}
		case "ctrl+u":
			m.value = m.value[m.pos:]
			m.pos = 0
		case "ctrl+k":
			m.value = m.value[:m.pos]
		case "ctrl+w", "alt+backspace":
			i := m.pos
			for i > 0 && unicode.IsSpace(m.value[i-1]) {
				i--
			}
			for i > 0 && !unicode.IsSpace(m.value[i-1]) {
				i--
			}
			m.value = append(m.value[:i], m.value[m.pos:]...)
			m.pos = i
		case "space":
			m.insert([]rune{' '})
		default:
			if msg.Text != "" && msg.Mod&(tea.ModCtrl|tea.ModAlt) == 0 {
				m.insert([]rune(msg.Text))
			}
		}
	}
	return string(m.value) != before
}

func (m *Model) insert(rs []rune) {
	if m.CharLimit > 0 && len(m.value)+len(rs) > m.CharLimit {
		rs = rs[:max(0, m.CharLimit-len(m.value))]
	}
	v := make([]rune, 0, len(m.value)+len(rs))
	v = append(v, m.value[:m.pos]...)
	v = append(v, rs...)
	v = append(v, m.value[m.pos:]...)
	m.value = v
	m.pos += len(rs)
}

// View renders prompt, text and a block cursor in at most w cells. When the
// text is wider than the space, it scrolls to keep the cursor visible.
func (m *Model) View(w int, focused bool) string {
	s := m.th.S
	if m.Surface != nil {
		s.InputPrompt = s.InputPrompt.Inherit(*m.Surface)
		s.InputText = s.InputText.Inherit(*m.Surface)
		s.InputPlaceholder = s.InputPlaceholder.Inherit(*m.Surface)
	}
	prompt := s.InputPrompt.Render(m.Prompt)
	avail := w - runewidth.StringWidth(m.Prompt)
	if avail <= 1 {
		return prompt
	}
	if len(m.value) == 0 {
		if !focused {
			return prompt + s.InputPlaceholder.Render(runewidth.Truncate(m.Placeholder, avail, "…"))
		}
		ph := runewidth.Truncate(m.Placeholder, avail-1, "…")
		cur := " "
		if ph != "" {
			r, size := utf8.DecodeRuneInString(ph)
			cur, ph = string(r), ph[size:]
		}
		return prompt + s.InputCursor.Render(cur) + s.InputPlaceholder.Render(ph)
	}
	// Scroll so the cursor fits: show runes [start, end).
	start := 0
	widthTo := func(a, b int) int {
		n := 0
		for _, r := range m.value[a:b] {
			n += runewidth.RuneWidth(r)
		}
		return n
	}
	for widthTo(start, m.pos)+1 > avail && start < m.pos {
		start++
	}
	end := start
	for end < len(m.value) && widthTo(start, end+1)+boolInt(end >= m.pos || !focused) <= avail {
		end++
	}
	before := string(m.value[start:min(m.pos, end)])
	var b strings.Builder
	b.WriteString(prompt)
	b.WriteString(s.InputText.Render(before))
	if focused {
		if m.pos < len(m.value) {
			b.WriteString(s.InputCursor.Render(string(m.value[m.pos])))
			if m.pos+1 < end {
				b.WriteString(s.InputText.Render(string(m.value[m.pos+1 : end])))
			}
		} else {
			b.WriteString(s.InputCursor.Render(" "))
		}
	} else if m.pos < end {
		b.WriteString(s.InputText.Render(string(m.value[m.pos:end])))
	}
	return b.String()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
