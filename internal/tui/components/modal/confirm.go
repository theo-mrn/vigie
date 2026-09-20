package modal

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/tui/components/input"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// ConfirmedMsg is sent when the user confirms a plan.
type ConfirmedMsg struct{ Plan action.Plan }

// Confirm asks the user to confirm a plan according to its ConfirmMode, or
// explains why guard rails block it (Plan.Blocked): a blocked plan can only
// be dismissed.
type Confirm struct {
	th      *theme.Theme
	plan    action.Plan
	context string
	input   input.Model
	focusOK bool // which button has focus (YesNo)
	diffOff int
	diffH   int
	err     string

	// Set for a write requested by a plugin (ForPlugin): the answer goes
	// back to the engine instead of executing the plan.
	asker    contrib.Source
	answer   func(ok bool) tea.Msg
	deadline time.Time
	now      func() time.Time
}

// NewConfirm builds the dialog for a plan prepared on the given context.
func NewConfirm(th *theme.Theme, p action.Plan, context string) *Confirm {
	c := &Confirm{th: th, plan: p, context: context, focusOK: !p.Action.Destructive}
	c.input = input.New(th, "› ", "")
	c.input.Surface = &th.S.Surface
	return c
}

// ForPlugin turns the dialog into the confirmation of a write a plugin
// asked for (UIEvent with a Plan): same rules and preview as built-in
// writes, but the answer is answer(ok) rather than ConfirmedMsg, and a
// countdown shows when it is cancelled automatically (zero deadline: none).
func (c *Confirm) ForPlugin(src contrib.Source, deadline time.Time, now func() time.Time, answer func(ok bool) tea.Msg) *Confirm {
	c.asker, c.deadline, c.now, c.answer = src, deadline, now, answer
	if c.plan.Action.Source.IsBuiltin() {
		c.plan.Action.Source = src
	}
	return c
}

// Plan returns the plan being confirmed.
func (c *Confirm) Plan() action.Plan { return c.plan }

// Blocked reports whether the dialog only explains a refusal.
func (c *Confirm) Blocked() bool { return c.plan.Blocked != "" }

func (c *Confirm) diffLines() []string {
	d := strings.TrimRight(c.plan.Preview.Diff, "\n")
	if d == "" {
		return nil
	}
	return strings.Split(d, "\n")
}

func (c *Confirm) scroll(n int) {
	total := len(c.diffLines())
	c.diffOff = max(0, min(c.diffOff+n, total-c.diffH))
}

// Update implements Modal.
func (c *Confirm) Update(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case tea.MouseWheelMsg:
		switch msg.Button {
		case tea.MouseWheelDown:
			c.scroll(3)
		case tea.MouseWheelUp:
			c.scroll(-3)
		}
		return nil, false
	case tea.PasteMsg:
		if c.plan.Confirm == action.ConfirmTypeName && !c.Blocked() {
			c.input.Update(msg)
		}
		return nil, false
	case tea.KeyPressMsg:
		k := msg.String()
		switch k {
		case "esc", "ctrl+c":
			return c.cancelled(), true
		case "down", "ctrl+n":
			c.scroll(1)
			return nil, false
		case "up", "ctrl+p":
			c.scroll(-1)
			return nil, false
		case "pgdown", "ctrl+d":
			c.scroll(max(1, c.diffH-1))
			return nil, false
		case "pgup", "ctrl+u":
			c.scroll(-max(1, c.diffH-1))
			return nil, false
		}
		if c.Blocked() {
			if k == "enter" || k == "q" {
				return c.cancelled(), true
			}
			return nil, false
		}
		if c.plan.Confirm == action.ConfirmTypeName {
			if k == "enter" {
				if c.input.Value() == c.plan.ConfirmText {
					return c.confirmed(), true
				}
				c.err = "Text does not match — type it exactly."
				return nil, false
			}
			if c.input.Update(msg) {
				c.err = ""
			}
			return nil, false
		}
		switch k {
		case "y", "Y":
			return c.confirmed(), true
		case "n", "N", "q":
			return c.cancelled(), true
		case "left", "right", "tab", "shift+tab", "h", "l":
			c.focusOK = !c.focusOK
		case "j":
			c.scroll(1)
		case "k":
			c.scroll(-1)
		case "enter", "space":
			if c.focusOK {
				return c.confirmed(), true
			}
			return c.cancelled(), true
		}
	}
	return nil, false
}

func (c *Confirm) confirmed() tea.Cmd {
	if c.answer != nil {
		answer := c.answer
		return func() tea.Msg { return answer(true) }
	}
	p := c.plan
	return func() tea.Msg { return ConfirmedMsg{Plan: p} }
}

func (c *Confirm) cancelled() tea.Cmd {
	if c.answer != nil {
		answer := c.answer
		return func() tea.Msg { return answer(false) }
	}
	return cancel
}

// View implements Modal.
func (c *Confirm) View(maxW, maxH int) string {
	th := c.th
	s := &th.S
	w := min(78, maxW-4)
	inner := w - 4
	danger := c.plan.Action.Destructive || c.Blocked() || c.plan.Confirm == action.ConfirmTypeName
	border := s.BorderFocus
	if danger {
		border = s.Danger
	}
	title := c.plan.Action.Title
	if n := len(c.plan.Target.Refs); n > 1 {
		title = fmt.Sprintf("%s · %d objects", title, n)
	}
	if c.Blocked() {
		title += " — blocked"
	}

	var lines []string
	blank := ""
	if c.answer != nil {
		lines = append(lines, on(th, s.SurfaceMuted, th.Origin(c.asker)+" asks to make this change"), blank)
	}
	if c.Blocked() {
		lines = append(lines, on(th, s.DangerBold, th.Icons.Error+" Not allowed"))
		lines = append(lines, wrap(th, s.Danger, c.plan.Blocked, inner)...)
		lines = append(lines, blank)
	} else if c.plan.Confirm == action.ConfirmTypeName {
		lines = append(lines, on(th, s.DangerBold, th.Icons.Prod+" Protected context "+c.context), blank)
	}
	lines = append(lines, wrap(th, s.Base, c.plan.Preview.Summary, inner)...)
	var meta []string
	if badge := th.Origin(c.plan.Action.Source); badge != "" {
		meta = append(meta, on(th, s.Badge, "from "+badge))
	}
	if c.plan.Action.Audit || c.plan.Action.Writes {
		meta = append(meta, on(th, s.SurfaceMuted, th.Icons.Shield+" audited · recorded in the audit log"))
	}
	if len(meta) > 0 {
		lines = append(lines, strings.Join(meta, on(th, s.SurfaceMuted, "  ")))
	}

	// Fixed part below the diff: input or buttons, hints.
	var footer []string
	switch {
	case c.Blocked():
		footer = append(footer, blank, keyHints(th, "esc", "close")+c.countdown())
	case c.plan.Confirm == action.ConfirmTypeName:
		footer = append(footer, blank, on(th, s.Base, "Type ")+on(th, s.Bold, c.plan.ConfirmText)+on(th, s.Base, " to confirm:"),
			c.inputLine(inner))
		if c.err != "" {
			footer = append(footer, on(th, s.Danger, c.err))
		}
		footer = append(footer, blank, keyHints(th, "⏎", "confirm", "esc", "cancel")+c.countdown())
	default:
		footer = append(footer, blank, c.buttons(), blank, keyHints(th, "y", "confirm", "n", "cancel", "⇆", "focus")+c.countdown())
	}

	if diff := c.diffLines(); len(diff) > 0 {
		lines = append(lines, blank)
		avail := maxH - 2 - len(lines) - len(footer) - 2
		c.diffH = max(3, min(len(diff), avail))
		c.diffOff = max(0, min(c.diffOff, len(diff)-c.diffH))
		label := "Diff"
		if len(diff) > c.diffH {
			label = fmt.Sprintf("Diff · lines %d–%d of %d · ↑↓ scroll", c.diffOff+1, c.diffOff+c.diffH, len(diff))
		}
		lines = append(lines, on(th, s.SurfaceMuted, label))
		for _, l := range diff[c.diffOff : c.diffOff+c.diffH] {
			lines = append(lines, c.diffLine(l))
		}
	}
	lines = append(lines, footer...)
	return frame(th, title, border, lines, w)
}

// countdown is the "auto-cancels in 4:59" hint of a plugin request.
func (c *Confirm) countdown() string {
	return countdown(c.th, c.deadline, c.now)
}

func (c *Confirm) diffLine(l string) string {
	s := &c.th.S
	var st lipgloss.Style
	switch {
	case strings.HasPrefix(l, "+++"), strings.HasPrefix(l, "---"):
		st = s.Bold
	case strings.HasPrefix(l, "+"):
		st = s.DiffAdd
	case strings.HasPrefix(l, "-"):
		st = s.DiffDel
	case strings.HasPrefix(l, "@@"):
		st = s.DiffHunk
	default:
		st = s.Muted
	}
	return on(c.th, st, l)
}

func (c *Confirm) inputLine(w int) string {
	return c.th.S.Surface.Render("") + c.input.View(w, true)
}

func (c *Confirm) buttons() string {
	s := &c.th.S
	btn := func(label string, focused, danger bool) string {
		st := s.SurfaceMuted
		if focused {
			st = lipgloss.NewStyle().Background(c.th.Accent).Foreground(c.th.Surface).Bold(true)
			if danger {
				st = lipgloss.NewStyle().Background(c.th.ProdBg).Foreground(lipgloss.Color("#FFFFFF")).Bold(true)
			}
			if c.th.LowColor() {
				st = lipgloss.NewStyle().Reverse(true).Bold(true)
			}
			return st.Render("[ " + label + " ]")
		}
		return on(c.th, st, "  "+label+"  ")
	}
	return btn("Cancel", !c.focusOK, false) + on(c.th, s.Base, "   ") + btn(c.plan.Action.Title, c.focusOK, c.plan.Action.Destructive)
}
