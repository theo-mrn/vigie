package views

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
)

func isUsedByTarget(tg Target) bool {
	if !tg.Valid || tg.Pseudo {
		return false
	}
	switch tg.Kind.ID() {
	case resource.Secrets.ID(),
		resource.ConfigMaps.ID(),
		resource.ServiceAccounts.ID(),
		resource.PersistentVolumeClaims.ID(),
		resource.Services.ID(),
		resource.Roles.ID(),
		resource.ClusterRoles.ID():
		return true
	default:
		return false
	}
}

type usedByTab struct {
	env    *Env
	target Target
	res    engine.UsedByResult
	lastRV string
	sel    int
	off    int
}

func newUsedByTab(e *Env) *usedByTab { return &usedByTab{env: e} }

func (t *usedByTab) SetTarget(tg Target, changed, active bool) tea.Cmd {
	t.target = tg
	if changed {
		t.sel = 0
		t.off = 0
		t.lastRV = ""
	}
	if active || changed {
		t.load()
	}
	return nil
}

func (t *usedByTab) Activate() tea.Cmd {
	t.load()
	return nil
}

func (t *usedByTab) load() {
	if !t.target.Valid || t.target.Pseudo {
		t.res = engine.UsedByResult{Synced: true}
		return
	}
	t.res = t.env.Engine.UsedBy(t.target.Ref)
	t.lastRV = t.target.Row.ResourceVersion
	if t.sel >= len(t.res.References) {
		t.sel = max(0, len(t.res.References)-1)
	}
}

func (t *usedByTab) Update(msg tea.Msg) tea.Cmd {
	if _, ok := msg.(TickMsg); ok {
		if !t.res.Synced || t.target.Row.ResourceVersion != t.lastRV {
			t.load()
		}
	}
	return nil
}

func (t *usedByTab) ClaimsKey(msg tea.KeyPressMsg) bool {
	km := t.env.Keys
	return key.Matches(msg, km.Up, km.Down, km.Top, km.Bottom, km.Enter)
}

func (t *usedByTab) HandleKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	km := t.env.Keys
	n := len(t.res.References)
	switch {
	case key.Matches(msg, km.Up):
		if t.sel > 0 {
			t.sel--
		}
		return true, nil
	case key.Matches(msg, km.Down):
		if t.sel < n-1 {
			t.sel++
		}
		return true, nil
	case key.Matches(msg, km.Top):
		t.sel = 0
		return true, nil
	case key.Matches(msg, km.Bottom):
		t.sel = max(0, n-1)
		return true, nil
	case key.Matches(msg, km.Enter):
		if t.sel >= 0 && t.sel < n {
			return true, openObject(t.env, t.res.References[t.sel].Ref, "")
		}
		return true, nil
	}
	return false, nil
}

func (t *usedByTab) HandleMouse(tea.MouseMsg) tea.Cmd { return nil }

func (t *usedByTab) View(w, h int, focused bool) string {
	th := t.env.Theme
	if w <= 0 || h <= 0 {
		return ""
	}
	if t.res.Err != nil {
		return th.S.Danger.Render(textutil.Truncate("Error: "+t.res.Err.Error(), w, th.Icons.Ellipsis))
	}
	if !t.res.Synced {
		return th.S.Muted.Render("Loading reverse references…")
	}
	if len(t.res.References) == 0 {
		msg := "No cached consumers reference this resource."
		if t.res.Forbidden {
			msg += " (some kinds forbidden)"
		}
		return th.S.Muted.Render(textutil.Truncate(msg, w, th.Icons.Ellipsis))
	}
	var lines []string
	kindW, relW := 10, 15
	detailW := max(10, w/4)
	nameW := max(10, w-kindW-relW-detailW-4)
	hdr := fmt.Sprintf("  %-*s %-*s %-*s %s", kindW, "KIND", nameW, "NAME", relW, "RELATION", "DETAIL")
	lines = append(lines, th.S.Muted.Render(textutil.Truncate(hdr, w, th.Icons.Ellipsis)))

	bodyH := max(1, h-1)
	if t.sel < t.off {
		t.off = t.sel
	}
	if t.sel >= t.off+bodyH {
		t.off = t.sel - bodyH + 1
	}
	end := min(len(t.res.References), t.off+bodyH)
	for i := t.off; i < end; i++ {
		r := t.res.References[i]
		name := r.Ref.Name
		if r.Ref.Namespace != "" && r.Ref.Namespace != t.target.Ref.Namespace {
			name = r.Ref.Namespace + "/" + r.Ref.Name
		}
		mark := "  "
		if i == t.sel {
			mark = "› "
		}
		row := fmt.Sprintf("%s%-*s %-*s %-*s %s",
			mark,
			kindW, textutil.Truncate(kindShort(r.Ref.Kind), kindW, th.Icons.Ellipsis),
			nameW, textutil.Truncate(name, nameW, th.Icons.Ellipsis),
			relW, textutil.Truncate(r.Relation, relW, th.Icons.Ellipsis),
			r.Detail,
		)
		row = textutil.Truncate(row, w, th.Icons.Ellipsis)
		if i == t.sel {
			st := th.S.SelectedDim
			if focused {
				st = th.S.Selected.Bold(true)
			}
			row = st.Width(w).Render(row)
		}
		lines = append(lines, row)
	}
	return lipgloss.NewStyle().Width(w).Render(strings.Join(lines, "\n"))
}

func (t *usedByTab) Status() string {
	if !t.res.Synced {
		return "loading…"
	}
	n := len(t.res.References)
	if n == 1 {
		return "1 reference"
	}
	return fmt.Sprintf("%d references", n)
}

func (t *usedByTab) KeyHelp() []key.Binding {
	km := t.env.Keys
	return []key.Binding{
		key.NewBinding(key.WithKeys("enter"), key.WithHelp("⏎", "open")),
		km.Up, km.Down,
	}
}

func (t *usedByTab) Busy() bool { return !t.res.Synced }
func (t *usedByTab) Close()     {}
