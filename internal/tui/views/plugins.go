package views

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/tui/components/modal"
	"github.com/theo-mrn/vigie/internal/tui/components/panel"
	"github.com/theo-mrn/vigie/internal/tui/components/table"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
)

// ViewPlugins is the ID of the Plugins view (palette "Plugins", ":plugins").
const ViewPlugins = "plugins"

// PluginLogLines is the number of stderr lines shown for a plugin.
const PluginLogLines = 12

// pluginOpMsg reports an enable/disable done in a command.
type pluginOpMsg struct {
	view    int
	name    string
	enabled bool
	err     error
}

// PluginsView manages installed plugins (§9.9): their state, signature,
// permissions by risk, contributions, crashes and recent stderr. e
// enables or disables the selected plugin, g opens its consent screen.
type PluginsView struct {
	env   *Env
	id    int
	table table.Model
	infos []engine.PluginInfo
	logs  []string
	focus int
	// detail is the scrollable panel of the selected plugin.
	detail scrollText
	shown  string // plugin shown in the detail (scroll resets on change)
	busy   string // plugin with an operation in flight
	tableR rect
}

// NewPluginsView returns the Plugins view.
func NewPluginsView(env *Env) *PluginsView {
	v := &PluginsView{env: env, id: env.NewID()}
	v.table = table.New(env.Theme, env.Now)
	v.table.SetEmptyText("No plugin installed · see `vigie plugin install`")
	return v
}

// ID implements View.
func (v *PluginsView) ID() int { return v.id }

// Title implements View.
func (v *PluginsView) Title() string { return "Plugins" }

// Capturing implements View.
func (v *PluginsView) Capturing() bool { return false }

// Busy implements View.
func (v *PluginsView) Busy() bool { return v.busy != "" }

// Selection implements View: plugins are not cluster objects.
func (v *PluginsView) Selection() Selection { return Selection{} }

// Table exposes the table (tests).
func (v *PluginsView) Table() *table.Model { return &v.table }

// Init implements View.
func (v *PluginsView) Init() tea.Cmd { v.reload(); return nil }

// Close implements View.
func (v *PluginsView) Close() {}

// Selected returns the selected plugin.
func (v *PluginsView) Selected() (engine.PluginInfo, bool) {
	r, ok := v.table.Selected()
	if !ok {
		return engine.PluginInfo{}, false
	}
	for _, in := range v.infos {
		if in.Name == r.Name {
			return in, true
		}
	}
	return engine.PluginInfo{}, false
}

// reload re-reads the plugins and the selected one's logs (cache reads).
func (v *PluginsView) reload() {
	v.infos = v.env.Engine.Plugins()
	rows := make([]render.Row, 0, len(v.infos))
	for _, in := range v.infos {
		rows = append(rows, v.row(in))
	}
	v.table.SetData(pluginColumns(), rows)
	v.logs = nil
	if in, ok := v.Selected(); ok {
		v.logs = v.env.Engine.PluginLogs(in.Name, PluginLogLines)
	}
}

func pluginColumns() []render.Column {
	cols := []render.Column{
		col("name", "NAME", 18, 1), col("version", "VERSION", 7, 0), col("state", "STATE", 13, 0),
		col("signed", "SIGNED", 12, 1), col("tier", "TIER", 4, 0), col("perms", "PERMS", 12, 0),
		col("contrib", "CONTRIBUTIONS", 20, 1), col("crashes", "CRASHES", 7, 0),
	}
	cols[7].Align = render.AlignRight
	return cols
}

// PluginStateText is the label and health of a plugin state: the word is
// always written, color is never the only signal.
func PluginStateText(st engine.PluginState) (string, render.Health) {
	switch st {
	case engine.PluginRunning:
		return "Running", render.HealthOK
	case engine.PluginStopped:
		return "Stopped", render.HealthDone
	case engine.PluginDisabled:
		return "Disabled", render.HealthDone
	case engine.PluginCrashed:
		return "Crashed", render.HealthBad
	case engine.PluginNeedsGrant:
		return "Needs grant", render.HealthWarn
	case engine.PluginInvalid:
		return "Invalid", render.HealthBad
	}
	return "Unknown", render.HealthUnknown
}

// signer is "github.com/jane/vigie-argo" for "https://github.com/jane/vigie-argo".
func signer(in engine.PluginInfo) string {
	who := textutil.Clean(in.SignedBy)
	who = strings.TrimPrefix(strings.TrimPrefix(who, "https://"), "http://")
	if who == "" {
		who = "verified"
	}
	return who
}

// highestRisk is the most dangerous risk level among permissions.
func highestRisk(ps []engine.PluginPermission) string {
	for _, r := range modal.Risks {
		for _, p := range ps {
			if p.Risk == r {
				return r
			}
		}
	}
	return ""
}

// contribOrder names contribution kinds in display order (singular, plural).
var contribOrder = []struct{ key, one, many string }{
	{"columns", "column", "columns"}, {"actions", "action", "actions"}, {"commands", "command", "commands"},
	{"detailTabs", "tab", "tabs"}, {"views", "view", "views"}, {"statusSegments", "status", "status"},
	{"rules", "rule", "rules"}, {"findingsProviders", "findings", "findings"},
	{"problemDetectors", "problem detector", "problem detectors"},
}

// ContributionSummary is "1 column · 2 actions" (known kinds first, then
// others in name order).
func ContributionSummary(cs map[string]int, sep string) []string {
	var out []string
	seen := map[string]bool{}
	for _, c := range contribOrder {
		seen[c.key] = true
		n := cs[c.key]
		if n <= 0 {
			continue
		}
		w := c.many
		if n == 1 {
			w = c.one
		}
		out = append(out, strconv.Itoa(n)+sep+w)
	}
	var rest []string
	for k, n := range cs {
		if !seen[k] && n > 0 {
			rest = append(rest, strconv.Itoa(n)+sep+textutil.Clean(k))
		}
	}
	slices.Sort(rest)
	return append(out, rest...)
}

// shortWords abbreviate contribution kinds in the table (the detail panel
// spells them out).
var shortWords = map[string]string{
	"columns": "col", "actions": "act", "commands": "cmd", "detailTabs": "tab",
	"views": "view", "statusSegments": "status", "rules": "rule", "findingsProviders": "find", "problemDetectors": "prob",
}

// shortContributions is "1col 2act 2cmd" for the table.
func shortContributions(cs map[string]int) []string {
	var out, rest []string
	for _, c := range contribOrder {
		if n := cs[c.key]; n > 0 {
			out = append(out, strconv.Itoa(n)+shortWords[c.key])
		}
	}
	for k, n := range cs {
		if _, known := shortWords[k]; !known && n > 0 {
			rest = append(rest, strconv.Itoa(n)+" "+textutil.Clean(k))
		}
	}
	slices.Sort(rest)
	return append(out, rest...)
}

func (v *PluginsView) row(in engine.PluginInfo) render.Row {
	ic := v.env.Theme.Icons
	state, h := PluginStateText(in.State)
	name := render.Cell{Text: textutil.Clean(in.Name), Attr: render.AttrEmphasis}
	if in.Dev {
		name.Text += " (dev)"
	}
	signed := render.Cell{Text: ic.Check + " " + signer(in), Health: render.HealthOK}
	if !in.Signed {
		signed = render.Cell{Text: ic.Error + " unsigned", Health: render.HealthWarn}
	}
	perms := render.Cell{Text: strconv.Itoa(len(in.Permissions)), Attr: render.AttrMuted}
	if r := highestRisk(in.Permissions); r != "" {
		perms.Text += " " + ic.Dot + " " + r
		switch r {
		case "dangerous":
			perms.Health, perms.Attr = render.HealthBad, render.AttrEmphasis
		case "high":
			perms.Health, perms.Attr = render.HealthBad, 0
		case "medium":
			perms.Health, perms.Attr = render.HealthWarn, 0
		}
	}
	crashes := render.Cell{Text: strconv.Itoa(in.Crashes), Attr: render.AttrMuted}
	if in.Crashes > 0 {
		crashes = render.Cell{Text: strconv.Itoa(in.Crashes), Health: render.HealthBad}
	}
	contribs := strings.Join(shortContributions(in.Contributions), " ")
	if contribs == "" {
		contribs = "none"
	}
	return render.Row{
		UID: types.UID("plugin:" + in.Name), Name: in.Name, Health: h,
		Cells: []render.Cell{
			name,
			{Text: textutil.Clean(in.Version), Attr: render.AttrCode},
			{Text: state, Health: h},
			signed,
			{Text: textutil.Clean(in.Tier), Attr: render.AttrMuted},
			perms,
			{Text: contribs},
			crashes,
		},
	}
}

// Update implements View.
func (v *PluginsView) Update(msg tea.Msg) (View, tea.Cmd) {
	switch m := msg.(type) {
	case TickMsg, msgs.PluginsChanged:
		v.reload()
	case pluginOpMsg:
		if m.view != v.id {
			return v, nil
		}
		v.busy = ""
		v.reload()
		if m.err != nil {
			return v, msgs.Cmd(msgs.Toast{Level: 3, Text: textutil.Clean(m.err.Error())})
		}
		text := "Disabled " + m.name + " · its contributions are removed"
		if m.enabled {
			text = "Enabled " + m.name
			if in, ok := v.find(m.name); ok && in.State == engine.PluginNeedsGrant {
				text += " · it needs your approval first (g)"
			}
		}
		return v, tea.Batch(msgs.Cmd(msgs.Toast{Level: 1, Text: text}), msgs.Cmd(msgs.PluginsChanged{}))
	case tea.KeyPressMsg:
		cmd := v.handleKey(m)
		return v, cmd
	case tea.MouseMsg:
		mm := m.Mouse()
		if v.tableR.contains(mm.X, mm.Y) {
			if _, click := m.(tea.MouseClickMsg); click {
				v.focus = focusList
			}
			if v.table.HandleMouse(relMouse(m, v.tableR), mm.Y-v.tableR.y-1) {
				v.selectionChanged()
			}
			return v, nil
		}
		if _, click := m.(tea.MouseClickMsg); click {
			v.focus = focusPanel
		}
		v.detail.HandleMouse(m)
	}
	return v, nil
}

func (v *PluginsView) find(name string) (engine.PluginInfo, bool) {
	for _, in := range v.infos {
		if in.Name == name {
			return in, true
		}
	}
	return engine.PluginInfo{}, false
}

func (v *PluginsView) selectionChanged() {
	if in, ok := v.Selected(); ok {
		v.logs = v.env.Engine.PluginLogs(in.Name, PluginLogLines)
	}
}

func (v *PluginsView) handleKey(msg tea.KeyPressMsg) tea.Cmd {
	km := v.env.Keys
	switch {
	case msg.String() == "e":
		return v.toggle()
	case msg.String() == "g":
		in, ok := v.Selected()
		if !ok {
			return nil
		}
		return msgs.Cmd(msgs.ReviewPlugin{Name: in.Name})
	case msg.String() == "r":
		v.reload()
		return nil
	case key.Matches(msg, km.NextPanel), key.Matches(msg, km.Enter) && v.focus == focusList:
		if v.focus == focusList {
			v.focus = focusPanel
		} else {
			v.focus = focusList
		}
		return nil
	case key.Matches(msg, km.Back):
		if v.focus == focusPanel {
			v.focus = focusList
			return nil
		}
		return msgs.Cmd(msgs.Pop{})
	}
	if v.focus == focusPanel {
		v.detail.HandleKey(msg, km)
		return nil
	}
	if v.table.HandleKey(msg, km) {
		v.selectionChanged()
	}
	return nil
}

// toggle enables or disables the selected plugin, in a command.
func (v *PluginsView) toggle() tea.Cmd {
	in, ok := v.Selected()
	if !ok || v.busy != "" {
		return nil
	}
	enable := in.State == engine.PluginDisabled || in.State == engine.PluginCrashed
	v.busy = in.Name
	eng, id, name := v.env.Engine, v.id, in.Name
	run := func() tea.Msg {
		return pluginOpMsg{view: id, name: name, enabled: enable, err: eng.SetPluginEnabled(name, enable)}
	}
	return tea.Batch(run, msgs.Cmd(msgs.Spin{}))
}

// KeyHelp implements View.
func (v *PluginsView) KeyHelp() []key.Binding {
	out := []key.Binding{}
	if in, ok := v.Selected(); ok {
		toggle := "disable"
		if in.State == engine.PluginDisabled || in.State == engine.PluginCrashed {
			toggle = "enable"
		}
		review := "review permissions"
		if in.State == engine.PluginNeedsGrant {
			review = "review & approve"
		}
		out = append(out,
			key.NewBinding(key.WithKeys("e"), key.WithHelp("e", toggle)),
			key.NewBinding(key.WithKeys("g"), key.WithHelp("g", review)))
	}
	focus := "details"
	if v.focus == focusPanel {
		focus = "list"
	}
	return append(out,
		key.NewBinding(key.WithKeys("tab"), key.WithHelp("tab", focus)),
		key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "refresh")),
		key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back")))
}

// View implements View: the plugins table above the selected plugin.
func (v *PluginsView) View(w, h int) string {
	if w <= 0 || h <= 0 {
		return ""
	}
	th := v.env.Theme
	s := &th.S
	tableH := min(max(5, len(v.infos)+3), max(5, h*2/5))
	if len(v.infos) == 0 {
		tableH = h
	}
	v.tableR = rect{x: 0, y: 0, w: w, h: tableH}

	title := s.PanelTitle.Render("Plugins")
	if v.focus == focusList {
		title = s.PanelTitleFocus.Render("Plugins")
	}
	title += s.Muted.Render(fmt.Sprintf(" (%d)", len(v.infos)))
	right := ""
	if n := v.needGrant(); n > 0 {
		right = th.HealthStyle(render.HealthWarn).Render(fmt.Sprintf("%s %d awaiting approval", th.Icons.Warn, n))
	}
	if v.busy != "" {
		right = s.Muted.Render(v.env.SpinnerFrame() + " " + v.busy + "…")
	}
	iw, ih := panel.Inner(w, tableH)
	v.table.SetSize(iw, ih)
	v.table.SetFocused(v.focus == focusList)
	top := panel.Render(th, panel.Box{
		Width: w, Height: tableH, Title: title, Right: right, Focused: v.focus == focusList, Body: v.table.View(),
	})
	if len(v.infos) == 0 {
		return top
	}
	return top + "\n" + v.detailBox(w, h-tableH)
}

func (v *PluginsView) needGrant() int {
	n := 0
	for _, in := range v.infos {
		if in.State == engine.PluginNeedsGrant {
			n++
		}
	}
	return n
}

func (v *PluginsView) detailBox(w, h int) string {
	th := v.env.Theme
	s := &th.S
	in, ok := v.Selected()
	iw, ih := panel.Inner(w, h)
	focused := v.focus == focusPanel
	if !ok || h < 3 {
		return panel.Render(th, panel.Box{Width: w, Height: h, Body: "", Focused: focused})
	}
	if in.Name != v.shown {
		v.shown = in.Name
		v.detail.offset = 0
	}
	left, right := v.aboutLines(in, iw), v.sideLines(in, iw)
	var lines []string
	if iw >= 96 {
		lw := iw * 56 / 100
		rw := iw - lw - 3
		left, right = v.aboutLines(in, lw), v.sideLines(in, rw)
		for i := 0; i < max(len(left), len(right)); i++ {
			l, r := "", ""
			if i < len(left) {
				l = left[i]
			}
			if i < len(right) {
				r = right[i]
			}
			lines = append(lines, textutil.PadStyled(l, lw)+s.Border.Render(" "+th.Icons.Box.V+" ")+textutil.TruncateStyled(r, rw, th.Icons.Ellipsis))
		}
	} else {
		lines = append(append(left, ""), right...)
	}
	v.detail.SetLines(lines, true)
	body := v.detail.View(th, iw, ih)
	ts := s.PanelTitle
	if focused {
		ts = s.PanelTitleFocus
	}
	title := ts.Render(textutil.Clean(in.Name)) + s.Muted.Render(" "+textutil.Clean(in.Version))
	return panel.Render(th, panel.Box{
		Width: w, Height: h, Title: title, Right: s.Muted.Render(textutil.Clean(in.Tier) + " plugin"),
		Footer: s.Faint.Render(v.detail.Position()), Focused: focused, Body: body,
	})
}

// aboutLines are the identity, state and permissions of a plugin.
func (v *PluginsView) aboutLines(in engine.PluginInfo, w int) []string {
	th := v.env.Theme
	s := &th.S
	ic := th.Icons
	var lines []string
	for _, l := range textutil.Wrap(textutil.Clean(in.Description), w) {
		lines = append(lines, s.Base.Render(l))
	}
	if len(lines) > 0 {
		lines = append(lines, "")
	}
	const keyW = 10
	field := func(k, val string) {
		lines = append(lines, s.Muted.Render(textutil.Pad(k, keyW, false, ic.Ellipsis))+val)
	}
	state, h := PluginStateText(in.State)
	stateVal := th.HealthBadge(h) + " " + th.HealthStyle(h).Render(state)
	if d := textutil.Clean(in.StateDetail); d != "" {
		stateVal += s.Muted.Render(" " + ic.Dot + " " + textutil.Truncate(d, max(4, w-keyW-len(state)-5), ic.Ellipsis))
	}
	field("State", stateVal)
	if in.Signed {
		field("Signature", th.HealthStyle(render.HealthOK).Render(ic.Success+" signed by ")+s.Base.Render(textutil.Truncate(textutil.Clean(in.SignedBy), max(4, w-keyW-12), ic.Ellipsis)))
	} else {
		field("Signature", th.HealthStyle(render.HealthWarn).Bold(true).Render(ic.Warn+" unsigned")+s.Muted.Render(" · publisher not verified"))
	}
	switch {
	case in.Builtin:
		field("Isolation", s.Base.Render("part of Vigie")+s.Muted.Render(" · runs in-process, same trust as Vigie"))
	case modal.Sandboxed(in.Tier):
		field("Isolation", s.Accent.Render(ic.Shield+" sandboxed")+s.Muted.Render(" · permissions enforced"))
	default:
		field("Isolation", th.HealthStyle(render.HealthWarn).Render(ic.Shield+" not sandboxed")+s.Muted.Render(" · runs as your user"))
	}
	if in.Dev {
		field("Install", s.Muted.Render("development (--dev), hot reload"))
	}
	lines = append(lines, "")
	head := s.Accent.Bold(true).Render(fmt.Sprintf("Permissions (%d)", len(in.Permissions)))
	if n := ungranted(in.Permissions); n > 0 {
		head += th.HealthStyle(render.HealthWarn).Render(fmt.Sprintf(" %s %d awaiting approval", ic.Dot, n))
	}
	lines = append(lines, head)
	if len(in.Permissions) == 0 {
		lines = append(lines, s.Muted.Render("none"))
	}
	rawW := 0
	for _, p := range in.Permissions {
		rawW = max(rawW, textutil.Width(textutil.Clean(p.Raw)))
	}
	rawW = min(rawW, w/2)
	for i, group := range modal.GroupPermissions(in.Permissions) {
		if len(group) == 0 {
			continue
		}
		risk := "unknown"
		if i < len(modal.Risks) {
			risk = modal.Risks[i]
		}
		lines = append(lines, th.RiskStyle(risk).Bold(true).Render(strings.ToUpper(risk))+
			s.Faint.Render(textutil.Truncate(" "+ic.Dot+" "+modal.RiskExplanation(risk), max(1, w-len(risk)), ic.Ellipsis)))
		for _, p := range group {
			mark := "  "
			if !p.Granted {
				mark = th.HealthStyle(render.HealthWarn).Bold(true).Render("+ ")
			}
			rest := max(4, w-2-rawW-2)
			lines = append(lines, mark+s.Code.Render(textutil.Pad(textutil.Clean(p.Raw), rawW, false, ic.Ellipsis))+"  "+
				s.Muted.Render(textutil.Truncate(textutil.Clean(p.Summary), rest, ic.Ellipsis)))
		}
	}
	return lines
}

func ungranted(ps []engine.PluginPermission) int {
	n := 0
	for _, p := range ps {
		if !p.Granted {
			n++
		}
	}
	return n
}

// sideLines are the contributions, crashes and recent stderr of a plugin.
func (v *PluginsView) sideLines(in engine.PluginInfo, w int) []string {
	th := v.env.Theme
	s := &th.S
	ic := th.Icons
	lines := []string{s.Accent.Bold(true).Render("Contributions")}
	cs := ContributionSummary(in.Contributions, " ")
	if len(cs) == 0 {
		lines = append(lines, s.Muted.Render("none"))
	}
	active := in.State == engine.PluginRunning || in.State == engine.PluginStopped
	for _, c := range cs {
		lines = append(lines, s.Base.Render(textutil.Truncate(c, w, ic.Ellipsis)))
	}
	if !active && len(cs) > 0 {
		lines = append(lines, s.Faint.Render(textutil.Truncate("not registered while "+strings.ToLower(first(PluginStateText(in.State))), w, ic.Ellipsis)))
	}
	lines = append(lines, "")
	head := s.Accent.Bold(true).Render("Recent output")
	if in.Crashes > 0 {
		head += th.HealthStyle(render.HealthBad).Render(fmt.Sprintf(" %s %d crash", ic.Dot, in.Crashes))
		if in.Crashes > 1 {
			head += th.HealthStyle(render.HealthBad).Render("es")
		}
	}
	lines = append(lines, head)
	if len(v.logs) == 0 {
		lines = append(lines, s.Muted.Render("no output"))
	}
	for _, l := range v.logs {
		lines = append(lines, s.Code.Render(textutil.Truncate(textutil.Clean(l), w, ic.Ellipsis)))
	}
	return lines
}

func first(s string, _ render.Health) string { return s }

var _ View = (*PluginsView)(nil)
