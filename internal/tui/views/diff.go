package views

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/diff"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

type diffResultMsg struct {
	viewID int
	seq    int
	res    diff.Result
	err    error
}

// DiffView compares a namespace between two kubeconfig contexts, then one of
// its objects (enter on a row).
type DiffView struct {
	env      *Env
	id       int
	seq      int
	leftCtx  string
	rightCtx string
	contexts []string
	ns       string
	// kind and name are the object compared ("" = the whole namespace).
	kind, name string
	showYAML   bool
	showEqual  bool
	loading    bool
	res        diff.Result
	err        error

	scroll scrollText
	// rows are the objects listed (namespace comparison); sel is the one
	// under the cursor and lineOf its line on screen.
	rows   []diff.NamespaceEntry
	sel    int
	lineOf []int
	reveal bool
	// back is the row to return to when leaving an object.
	back string
}

// NewDiffView compares the current namespace, the active context on the
// left and another one on the right.
func NewDiffView(env *Env) *DiffView { return NewDiffViewFor(env, nil) }

// NewDiffViewFor compares ref when its kind can be compared, else the
// namespace.
func NewDiffViewFor(env *Env, ref *resource.Ref) *DiffView {
	v := &DiffView{env: env, id: env.NewID(), leftCtx: env.Session.Context, ns: env.Namespace}
	if ref != nil && diff.Supported(ref.Kind) {
		v.kind, v.name, v.ns = ref.Kind, ref.Name, ref.Namespace
	}
	if v.ns == "" {
		v.ns = env.Session.Namespace // "all namespaces" is not one to compare
	}
	if ctxs, err := env.Engine.Contexts(); err == nil {
		for _, c := range ctxs {
			v.contexts = append(v.contexts, c.Name)
			if v.rightCtx == "" && c.Name != v.leftCtx {
				v.rightCtx = c.Name
			}
		}
	}
	return v
}

// ID implements View.
func (v *DiffView) ID() int { return v.id }

// Title implements View.
func (v *DiffView) Title() string { return "Diff contexts" }

// Init implements View.
func (v *DiffView) Init() tea.Cmd { return v.reload() }

// Busy implements View.
func (v *DiffView) Busy() bool { return v.loading }

// Capturing implements View.
func (v *DiffView) Capturing() bool { return false }

// Selection implements View: actions never apply to a comparison.
func (v *DiffView) Selection() Selection { return Selection{} }

// Close implements View.
func (v *DiffView) Close() {}

// ClaimsKey keeps "o" and "s" style view keys from global bindings a user
// may have put on them.
func (v *DiffView) ClaimsKey(msg tea.KeyPressMsg) bool {
	return slices.Contains([]string{"s", "o", "y", "e", "r"}, msg.String())
}

// KeyHelp implements View.
func (v *DiffView) KeyHelp() []key.Binding {
	b := func(k, help string) key.Binding { return key.NewBinding(key.WithKeys(k), key.WithHelp(k, help)) }
	var out []key.Binding
	if v.name == "" {
		out = append(out, key.NewBinding(key.WithKeys("enter"), key.WithHelp(v.env.Keys.Label("enter"), "compare object")), b("e", "show equal"))
	} else {
		out = append(out, b("y", "yaml diff"))
	}
	return append(out, b("o", "other context"), b("s", "swap"), b("r", "refresh"), v.env.Keys.Back)
}

func (v *DiffView) reload() tea.Cmd {
	v.seq++ // an answer still on its way is for the previous question
	if v.rightCtx == "" {
		v.err, v.loading = errors.New("the kubeconfig has a single context: nothing to compare with"), false
		return nil
	}
	seq := v.seq
	req := diff.Request{LeftContext: v.leftCtx, RightContext: v.rightCtx, KindID: v.kind, Namespace: v.ns, Name: v.name}
	v.loading, v.err = true, nil
	eng, ctx, id := v.env.Engine, v.env.Ctx, v.id
	return func() tea.Msg {
		res, err := eng.Diff(ctx, req)
		return diffResultMsg{viewID: id, seq: seq, res: res, err: err}
	}
}

// Update implements View.
func (v *DiffView) Update(msg tea.Msg) (View, tea.Cmd) {
	switch m := msg.(type) {
	case diffResultMsg:
		if m.viewID != v.id || m.seq != v.seq {
			return v, nil
		}
		v.loading, v.res, v.err = false, m.res, m.err
		v.scroll.offset = 0
		v.setRows(v.back)
		v.back = ""
	case tea.KeyPressMsg:
		cmd := v.handleKey(m)
		return v, cmd
	case tea.MouseMsg:
		cmd := v.handleMouse(m)
		return v, cmd
	}
	return v, nil
}

// setRows lists the objects to show and selects the one named by id.
func (v *DiffView) setRows(id string) {
	v.rows, v.sel = v.rows[:0], 0
	for _, e := range v.res.NamespaceDiff {
		if e.Status == "equal" && !v.showEqual {
			continue
		}
		if rowID(e) == id {
			v.sel, v.reveal = len(v.rows), true
		}
		v.rows = append(v.rows, e)
	}
}

func rowID(e diff.NamespaceEntry) string { return e.Kind + "/" + e.Name }

func (v *DiffView) selected() string {
	if v.sel < len(v.rows) {
		return rowID(v.rows[v.sel])
	}
	return ""
}

func (v *DiffView) handleKey(m tea.KeyPressMsg) tea.Cmd {
	km := v.env.Keys
	switch m.String() {
	case "s":
		if v.rightCtx == "" {
			return nil
		}
		v.leftCtx, v.rightCtx = v.rightCtx, v.leftCtx
		v.back = v.selected()
		return v.reload()
	case "o":
		return v.nextContext()
	case "y":
		v.showYAML = !v.showYAML
		return nil
	case "e":
		v.showEqual = !v.showEqual
		v.setRows(v.selected())
		return nil
	case "r":
		v.back = v.selected()
		return v.reload()
	}
	listing := v.name == "" && len(v.rows) > 0 && !v.loading && v.err == nil
	switch {
	case key.Matches(m, km.Back):
		if v.name == "" {
			return msgs.Cmd(msgs.Pop{})
		}
		v.back = v.kind + "/" + v.name
		v.kind, v.name = "", ""
		return v.reload()
	case listing && key.Matches(m, km.Enter):
		v.kind, v.name = v.rows[v.sel].Kind, v.rows[v.sel].Name
		return v.reload()
	case listing && key.Matches(m, km.Down) && v.sel < len(v.rows)-1:
		v.sel, v.reveal = v.sel+1, true
		return nil
	case listing && key.Matches(m, km.Up) && v.sel > 0:
		v.sel, v.reveal = v.sel-1, true
		return nil
	}
	v.scroll.HandleKey(m, km)
	return nil
}

// nextContext compares with the next context of the kubeconfig.
func (v *DiffView) nextContext() tea.Cmd {
	i := slices.Index(v.contexts, v.rightCtx)
	for range v.contexts {
		i = (i + 1) % len(v.contexts)
		if v.contexts[i] != v.leftCtx {
			break
		}
	}
	if i < 0 || v.contexts[i] == v.rightCtx || v.contexts[i] == v.leftCtx {
		return msgs.Cmd(msgs.Toast{Text: "No other context to compare with"})
	}
	v.rightCtx = v.contexts[i]
	v.back = v.selected()
	return v.reload()
}

func (v *DiffView) handleMouse(m tea.MouseMsg) tea.Cmd {
	if c, ok := m.(tea.MouseClickMsg); ok {
		i := slices.Index(v.lineOf, v.scroll.offset+c.Y)
		if i < 0 {
			return nil
		}
		if i == v.sel { // a second click opens, as in lists of links
			v.kind, v.name = v.rows[i].Kind, v.rows[i].Name
			return v.reload()
		}
		v.sel = i
		return nil
	}
	v.scroll.HandleMouse(m)
	return nil
}

// View implements View.
func (v *DiffView) View(w, h int) string {
	th := v.env.Theme
	s := &th.S
	v.lineOf = v.lineOf[:0]

	what := "namespace " + v.ns
	if v.name != "" {
		what = kindShort(v.kind) + "/" + v.name + " in " + v.ns
	}
	arrow := "↔"
	if th.Icons.Mode == theme.IconsASCII {
		arrow = "<->"
	}
	lines := []string{
		s.Bold.Render(v.leftCtx) + s.Faint.Render("  "+arrow+"  ") + s.Bold.Render(v.rightCtx) + s.Muted.Render("   "+what),
	}
	switch {
	case v.loading:
		lines = append(lines, "", s.Muted.Render(v.env.SpinnerFrame()+" Comparing contexts…"))
	case v.err != nil:
		lines = append(lines, "")
		for _, l := range textutil.Wrap(th.Icons.Error+" "+textutil.Clean(v.err.Error()), max(10, w)) {
			lines = append(lines, s.Danger.Render(l))
		}
	default:
		lines = v.body(lines, w)
	}

	v.scroll.SetLines(lines, true)
	v.scroll.height = h
	if v.reveal && v.sel < len(v.lineOf) {
		line := v.lineOf[v.sel]
		if line < v.scroll.offset {
			v.scroll.offset = line
		}
		if line >= v.scroll.offset+h {
			v.scroll.offset = line - h + 1
		}
	}
	v.reveal = false
	return textutil.Fit(v.scroll.View(th, w, h), w, h)
}

// body appends the result of the comparison to lines.
func (v *DiffView) body(lines []string, w int) []string {
	th := v.env.Theme
	s := &th.S
	title := func(t string) string { return s.Accent.Bold(true).Render(t) }

	lines = append(lines, s.Muted.Render(v.res.Summary))
	for _, sk := range v.res.Skipped {
		lines = append(lines, th.HealthStyle(render.HealthWarn).Render("Not compared: "+sk))
	}

	if v.name == "" {
		lines = append(lines, "", title("Resources"))
		for i, e := range v.rows {
			tag, st := "=", s.Muted
			switch e.Status {
			case "only-left":
				tag, st = "-", th.HealthStyle(render.HealthWarn)
			case "only-right":
				tag, st = "+", s.Accent
			case "modified":
				tag, st = "~", s.Danger
			}
			line := "  " + st.Render(tag) + " " + kindShort(e.Kind) + "/" + e.Name + "  " + s.Muted.Render(v.rowSummary(e))
			if i == v.sel {
				line = s.Selected.Render(ansiStripPad(line, w))
			}
			v.lineOf = append(v.lineOf, len(lines))
			lines = append(lines, line)
		}
		if hidden := len(v.res.NamespaceDiff) - len(v.rows); hidden > 0 {
			lines = append(lines, "  "+s.Faint.Render(plural(hidden, "identical object")+" hidden (e)"))
		}
	}

	if len(v.res.Changes) > 0 {
		to := " → "
		if th.Icons.Mode == theme.IconsASCII {
			to = " -> "
		}
		lines = append(lines, "", title("Changes"))
		for _, ch := range v.res.Changes {
			lines = append(lines, "  "+s.Bold.Render(ch.Category)+"  "+ch.Field+": "+
				s.Danger.Render(orNone(ch.Left))+to+s.Accent.Render(orNone(ch.Right)))
		}
	}

	count := func(x security.Summary) string {
		return fmt.Sprintf("%d critical, %d high, %d medium",
			x.Count(security.SeverityCritical), x.Count(security.SeverityHigh), x.Count(security.SeverityMedium))
	}
	lines = append(lines, "", title("Security delta"),
		"  "+s.Muted.Render(v.leftCtx+": "+count(v.res.LeftSec)),
		"  "+s.Muted.Render(v.rightCtx+": "+count(v.res.RightSec)))
	switch {
	case len(v.res.Findings) > 0:
	case len(v.res.Skipped) > 0:
		lines = append(lines, "  "+s.Muted.Render("Same findings on the kinds compared; the others were not read"))
	default:
		lines = append(lines, "  "+s.Muted.Render("Same findings on both sides"))
	}
	for _, fd := range v.res.Findings {
		st := s.Danger
		if fd.Side == "-" {
			st = th.HealthStyle(render.HealthWarn)
		}
		lines = append(lines, "  "+st.Render(fmt.Sprintf("%s [%s] %s %s — %s", fd.Side,
			strings.ToUpper(fd.Finding.Severity.String()), fd.Finding.RuleID, fd.Finding.Target.String(), fd.Finding.Title)))
	}

	if v.name == "" || v.res.UnifiedYAML == "" {
		return lines
	}
	if !v.showYAML {
		return append(lines, "", s.Faint.Render("y shows the YAML diff"))
	}
	lines = append(lines, "", title("YAML diff"))
	for _, dl := range strings.Split(v.res.UnifiedYAML, "\n") {
		st := s.Muted
		switch {
		case strings.HasPrefix(dl, "+ "):
			st = th.HealthStyle(render.HealthOK)
		case strings.HasPrefix(dl, "- "):
			st = s.Danger
		}
		lines = append(lines, "  "+st.Render(dl))
	}
	return lines
}

// rowSummary names the context rather than a side: "only on prod-eu".
func (v *DiffView) rowSummary(e diff.NamespaceEntry) string {
	switch e.Status {
	case "only-left":
		return "only on " + v.leftCtx
	case "only-right":
		return "only on " + v.rightCtx
	}
	return e.Summary
}

func orNone(s string) string {
	if s == "" {
		return "<none>"
	}
	return s
}
