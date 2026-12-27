package views

import (
	"fmt"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/graph"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

func isExposureTarget(tg Target) bool {
	if !tg.Valid {
		return true
	}
	if tg.Pseudo {
		return false
	}
	switch tg.Kind.ID() {
	case resource.Pods.ID(), resource.Deployments.ID(), resource.Services.ID():
		return true
	}
	return false
}

type exposureTab struct {
	env     *Env
	target  Target
	rep     graph.ExposureReport
	synced  bool
	active  bool
	err     error
	scroll  scrollText
	links   []int
	linkRef []resource.Ref
	sel     int
}

func newExposureTab(e *Env) *exposureTab {
	return &exposureTab{env: e, sel: -1}
}

func (t *exposureTab) SetTarget(tg Target, changed, active bool) tea.Cmd {
	t.target = tg
	if changed {
		t.sel = -1
		t.scroll.offset = 0
	}
	t.active = active
	if active { // a hidden tab stays lazy: loading starts informers
		t.load()
	}
	return nil
}

func (t *exposureTab) load() {
	if !t.target.Valid || t.target.Pseudo {
		t.rep, t.synced, t.err = graph.ExposureReport{}, true, nil
		return
	}
	res := t.env.Engine.Exposure(t.target.Ref)
	t.rep, t.synced, t.err = res.Report, res.Synced, res.Err
}

func (t *exposureTab) Activate() tea.Cmd {
	t.active = true
	t.load()
	return nil
}

// Deactivate implements tabDeactivator.
func (t *exposureTab) Deactivate() { t.active = false }

// Update re-reads the cache on each tick while visible: the related objects
// (routes, endpoints, policies) load and change on their own, without any
// change of the target itself.
func (t *exposureTab) Update(msg tea.Msg) tea.Cmd {
	if _, ok := msg.(TickMsg); ok && t.active {
		t.load()
	}
	return nil
}

func (t *exposureTab) HandleKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	km := t.env.Keys
	switch {
	case len(t.links) > 0 && key.Matches(msg, km.Down):
		if t.sel < len(t.links)-1 {
			t.sel++
			t.reveal()
			return true, nil
		}
		t.scroll.Scroll(1)
		return true, nil
	case len(t.links) > 0 && key.Matches(msg, km.Up):
		if t.sel > 0 {
			t.sel--
			t.reveal()
			return true, nil
		}
		t.scroll.Scroll(-1)
		return true, nil
	case key.Matches(msg, km.Enter) && t.sel >= 0 && t.sel < len(t.linkRef):
		return true, followLink(t.env, t.linkRef[t.sel])
	}
	return t.scroll.HandleKey(msg, km), nil
}

func (t *exposureTab) reveal() {
	line := t.links[t.sel]
	if line < t.scroll.offset {
		t.scroll.offset = line
	}
	if h := max(1, t.scroll.height); line >= t.scroll.offset+h {
		t.scroll.offset = line - h + 1
	}
}

func (t *exposureTab) HandleMouse(msg tea.MouseMsg) tea.Cmd {
	if c, ok := msg.(tea.MouseClickMsg); ok {
		line := t.scroll.offset + c.Y
		for i, l := range t.links {
			if l == line {
				if t.sel == i {
					return followLink(t.env, t.linkRef[i])
				}
				t.sel = i
				return nil
			}
		}
	}
	t.scroll.HandleMouse(msg)
	return nil
}

func (t *exposureTab) View(w, h int, focused bool) string {
	if !t.target.Valid {
		return noSelection(t.env, w, h)
	}
	th := t.env.Theme
	s := &th.S
	ascii := th.Icons.Mode == theme.IconsASCII
	var lines []string
	t.links, t.linkRef = t.links[:0], t.linkRef[:0]

	if t.err != nil {
		lines = append(lines, s.Danger.Render(th.Icons.Error+" "+t.err.Error()), "")
	}

	verdict := th.HealthStyle(render.HealthOK).Render("INTERNAL")
	if t.rep.External {
		verdict = th.HealthStyle(render.HealthWarn).Bold(true).Render("EXTERNAL")
	}
	lines = append(lines, verdict+"  "+t.rep.Summary)
	if !t.synced {
		lines = append(lines, s.Faint.Render("loading related network resources…"))
	}

	lines = append(lines, "", s.Accent.Bold(true).Render("Exposure Chain"))
	for _, cl := range graph.FormatExposureChain(t.rep, ascii) {
		lines = append(lines, "  "+cl)
	}

	addLinkLine := func(label, detail string, ref resource.Ref) {
		line := "  " + s.Accent.Underline(true).Render(label)
		if detail != "" {
			line += "  " + s.Muted.Render(detail)
		}
		line += s.Faint.Render(" " + th.Icons.Link)
		t.links = append(t.links, len(lines))
		t.linkRef = append(t.linkRef, ref)
		if focused && t.sel == len(t.links)-1 {
			line = s.Selected.Render(ansiStripPad(line, w))
		}
		lines = append(lines, line)
	}

	if len(t.rep.Chain.Entries) > 0 || len(t.rep.Chain.Services) > 0 || len(t.rep.Chain.Pods) > 0 || len(t.rep.Chain.Nodes) > 0 {
		lines = append(lines, "", s.Accent.Bold(true).Render("Hops"))
		for _, e := range t.rep.Chain.Entries {
			if e.Parent != nil {
				addLinkLine(kindShort(e.Parent.Kind)+"/"+e.Parent.Name, e.Address, *e.Parent)
			}
			if e.Ref != nil {
				detail := e.Label
				if e.TLS {
					detail += " [TLS]"
				}
				addLinkLine(kindShort(e.Ref.Kind)+"/"+e.Ref.Name, detail, *e.Ref)
			}
		}
		for _, n := range t.rep.Chain.Services {
			addLinkLine("svc/"+n.Label, n.Detail, n.Ref)
		}
		for _, n := range t.rep.Chain.Endpoints {
			addLinkLine(kindShort(n.Ref.Kind)+"/"+n.Label, n.Detail, n.Ref)
		}
		for _, n := range t.rep.Chain.Pods {
			addLinkLine("po/"+n.Label, n.Detail, n.Ref)
		}
		for _, n := range t.rep.Chain.Nodes {
			addLinkLine("node/"+n.Label, "", n.Ref)
		}
	}

	lines = append(lines, "", s.Accent.Bold(true).Render("NetworkPolicies"),
		"  "+s.Muted.Render("Ingress: ")+formatNetPolMode(th, t.rep.NetPol.IngressMode, t.rep.NetPol.IngressAllow))
	for _, r := range t.rep.NetPol.IngressAllow {
		lines = append(lines, "    - "+r)
	}
	lines = append(lines, "  "+s.Muted.Render("Egress:  ")+formatNetPolMode(th, t.rep.NetPol.EgressMode, t.rep.NetPol.EgressAllow))
	for _, r := range t.rep.NetPol.EgressAllow {
		lines = append(lines, "    - "+r)
	}
	for _, ref := range t.rep.NetPol.MatchingPolicies {
		addLinkLine("netpol/"+ref.Name, "", ref)
	}

	t.scroll.SetLines(lines, true)
	return t.scroll.View(th, w, h)
}

func formatNetPolMode(th *theme.Theme, mode string, allow []string) string {
	warn, ok := th.HealthStyle(render.HealthWarn), th.HealthStyle(render.HealthOK)
	switch mode {
	case graph.NetPolOpen:
		if len(allow) > 0 {
			return warn.Render("open (a policy allows everything)")
		}
		return warn.Render("open (no NetworkPolicy restricts it)")
	case graph.NetPolCluster:
		return warn.Render("open to the whole cluster")
	case graph.NetPolDenyAll, graph.NetPolRestricted:
		return ok.Render(mode)
	case "":
		return th.S.Muted.Render("unknown")
	}
	return mode
}

func (t *exposureTab) Status() string {
	if len(t.links) == 0 {
		return ""
	}
	return fmt.Sprintf("%d hops", len(t.links))
}
func (t *exposureTab) KeyHelp() []key.Binding {
	if len(t.links) > 0 {
		return []key.Binding{key.NewBinding(key.WithKeys("enter"), key.WithHelp(t.env.Keys.Label("enter"), "open hop")), t.env.Keys.Down}
	}
	return []key.Binding{t.env.Keys.Down, t.env.Keys.Up}
}
func (t *exposureTab) Busy() bool { return false }
func (t *exposureTab) Close()     {}
