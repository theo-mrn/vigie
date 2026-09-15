// Package helpbar renders the contextual help line at the bottom of the
// screen (5–7 bindings relevant to the focused view and selection) and the
// full help overlay opened with "?".
package helpbar

import (
	"strings"

	"charm.land/bubbles/v2/key"

	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/keys"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// Bar renders bindings on one line of width w; items that do not fit are
// dropped from the end. Disabled bindings and duplicates are skipped.
func Bar(th *theme.Theme, bindings []key.Binding, w int) string {
	s := &th.S
	sep := s.HelpSep.Render("  ")
	var b strings.Builder
	used := 1
	b.WriteString(" ")
	seen := map[string]bool{}
	n := 0
	for _, kb := range bindings {
		h := kb.Help()
		if !kb.Enabled() || h.Key == "" || seen[h.Key+h.Desc] {
			continue
		}
		seen[h.Key+h.Desc] = true
		item := s.HelpKey.Render(h.Key) + " " + s.HelpDesc.Render(h.Desc)
		iw := textutil.Width(h.Key) + 1 + textutil.Width(h.Desc)
		if th.Flat { // the key on a small cap: " ⏎ " open
			item = s.KeyCap.Render(" "+h.Key+" ") + " " + s.HelpDesc.Render(h.Desc)
			iw += 2
		}
		extra := 0
		if n > 0 {
			extra = 2
		}
		if used+extra+iw > w {
			break
		}
		if n > 0 {
			b.WriteString(sep)
		}
		b.WriteString(item)
		used += extra + iw
		n++
	}
	return textutil.PadStyled(b.String(), w)
}

// Overlay renders the full help: keymap groups in columns, then the actions
// applicable to the current view. It fits in w×h.
func Overlay(th *theme.Theme, groups []keys.Group, actions []key.Binding, w, h int) string {
	s := &th.S
	if len(actions) > 0 {
		groups = append(groups, keys.Group{Title: "Actions on selection", Bindings: actions})
	}
	colW := 0
	keyW := 0
	for _, g := range groups {
		for _, b := range g.Bindings {
			hp := b.Help()
			keyW = max(keyW, textutil.Width(hp.Key))
			colW = max(colW, textutil.Width(hp.Key)+2+textutil.Width(hp.Desc))
		}
		colW = max(colW, textutil.Width(g.Title))
	}
	colW = max(colW, keyW+14) + 4
	inner := min(w-6, 120)
	perRow := max(1, inner/colW)

	var rows []string
	for i := 0; i < len(groups); i += perRow {
		end := min(len(groups), i+perRow)
		cols := make([][]string, 0, end-i)
		height := 0
		for _, g := range groups[i:end] {
			lines := []string{s.Accent.Bold(true).Render(textutil.Pad(g.Title, colW, false, th.Icons.Ellipsis))}
			for _, b := range g.Bindings {
				hp := b.Help()
				if !b.Enabled() || hp.Key == "" {
					continue
				}
				line := s.HelpKey.Render(textutil.Pad(hp.Key, keyW, false, "")) + "  " +
					s.Base.Render(textutil.Pad(hp.Desc, colW-keyW-2, false, th.Icons.Ellipsis))
				lines = append(lines, line)
			}
			height = max(height, len(lines))
			cols = append(cols, lines)
		}
		for r := 0; r < height; r++ {
			var line strings.Builder
			for _, c := range cols {
				if r < len(c) {
					line.WriteString(textutil.PadStyled(c[r], colW))
				} else {
					line.WriteString(strings.Repeat(" ", colW))
				}
			}
			rows = append(rows, line.String())
		}
		rows = append(rows, "")
	}
	rows = append(rows, s.Muted.Render("Every command is also in the palette (ctrl+k). Press esc or ? to close."))
	if len(rows) > h-2 {
		rows = rows[:max(0, h-2)]
	}
	return strings.Join(rows, "\n")
}
