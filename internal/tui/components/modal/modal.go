// Package modal holds the dialogs of the write path (§5.5, §7.5): the
// confirmation of an action.Plan (yes/no, or retype the resource name on a
// protected context), the "blocked by guard rails" notice, and the prompt for
// action parameters. Dialogs never run anything: they return messages the
// root model turns into engine calls.
package modal

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// Modal is a dialog drawn over the UI.
type Modal interface {
	// Update handles a message; closed is true when the dialog is done.
	Update(msg tea.Msg) (cmd tea.Cmd, closed bool)
	// View renders the dialog box within maxW×maxH.
	View(maxW, maxH int) string
}

// CancelledMsg is sent when the user dismisses a dialog.
type CancelledMsg struct{}

func cancel() tea.Msg { return CancelledMsg{} }

// frame draws a dialog box: a titled border in the given style, a surface
// background and one column of padding.
func frame(th *theme.Theme, title string, border lipgloss.Style, lines []string, w int) string {
	s := &th.S
	box := th.Icons.Box
	inner := w - 4
	bs := border.Inherit(s.Surface)
	var b strings.Builder
	t := " " + textutil.Truncate(title, inner-2, th.Icons.Ellipsis) + " "
	fill := max(0, w-2-1-textutil.Width(t))
	b.WriteString(bs.Render(box.TL + box.H))
	b.WriteString(s.SurfaceTitle.Render(t))
	b.WriteString(bs.Render(strings.Repeat(box.H, fill) + box.TR))
	sp := s.Surface.Render(" ")
	for _, l := range lines {
		b.WriteByte('\n')
		b.WriteString(bs.Render(box.V))
		b.WriteString(sp)
		b.WriteString(padSurface(th, l, inner))
		b.WriteString(sp)
		b.WriteString(bs.Render(box.V))
	}
	b.WriteByte('\n')
	b.WriteString(bs.Render(box.BL + strings.Repeat(box.H, w-2) + box.BR))
	return b.String()
}

// padSurface pads a styled line to w cells on the surface background.
func padSurface(th *theme.Theme, l string, w int) string {
	l = textutil.TruncateStyled(l, w, th.Icons.Ellipsis)
	if gap := w - textutil.StyledWidth(l); gap > 0 {
		l += th.S.Surface.Render(strings.Repeat(" ", gap))
	}
	return l
}

// on renders text with a style over the dialog surface.
func on(th *theme.Theme, st lipgloss.Style, text string) string {
	return st.Inherit(th.S.Surface).Render(text)
}

// wrap wraps plain text and renders each line with a style on the surface.
func wrap(th *theme.Theme, st lipgloss.Style, text string, w int) []string {
	var out []string
	for _, l := range textutil.Wrap(text, w) {
		out = append(out, on(th, st, l))
	}
	return out
}

// keyHints renders "y confirm · esc cancel" style hints.
func keyHints(th *theme.Theme, pairs ...string) string {
	var parts []string
	for i := 0; i+1 < len(pairs); i += 2 {
		parts = append(parts, on(th, th.S.HelpKey, pairs[i])+on(th, th.S.SurfaceMuted, " "+pairs[i+1]))
	}
	return strings.Join(parts, on(th, th.S.SurfaceMuted, "  "+th.Icons.Dot+"  "))
}
