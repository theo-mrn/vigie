package modal

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// Output shows the text of an action.Result.Output (drain report, output
// of a T1 command) in a scrollable dialog; failed actions keep their
// output, with the error on top.
type Output struct {
	th     *theme.Theme
	title  string
	err    string
	lines  []string
	off    int
	height int
}

// NewOutput builds the dialog. err is "" when the action succeeded.
func NewOutput(th *theme.Theme, title, text, err string) *Output {
	text = strings.ReplaceAll(strings.TrimRight(text, "\n"), "\t", "    ")
	return &Output{th: th, title: title, err: err, lines: strings.Split(text, "\n")}
}

// Lines returns the output lines (tests).
func (o *Output) Lines() []string { return o.lines }

func (o *Output) scroll(n int) {
	o.off = max(0, min(o.off+n, len(o.lines)-max(1, o.height)))
}

// Update implements Modal.
func (o *Output) Update(msg tea.Msg) (tea.Cmd, bool) {
	switch m := msg.(type) {
	case tea.KeyPressMsg:
		h := max(1, o.height)
		switch m.String() {
		case "esc", "q", "enter", "ctrl+c":
			return nil, true
		case "j", "down":
			o.scroll(1)
		case "k", "up":
			o.scroll(-1)
		case "ctrl+d", "pgdown", "space":
			o.scroll(h / 2)
		case "ctrl+u", "pgup":
			o.scroll(-h / 2)
		case "g", "home":
			o.off = 0
		case "G", "end":
			o.off = max(0, len(o.lines)-h)
		case "c", "y":
			return tea.SetClipboard(strings.Join(o.lines, "\n") + "\n"), false
		}
	case tea.MouseWheelMsg:
		switch m.Button {
		case tea.MouseWheelDown:
			o.scroll(3)
		case tea.MouseWheelUp:
			o.scroll(-3)
		}
	}
	return nil, false
}

// View implements Modal.
func (o *Output) View(maxW, maxH int) string {
	th := o.th
	s := &th.S
	w := min(100, maxW-4)
	inner := w - 4
	var lines []string
	if o.err != "" {
		lines = append(lines, wrap(th, s.Danger, th.Icons.Error+" "+o.err, inner)...)
		lines = append(lines, "")
	}
	footer := []string{""}
	pos := ""
	o.height = max(3, min(len(o.lines), maxH-2-len(lines)-3))
	o.scroll(0)
	if len(o.lines) > o.height {
		pos = fmt.Sprintf("lines %d–%d of %d", o.off+1, min(len(o.lines), o.off+o.height), len(o.lines))
	}
	hints := keyHints(th, "↑↓", "scroll", "c", "copy", "esc", "close")
	if pos != "" {
		hints += on(th, s.SurfaceMuted, "  "+th.Icons.Dot+"  "+pos)
	}
	footer = append(footer, hints)
	end := min(len(o.lines), o.off+o.height)
	for _, l := range o.lines[o.off:end] {
		lines = append(lines, on(th, s.Code, textutil.Truncate(l, inner, th.Icons.Ellipsis)))
	}
	for i := end - o.off; i < o.height; i++ {
		lines = append(lines, "")
	}
	lines = append(lines, footer...)
	border := s.BorderFocus
	if o.err != "" {
		border = s.Danger
	}
	return frame(th, o.title, border, lines, w)
}
