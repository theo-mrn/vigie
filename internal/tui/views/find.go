package views

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/tui/components/input"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
)

const findResultLimit = 200

// FindView searches already-cached objects across kinds without API calls.
type FindView struct {
	id     int
	env    *Env
	input  input.Model
	allNS  bool
	res    engine.SearchResult
	sel    int
	off    int
	lastQ  string
	lastNS bool
}

// NewFindView constructs a global cross-resource search view.
func NewFindView(env *Env) *FindView {
	in := input.New(env.Theme, "find: ", "Search cached resources (img:, ip:, key:, l:, ann:)…")
	v := &FindView{
		id:    env.NewID(),
		env:   env,
		input: in,
		allNS: env.Namespace == engine.AllNamespaces,
	}
	v.runSearch()
	return v
}

func (v *FindView) ID() int              { return v.id }
func (v *FindView) Title() string        { return "Find" }
func (v *FindView) Capturing() bool      { return true }
func (v *FindView) Busy() bool           { return false }
func (v *FindView) Selection() Selection { return Selection{} }
func (v *FindView) Close()               {}

func (v *FindView) Init() tea.Cmd { return nil }

func (v *FindView) nsScope() string {
	if v.allNS {
		return engine.AllNamespaces
	}
	return v.env.Namespace
}

func (v *FindView) runSearch() {
	q := v.input.Value()
	v.lastQ = q
	v.lastNS = v.allNS
	v.res = v.env.Engine.Search(q, v.nsScope(), findResultLimit)
	if v.sel >= len(v.res.Hits) {
		v.sel = max(0, len(v.res.Hits)-1)
	}
	if v.sel < v.off {
		v.off = v.sel
	}
}

func (v *FindView) Update(msg tea.Msg) (View, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch msg.String() {
		case "esc":
			return v, msgs.Cmd(msgs.Pop{})
		case "ctrl+a":
			v.allNS = !v.allNS
			v.runSearch()
			return v, nil
		case "down", "ctrl+n":
			if v.sel < len(v.res.Hits)-1 {
				v.sel++
			}
			return v, nil
		case "up", "ctrl+p":
			if v.sel > 0 {
				v.sel--
			}
			return v, nil
		case "enter":
			if v.sel >= 0 && v.sel < len(v.res.Hits) {
				hit := v.res.Hits[v.sel]
				return v, openObject(v.env, hit.Ref, "")
			}
			return v, nil
		}
		if v.input.Update(msg) || v.input.Value() != v.lastQ || v.allNS != v.lastNS {
			v.runSearch()
		}
		return v, nil
	case tea.PasteMsg:
		if v.input.Update(msg) {
			v.runSearch()
		}
		return v, nil
	case TickMsg:
		if strings.TrimSpace(v.input.Value()) != "" {
			v.runSearch()
		}
		return v, nil
	}
	return v, nil
}

func (v *FindView) View(w, h int) string {
	th := v.env.Theme
	if w <= 0 || h <= 0 {
		return ""
	}
	scope := v.env.Namespace
	if v.allNS || scope == "" {
		scope = "all namespaces"
	}
	header := fmt.Sprintf(" Find  ·  %s  ·  %d cached kind(s)", scope, v.res.CachedKinds)
	if strings.TrimSpace(v.input.Value()) != "" {
		header += fmt.Sprintf("  ·  %d hit(s)", len(v.res.Hits))
		if v.res.Truncated {
			header += " (truncated)"
		}
	}
	lines := []string{
		th.S.PanelTitleFocus.Width(w).Render(textutil.Truncate(header, w, th.Icons.Ellipsis)),
		v.input.View(w, true),
	}
	bodyH := max(1, h-3)
	if strings.TrimSpace(v.input.Value()) == "" {
		lines = append(lines, th.S.Muted.Render(" Type to search cached objects. Prefixes: img:  ip:  key:  l:  ann:"))
		return strings.Join(lines, "\n")
	}
	if len(v.res.Hits) == 0 {
		lines = append(lines, th.S.Muted.Render(" No matches in cached resources."))
		return strings.Join(lines, "\n")
	}

	kindW, matchW := 10, 10
	nsW := 0
	if v.allNS {
		nsW = 14
	}
	nameW := max(14, (w-kindW-nsW-matchW-6)/2)
	valW := max(10, w-kindW-nsW-nameW-matchW-6)

	var colHdr string
	if v.allNS {
		colHdr = fmt.Sprintf("  %-*s %-*s %-*s %-*s %s", kindW, "KIND", nsW, "NAMESPACE", nameW, "NAME", matchW, "MATCH", "VALUE")
	} else {
		colHdr = fmt.Sprintf("  %-*s %-*s %-*s %s", kindW, "KIND", nameW, "NAME", matchW, "MATCH", "VALUE")
	}
	lines = append(lines, th.S.Muted.Render(textutil.Truncate(colHdr, w, th.Icons.Ellipsis)))

	if v.sel < v.off {
		v.off = v.sel
	}
	if v.sel >= v.off+bodyH {
		v.off = v.sel - bodyH + 1
	}
	end := min(len(v.res.Hits), v.off+bodyH)
	for i := v.off; i < end; i++ {
		hit := v.res.Hits[i]
		mark := "  "
		if i == v.sel {
			mark = "› "
		}
		var row string
		if v.allNS {
			row = fmt.Sprintf("%s%-*s %-*s %-*s %-*s %s",
				mark,
				kindW, textutil.Truncate(kindShort(hit.Ref.Kind), kindW, th.Icons.Ellipsis),
				nsW, textutil.Truncate(hit.Ref.Namespace, nsW, th.Icons.Ellipsis),
				nameW, textutil.Truncate(hit.Ref.Name, nameW, th.Icons.Ellipsis),
				matchW, textutil.Truncate(hit.MatchIn, matchW, th.Icons.Ellipsis),
				textutil.Truncate(hit.Snippet, valW, th.Icons.Ellipsis),
			)
		} else {
			row = fmt.Sprintf("%s%-*s %-*s %-*s %s",
				mark,
				kindW, textutil.Truncate(kindShort(hit.Ref.Kind), kindW, th.Icons.Ellipsis),
				nameW, textutil.Truncate(hit.Ref.Name, nameW, th.Icons.Ellipsis),
				matchW, textutil.Truncate(hit.MatchIn, matchW, th.Icons.Ellipsis),
				textutil.Truncate(hit.Snippet, valW, th.Icons.Ellipsis),
			)
		}
		row = textutil.Truncate(row, w, th.Icons.Ellipsis)
		if i == v.sel {
			row = th.S.Selected.Bold(true).Width(w).Render(row)
		} else if hit.Health != render.HealthUnknown {
			row = lipgloss.NewStyle().Width(w).Render(row)
		}
		lines = append(lines, row)
	}
	return strings.Join(lines, "\n")
}

func (v *FindView) KeyHelp() []key.Binding {
	return []key.Binding{
		key.NewBinding(key.WithKeys("enter"), key.WithHelp("⏎", "open")),
		key.NewBinding(key.WithKeys("ctrl+a"), key.WithHelp("^A", "all/ns")),
		key.NewBinding(key.WithKeys("up", "down"), key.WithHelp("↑↓", "move")),
		key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back")),
	}
}
