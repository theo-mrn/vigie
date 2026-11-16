package views

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/core/security/images"
	"github.com/theo-mrn/vigie/internal/core/security/rbac"
	"github.com/theo-mrn/vigie/internal/tui/components/panel"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// ---- shared helpers ---------------------------------------------------------------

// severityCell renders a severity as text with the badge colors of the SEC
// column (critical bold red … low muted): the word is always written.
func severityCell(sev security.Severity) render.Cell {
	c := render.Cell{Text: strings.ToUpper(sev.String())}
	switch sev {
	case security.SeverityCritical:
		c.Health, c.Attr = render.HealthBad, render.AttrEmphasis
	case security.SeverityHigh:
		c.Health = render.HealthBad
	case security.SeverityMedium:
		c.Health = render.HealthWarn
	default:
		c.Attr = render.AttrMuted
	}
	return c
}

// SummaryLine renders "12 findings · 2 critical · 3 high" with each count
// in its severity color; "no findings" (muted) when empty.
func SummaryLine(th *theme.Theme, sum security.Summary) string {
	s := &th.S
	if sum.Total == 0 {
		return s.Muted.Render("no findings")
	}
	parts := []string{s.Bold.Render(plural(sum.Total, "finding"))}
	sevs := security.Severities()
	for i := len(sevs) - 1; i >= 0; i-- {
		if n := sum.Count(sevs[i]); n > 0 {
			parts = append(parts, th.SeverityStyle(int(sevs[i])).Render(fmt.Sprintf("%d %s", n, sevs[i])))
		}
	}
	return strings.Join(parts, s.Faint.Render(" "+th.Icons.Dot+" "))
}

// objectLabel is "payments/po/api-x" for a ref.
func objectLabel(r resource.Ref) string {
	n := kindShort(r.Kind) + "/" + r.Name
	if r.Namespace != "" {
		n = r.Namespace + "/" + n
	}
	return n
}

// openObject opens the list of the object's kind with it selected, on a
// detail tab ("" = keep the current one).
func openObject(env *Env, ref resource.Ref, tab string) tea.Cmd {
	k, ok := env.Engine.LookupKind(ref.Kind)
	if !ok {
		return msgs.Cmd(msgs.Toast{Level: 2, Text: "Unknown kind " + ref.Kind})
	}
	ns := ref.Namespace
	if !k.Namespaced {
		ns = engine.AllNamespaces
	}
	return msgs.Cmd(msgs.OpenQuery{
		Query:           engine.Query{Kind: k, Namespace: ns},
		SelectNamespace: ref.Namespace, Select: ref.Name, Tab: tab,
	})
}

// rbacErrText turns engine RBAC errors into a headline and a hint.
func rbacErrText(err error) (headline, hint string) {
	switch {
	case errors.Is(err, engine.ErrRBACNotSynced):
		return "RBAC data loading…", "Roles and bindings are still being listed; this refreshes on its own."
	case errors.Is(err, engine.ErrRBACForbidden):
		return "RBAC objects are not readable", "You may not list roles and bindings in this context: ask for read access to rbac.authorization.k8s.io."
	}
	return "Cannot evaluate RBAC", ""
}

// ---- Security overview ---------------------------------------------------------------

type overviewState struct {
	minSev security.Severity
}

// NewSecurityOverview returns the security overview of the current
// namespace: eng.SecurityOverview sorted by severity, keys 1–5 set the
// minimum severity, enter jumps to the object's Security tab.
func NewSecurityOverview(env *Env) *TableView {
	st := &overviewState{minSev: security.SeverityLow}
	v := newTableView(env, tableSpec{
		title:  "Security overview",
		sideID: "view:" + ViewSecurityOverview,
		empty:  "No findings at this severity",
		onTick: true,
		load:   func(v *TableView) tableData { return loadOverview(v, st) },
		keys: func(v *TableView, msg tea.KeyPressMsg) (bool, tea.Cmd) {
			k := msg.String()
			if sevs := security.Severities(); len(k) == 1 && k[0] >= '1' && int(k[0]-'1') < len(sevs) {
				st.minSev = sevs[k[0]-'1']
				v.reload()
				return true, nil
			}
			return false, nil
		},
		help: func(v *TableView) []key.Binding {
			return []key.Binding{
				key.NewBinding(key.WithKeys("enter"), key.WithHelp(v.env.Keys.Label("enter"), "open object")),
				key.NewBinding(key.WithKeys("1"), key.WithHelp("1-5", "min severity")),
			}
		},
		enter: func(v *TableView, r render.Row) tea.Cmd {
			if ref, ok := overviewRef(v, r); ok {
				return openObject(v.env, ref, TabSecurity)
			}
			return nil
		},
		selection: func(v *TableView, r render.Row) Selection {
			if ref, ok := overviewRef(v, r); ok {
				return refSelection(ref)
			}
			return Selection{}
		},
	})
	v.state = st
	return v
}

func overviewKey(f *security.Finding) string {
	return f.RuleID + "|" + f.Target.Kind + "|" + f.Target.Namespace + "|" + f.Target.Name
}

func overviewRef(v *TableView, r render.Row) (resource.Ref, bool) {
	rep := v.env.Engine.SecurityOverview(v.env.Namespace)
	for i := range rep.Findings {
		if overviewKey(&rep.Findings[i]) == string(r.UID) {
			return rep.Findings[i].Target, true
		}
	}
	return resource.Ref{}, false
}

func loadOverview(v *TableView, st *overviewState) tableData {
	th := v.env.Theme
	s := &th.S
	rep := v.env.Engine.SecurityOverview(v.env.Namespace)
	fs := security.FilterMinSeverity(slices.Clone(rep.Findings), st.minSev)
	security.SortFindings(fs)
	cols := []render.Column{
		col("sev", "SEV", 8, 0), col("rule", "RULE", 12, 0), col("object", "OBJECT", 20, 3),
		col("title", "TITLE", 20, 4), col("source", "SOURCE", 7, 0),
	}
	rows := make([]render.Row, 0, len(fs))
	for i := range fs {
		f := &fs[i]
		h := render.HealthUnknown
		switch {
		case f.Severity >= security.SeverityHigh:
			h = render.HealthBad
		case f.Severity == security.SeverityMedium:
			h = render.HealthWarn
		}
		rows = append(rows, rowOf(overviewKey(f), "", f.Target.Name, h,
			severityCell(f.Severity),
			render.Cell{Text: f.RuleID, Attr: render.AttrCode},
			render.Text(objectLabel(f.Target)),
			render.Text(f.Title),
			render.Cell{Text: f.Source, Attr: render.AttrMuted},
		))
	}
	ns := v.env.Namespace
	scope := "namespace " + ns
	if ns == engine.AllNamespaces || ns == "" {
		scope = "all namespaces"
	}
	head := th.Icons.Shield + " " + SummaryLine(th, rep.Summary) + s.Faint.Render("  in "+scope)
	var filt strings.Builder
	filt.WriteString(s.Muted.Render("min severity "))
	for i, sev := range security.Severities() {
		label := fmt.Sprintf("%d %s", i+1, sev)
		if sev == st.minSev {
			filt.WriteString(s.Accent.Bold(true).Render("[" + label + "]"))
		} else {
			filt.WriteString(s.Faint.Render(" " + label + " "))
		}
		filt.WriteString(" ")
	}
	if hidden := len(rep.Findings) - len(fs); hidden > 0 {
		filt.WriteString(s.Faint.Render(fmt.Sprintf(" %s %d below", th.Icons.Dot, hidden)))
	}
	d := tableData{cols: cols, rows: rows, header: []string{head, filt.String()}, loading: !rep.Synced}
	if !rep.Synced {
		d.right = s.Muted.Render(v.env.SpinnerFrame() + " evaluating")
	}
	return d
}

// ---- Who can… ---------------------------------------------------------------------------

type whoCanState struct {
	req     rbac.Request
	label   string
	results []rbac.SubjectAccess
	err     error
	asked   bool
}

// NewWhoCan returns the who-can view: an inline "verb resource
// [namespace]" query answered by eng.WhoCan (cache-only, inline).
func NewWhoCan(env *Env) *TableView {
	st := &whoCanState{}
	v := newTableView(env, tableSpec{
		title: "Who can…",
		empty: "Type a question above: verb resource [namespace]",
		load:  func(v *TableView) tableData { return loadWhoCan(v, st) },
		// Retry on tick only while RBAC data is loading.
		update: func(v *TableView, msg tea.Msg) tea.Cmd {
			if _, ok := msg.(TickMsg); ok {
				st.retry(v)
			}
			return nil
		},
		query: &queryInput{
			prompt: "who can › ", placeholder: "verb resource [namespace] · e.g. get secrets payments",
			submit: func(v *TableView, q string) tea.Cmd {
				req, label, err := parseWhoCan(v.env, q)
				st.asked = true
				st.req, st.label, st.err, st.results = req, label, err, nil
				if err == nil {
					st.results, st.err = v.env.Engine.WhoCan(req)
				}
				v.reload()
				return nil
			},
		},
		enter: func(v *TableView, r render.Row) tea.Cmd {
			if s, ok := whoCanSubject(st, r); ok {
				return msgs.Cmd(msgs.OpenSubject{Subject: s})
			}
			return nil
		},
		help: func(v *TableView) []key.Binding {
			if len(st.results) == 0 {
				return nil
			}
			return []key.Binding{key.NewBinding(key.WithKeys("enter"), key.WithHelp(v.env.Keys.Label("enter"), "subject permissions"))}
		},
		selection: func(v *TableView, r render.Row) Selection {
			if s, ok := whoCanSubject(st, r); ok {
				if ref, ok := s.Ref(); ok {
					return refSelection(ref)
				}
			}
			return Selection{}
		},
	})
	v.state = st
	return v
}

// retry re-asks a question while RBAC data loads (on TickMsg).
func (st *whoCanState) retry(v *TableView) {
	if st.asked && errors.Is(st.err, engine.ErrRBACNotSynced) {
		st.results, st.err = v.env.Engine.WhoCan(st.req)
		v.reload()
	}
}

// Ask runs a who-can question (tests and palette shortcuts).
func (v *TableView) Ask(q string) tea.Cmd {
	if v.spec.query == nil {
		return nil
	}
	v.query.SetValue(q)
	v.querying = false
	return v.spec.query.submit(v, q)
}

func whoCanSubject(st *whoCanState, r render.Row) (rbac.Subject, bool) {
	for _, a := range st.results {
		if subjectKey(a.Subject) == r.Name {
			return a.Subject, true
		}
	}
	return rbac.Subject{}, false
}

func subjectKey(s rbac.Subject) string { return s.Kind + "|" + s.Namespace + "|" + s.Name }

func subjectName(s rbac.Subject) string {
	if s.Namespace != "" {
		return s.Namespace + "/" + s.Name
	}
	return s.Name
}

// parseWhoCan parses "verb resource [namespace]"; the resource may be an
// alias ("po", "deploy"), "resource.group" or "resource/subresource".
func parseWhoCan(env *Env, q string) (rbac.Request, string, error) {
	f := strings.Fields(q)
	if len(f) < 2 || len(f) > 3 {
		return rbac.Request{}, "", errors.New("expected: verb resource [namespace] (e.g. get secrets payments)")
	}
	req := rbac.Request{Verb: strings.ToLower(f[0])}
	res := f[1]
	if strings.HasPrefix(res, "/") {
		req.NonResourceURL = res
	} else {
		if base, sub, ok := strings.Cut(res, "/"); ok {
			res, req.Subresource = base, sub
		}
		if k, ok := env.Engine.LookupKind(res); ok {
			req.Resource, req.Group = k.GVR.Resource, k.GVR.Group
		} else if r, g, ok := strings.Cut(res, "."); ok {
			req.Resource, req.Group = r, g
		} else {
			req.Resource = res
		}
	}
	if len(f) == 3 {
		req.Namespace = f[2]
	} else if env.Namespace != engine.AllNamespaces && req.NonResourceURL == "" {
		if k, ok := env.Engine.LookupKind(req.Resource); !ok || k.Namespaced {
			req.Namespace = env.Namespace
		}
	}
	label := req.Verb + " " + f[1]
	if req.Namespace != "" {
		label += " in " + req.Namespace
	} else if req.NonResourceURL == "" {
		label += " cluster-wide"
	}
	return req, label, nil
}

func loadWhoCan(v *TableView, st *whoCanState) tableData {
	th := v.env.Theme
	s := &th.S
	cols := []render.Column{
		col("subject", "SUBJECT", 16, 2), col("kind", "KIND", 14, 0), col("binding", "VIA BINDING", 18, 3),
		col("role", "ROLE", 14, 2), col("scope", "SCOPE", 10, 1),
	}
	d := tableData{cols: cols}
	if !st.asked {
		return d
	}
	if st.err != nil {
		head, hint := rbacErrText(st.err)
		if errors.Is(st.err, engine.ErrRBACNotSynced) {
			d.loading = true
			d.header = []string{s.Accent.Render(v.env.SpinnerFrame()) + " " + s.Muted.Render(head)}
			return d
		}
		if hint == "" {
			d.header = []string{s.Danger.Render(th.Icons.Error + " " + st.err.Error())}
		} else {
			d.header = []string{s.Danger.Render(th.Icons.Error+" "+head) + s.Muted.Render(" · "+hint)}
		}
		return d
	}
	for _, a := range st.results {
		for i, via := range a.Via {
			scope := "cluster-wide"
			if via.Namespace != "" {
				scope = via.Namespace
			}
			kind := a.Subject.Kind
			name := subjectName(a.Subject)
			if i > 0 {
				name, kind = "", ""
			}
			binding := via.Binding.Name
			if via.MatchedAs.Kind == "Group" && via.MatchedAs.Name != a.Subject.Name {
				binding += " (group " + via.MatchedAs.Name + ")"
			}
			h := render.HealthUnknown
			if via.Role.Name == "cluster-admin" {
				h = render.HealthWarn
			}
			r := rowOf(fmt.Sprintf("%s#%d", subjectKey(a.Subject), i), "", subjectKey(a.Subject), h,
				render.Cell{Text: name, Attr: render.AttrEmphasis},
				render.Cell{Text: kind, Attr: render.AttrMuted},
				render.Text(kindShort(via.Binding.Kind)+"/"+binding),
				render.Text(roleLabel(via.Role)),
				render.Cell{Text: scope, Attr: render.AttrMuted},
			)
			d.rows = append(d.rows, r)
		}
	}
	d.header = []string{s.Muted.Render("who can ") + s.Accent.Bold(true).Render(st.label) +
		s.Faint.Render(fmt.Sprintf("  %s %s", th.Icons.Dot, plural(len(st.results), "subject")))}
	if len(st.results) == 0 {
		d.empty = "Nobody is allowed to " + st.label
	}
	return d
}

func roleLabel(r resource.Ref) string {
	switch r.Kind {
	case resource.ClusterRoles.ID():
		return "ClusterRole/" + r.Name
	case resource.Roles.ID():
		return "Role/" + r.Name
	}
	return r.Name
}

// ---- permission matrices ------------------------------------------------------------------

// verbAbbrev shortens long verbs in matrix headers.
func verbAbbrev(v string) string {
	if v == "deletecollection" {
		return "delcol"
	}
	return v
}

// renderMatrix renders an rbac.Matrix as text lines: one row per resource,
// a ✓/· cell per standard verb (text glyphs, ASCII y/.), other verbs and
// the origin on the right.
func renderMatrix(th *theme.Theme, m rbac.Matrix, w int, showVia bool) []string {
	s := &th.S
	var lines []string
	if m.Incomplete {
		msg := th.Icons.Warn + " Incomplete: a missing " + th.Icons.Check + " proves nothing"
		if m.EvaluationError != "" {
			msg += " (" + m.EvaluationError + ")"
		}
		for _, l := range textutil.Wrap(msg, max(10, w)) {
			lines = append(lines, th.HealthStyle(render.HealthWarn).Render(l))
		}
		lines = append(lines, "")
	}
	if len(m.Resources) == 0 && len(m.NonResource) == 0 {
		return append(lines, s.Muted.Render("  no permission"))
	}
	verbs := rbac.StandardVerbs()
	resW := len("RESOURCE")
	for _, r := range m.Resources {
		resW = max(resW, textutil.Width(resourceLabel(r)))
	}
	resW = min(resW, max(16, w/3))
	var hb strings.Builder
	hb.WriteString(s.TableHeader.Render(textutil.Pad("RESOURCE", resW, false, "")))
	for _, v := range verbs {
		hb.WriteString("  " + s.TableHeader.Render(verbAbbrev(v)))
	}
	hb.WriteString("  " + s.TableHeader.Render("OTHER"))
	lines = append(lines, hb.String())
	for _, r := range m.Resources {
		var b strings.Builder
		b.WriteString(textutil.Pad(resourceLabel(r), resW, false, th.Icons.Ellipsis))
		for _, v := range verbs {
			cw := len(verbAbbrev(v))
			if r.Can(v) {
				b.WriteString("  " + th.HealthStyle(render.HealthOK).Render(textutil.Center(th.Icons.Check, cw)))
			} else {
				b.WriteString("  " + s.Faint.Render(textutil.Center(th.Icons.Absent, cw)))
			}
		}
		var other []string
		for _, v := range r.Verbs {
			if v != "*" && !slices.Contains(verbs, v) {
				other = append(other, v)
			}
		}
		o := strings.Join(other, ",")
		if slices.Contains(r.Verbs, "*") {
			o = "*"
		}
		b.WriteString("  " + th.HealthStyle(render.HealthWarn).Render(o))
		if showVia && len(r.Via) > 0 {
			b.WriteString("  " + s.Faint.Render(strings.Join(r.Via, ", ")))
		}
		lines = append(lines, textutil.TruncateStyled(b.String(), w, th.Icons.Ellipsis))
	}
	if len(m.NonResource) > 0 {
		lines = append(lines, "", s.TableHeader.Render(textutil.Pad("NON-RESOURCE URL", resW, false, ""))+"  "+s.TableHeader.Render("VERBS"))
	}
	for _, n := range m.NonResource {
		lines = append(lines, textutil.TruncateStyled(s.Muted.Render(textutil.Pad(n.URL, resW, false, th.Icons.Ellipsis))+"  "+strings.Join(n.Verbs, ","), w, th.Icons.Ellipsis))
	}
	return lines
}

func resourceLabel(r rbac.ResourceRow) string {
	n := r.Name()
	if len(r.ResourceNames) > 0 {
		n += " [" + strings.Join(r.ResourceNames, ",") + "]"
	}
	return n
}

// textView is a bordered, scrollable text screen with asynchronous load
// (my permissions, subject permissions, output).
type textView struct {
	env     *Env
	id      int
	title   string
	crumb   string
	right   string
	scroll  scrollText
	build   func(w int) []string // rebuilt on resize
	builtW  int
	loading bool
	sel     Selection
	keys    func(msg tea.KeyPressMsg) (bool, tea.Cmd)
	help    []key.Binding
	init    func() tea.Cmd
	update  func(msg tea.Msg) tea.Cmd
}

func newTextView(env *Env, title string) *textView {
	return &textView{env: env, id: env.NewID(), title: title, crumb: title}
}

func (v *textView) ID() int              { return v.id }
func (v *textView) Title() string        { return v.crumb }
func (v *textView) Capturing() bool      { return false }
func (v *textView) Busy() bool           { return v.loading }
func (v *textView) Selection() Selection { return v.sel }
func (v *textView) Close()               {}
func (v *textView) Init() tea.Cmd {
	if v.init != nil {
		return v.init()
	}
	return nil
}

func (v *textView) invalidate() { v.builtW = -1 }

func (v *textView) Update(msg tea.Msg) (View, tea.Cmd) {
	switch m := msg.(type) {
	case tea.KeyPressMsg:
		if v.keys != nil {
			if ok, cmd := v.keys(m); ok {
				return v, cmd
			}
		}
		if key.Matches(m, v.env.Keys.Back) {
			return v, msgs.Cmd(msgs.Pop{})
		}
		v.scroll.HandleKey(m, v.env.Keys)
		return v, nil
	case tea.MouseMsg:
		v.scroll.HandleMouse(m)
		return v, nil
	}
	if v.update != nil {
		cmd := v.update(msg)
		return v, cmd
	}
	return v, nil
}

func (v *textView) KeyHelp() []key.Binding {
	km := v.env.Keys
	return append(slices.Clone(v.help), km.Down, km.PageDown, key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back")))
}

func (v *textView) View(w, h int) string {
	th := v.env.Theme
	iw, ih := panel.Inner(w, h)
	if iw != v.builtW && v.build != nil {
		v.builtW = iw
		v.scroll.SetLines(v.build(iw), true)
	}
	return panel.Render(th, panel.Box{
		Width: w, Height: h, Title: th.S.PanelTitleFocus.Render(v.title), Right: v.right,
		Footer: th.S.Faint.Render(v.scroll.Position()), Focused: true, Body: v.scroll.View(th, iw, ih),
	})
}

// Lines returns the rendered lines (tests).
func (v *textView) Lines() []string { return v.scroll.lines }

// ---- My permissions ---------------------------------------------------------------------

type myPermsMsg struct {
	view int
	m    rbac.Matrix
	err  error
}

// NewMyPermissions returns "My permissions": eng.MyPermissions for the
// current namespace (a SelfSubjectRulesReview, in a command).
func NewMyPermissions(env *Env) View {
	v := newTextView(env, "My permissions")
	ns := env.Namespace
	if ns == engine.AllNamespaces {
		ns = ""
	}
	var (
		mat  rbac.Matrix
		err  error
		done bool
	)
	scope := "namespace " + ns
	if ns == "" {
		scope = "cluster scope"
	}
	v.right = env.Theme.S.Muted.Render(env.Session.User + " · " + scope)
	v.build = func(w int) []string {
		th := env.Theme
		s := &th.S
		switch {
		case !done:
			return []string{"", centerStyled(s.Accent.Render(env.SpinnerFrame())+" "+s.Muted.Render("Asking the API server what you can do…"), w)}
		case err != nil:
			return []string{s.Danger.Render(th.Icons.Error + " " + err.Error())}
		}
		lines := []string{s.Muted.Render("What "+env.Session.User+" can do in "+scope+"  ") +
			th.HealthStyle(render.HealthOK).Render(th.Icons.Check) + s.Faint.Render(" allowed  ") + s.Faint.Render(th.Icons.Absent+" not allowed"), ""}
		return append(lines, renderMatrix(th, mat, w, false)...)
	}
	v.loading = true
	v.init = func() tea.Cmd {
		eng, ctx, id := env.Engine, env.Ctx, v.id
		run := func() tea.Msg {
			m, e := eng.MyPermissions(ctx, ns)
			return myPermsMsg{view: id, m: m, err: e}
		}
		return tea.Batch(run, msgs.Cmd(msgs.Spin{}))
	}
	v.update = func(msg tea.Msg) tea.Cmd {
		if m, ok := msg.(myPermsMsg); ok && m.view == v.id {
			mat, err, done = m.m, m.err, true
			v.loading = false
			v.invalidate()
		}
		return nil
	}
	return v
}

// ---- Subject view --------------------------------------------------------------------------

// NewSubjectView returns the permissions of a subject: cluster-wide and
// per-namespace matrices (eng.SubjectPermissions) and its findings.
func NewSubjectView(env *Env, subj rbac.Subject) View {
	v := newTextView(env, subj.Kind+" "+subjectName(subj))
	switch subj.Kind {
	case "ServiceAccount":
		v.crumb = "sa/" + subj.Name
	case "Group":
		v.crumb = "group/" + subj.Name
	default:
		v.crumb = "user/" + subj.Name
	}
	if ref, ok := subj.Ref(); ok {
		v.sel = refSelection(ref)
	}
	load := func() (rbac.Permissions, error) { return env.Engine.SubjectPermissions(subj) }
	perms, err := load()
	v.loading = errors.Is(err, engine.ErrRBACNotSynced)
	v.update = func(msg tea.Msg) tea.Cmd {
		if _, ok := msg.(TickMsg); ok && v.loading {
			perms, err = load()
			v.loading = errors.Is(err, engine.ErrRBACNotSynced)
			v.invalidate()
		}
		return nil
	}
	v.build = func(w int) []string {
		th := env.Theme
		s := &th.S
		var lines []string
		if d := subj.Description(); d != "" {
			lines = append(lines, s.Muted.Render(d), "")
		}
		// Findings first: they are what needs attention.
		var fs []security.Finding
		if ref, ok := subj.Ref(); ok {
			fs = env.Engine.Findings(ref)
		}
		if len(fs) > 0 {
			lines = append(lines, s.Accent.Bold(true).Render("Findings")+"  "+SummaryLine(th, security.Summarize(fs)))
			lines = append(lines, findingLines(th, fs, w, false)...)
			lines = append(lines, "")
		}
		if err != nil {
			head, hint := rbacErrText(err)
			if v.loading {
				return append(lines, s.Accent.Render(env.SpinnerFrame())+" "+s.Muted.Render(head))
			}
			lines = append(lines, s.Danger.Render(th.Icons.Error+" "+head))
			if hint != "" {
				lines = append(lines, s.Muted.Render(hint))
			} else {
				lines = append(lines, s.Muted.Render(err.Error()))
			}
			return lines
		}
		if len(perms.Grants) == 0 {
			return append(lines, s.Muted.Render("No role binding grants anything to this subject."))
		}
		cw := perms.ClusterWide()
		lines = append(lines, s.Accent.Bold(true).Render("Cluster-wide"))
		lines = append(lines, renderMatrix(th, cw, w, true)...)
		for _, ns := range perms.Namespaces() {
			lines = append(lines, "", s.Accent.Bold(true).Render("Namespace "+ns))
			lines = append(lines, renderMatrix(th, perms.Namespaced(ns), w, true)...)
		}
		return lines
	}
	return v
}

// ---- Security tab ----------------------------------------------------------------------------

type scanMsg struct {
	tab     int
	seq     int
	uid     string
	reports int
	err     error
}

type securityTab struct {
	env      *Env
	id       int
	target   Target
	findings []security.Finding
	scroll   scrollText
	scanning bool
	seq      int
	cancel   context.CancelFunc
	scanErr  string
	builtKey string
}

func newSecurityTab(e *Env) *securityTab { return &securityTab{env: e, id: e.NewID()} }

func (t *securityTab) SetTarget(tg Target, changed, active bool) tea.Cmd {
	t.target = tg
	if changed {
		t.stopScan()
		t.scanErr = ""
		t.scroll.offset = 0
	}
	t.builtKey = ""
	return nil
}

func (t *securityTab) stopScan() {
	if t.cancel != nil {
		t.cancel()
		t.cancel = nil
	}
	t.scanning = false
}

func (t *securityTab) Activate() tea.Cmd { t.builtKey = ""; return nil }

func (t *securityTab) Update(msg tea.Msg) tea.Cmd {
	switch m := msg.(type) {
	case scanMsg:
		if m.tab != t.id || m.seq != t.seq {
			return nil
		}
		t.scanning, t.cancel = false, nil
		t.builtKey = ""
		if m.err != nil {
			t.scanErr = m.err.Error()
			if errors.Is(m.err, engine.ErrNoScanner) {
				t.scanErr = "No image scanner: install trivy or Trivy Operator"
			}
			return msgs.Cmd(msgs.Toast{Level: 3, Text: t.scanErr})
		}
		t.scanErr = ""
		return msgs.Cmd(msgs.Toast{Level: 1, Text: fmt.Sprintf("Scanned %s: %s", t.target.Ref.Name, plural(m.reports, "image"))})
	case TickMsg:
		if t.scanning {
			t.builtKey = "" // spinner
		}
	}
	return nil
}

// scan runs eng.ScanImages in a command.
func (t *securityTab) scan() tea.Cmd {
	if !t.target.Valid || t.scanning {
		return nil
	}
	if t.env.Engine.Scanner() == "" {
		return msgs.Cmd(msgs.Toast{Level: 2, Text: "No image scanner: install trivy or Trivy Operator"})
	}
	t.seq++
	ctx, cancel := context.WithCancel(t.env.Ctx)
	t.cancel = cancel
	t.scanning = true
	t.builtKey = ""
	eng, ref, id, seq, uid := t.env.Engine, t.target.Ref, t.id, t.seq, string(t.target.Row.UID)
	run := func() tea.Msg {
		reps, err := eng.ScanImages(ctx, ref)
		return scanMsg{tab: id, seq: seq, uid: uid, reports: len(reps), err: err}
	}
	return tea.Batch(run, msgs.Cmd(msgs.Spin{}))
}

func (t *securityTab) HandleKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	if key.Matches(msg, t.env.Keys.Scan) {
		return true, t.scan()
	}
	return t.scroll.HandleKey(msg, t.env.Keys), nil
}

func (t *securityTab) HandleMouse(msg tea.MouseMsg) tea.Cmd { t.scroll.HandleMouse(msg); return nil }

func (t *securityTab) View(w, h int, _ bool) string {
	if !t.target.Valid {
		return noSelection(t.env, w, h)
	}
	key := fmt.Sprintf("%s/%s/%d/%v/%s", t.target.Row.UID, t.target.Row.ResourceVersion, w, t.scanning, t.env.Theme.Name)
	if t.scanning {
		key += t.env.SpinnerFrame()
	}
	if key != t.builtKey {
		t.builtKey = key
		t.scroll.SetLines(t.build(w), true)
	}
	return t.scroll.View(t.env.Theme, w, h)
}

func (t *securityTab) build(w int) []string {
	th := t.env.Theme
	s := &th.S
	eng := t.env.Engine
	t.findings = eng.Findings(t.target.Ref)
	var lines []string
	sum := security.Summarize(t.findings)
	lines = append(lines, s.Accent.Render(th.Icons.Shield)+" "+SummaryLine(th, sum))
	if len(t.findings) == 0 {
		pending := false
		for i, c := range t.target.Columns {
			if c.ID == "security" && i < len(t.target.Row.Cells) && t.target.Row.Cells[i].Pending {
				pending = true
			}
		}
		if pending {
			lines = append(lines, "", s.Muted.Render(t.env.SpinnerFrame()+" Evaluating posture rules…"))
		} else {
			lines = append(lines, "", th.HealthStyle(render.HealthOK).Render(th.Icons.Check+" No posture or RBAC finding for this object"))
		}
	} else {
		lines = append(lines, "")
		lines = append(lines, findingLines(th, t.findings, w, true)...)
	}
	lines = append(lines, "")
	lines = append(lines, t.imageLines(w)...)
	return lines
}

// findingLines renders findings grouped by severity: title and rule ID,
// detail, and the fix as a code block.
func findingLines(th *theme.Theme, fs []security.Finding, w int, withFix bool) []string {
	s := &th.S
	fs = slices.Clone(fs)
	security.SortFindings(fs)
	var lines []string
	cur := security.Severity(-1)
	for _, f := range fs {
		if f.Severity != cur {
			if cur >= 0 {
				lines = append(lines, "")
			}
			cur = f.Severity
			n := 0
			for _, g := range fs {
				if g.Severity == cur {
					n++
				}
			}
			lines = append(lines, th.SeverityStyle(int(cur)).Render(fmt.Sprintf("%s (%d)", strings.ToUpper(cur.String()), n)))
		}
		sevSt := th.SeverityStyle(int(f.Severity))
		head := sevSt.Render(th.Icons.Health[render.HealthOK]) + " " + s.Bold.Render(f.Title)
		rule := s.Faint.Render(f.RuleID)
		if textutil.StyledWidth(head)+2+textutil.Width(f.RuleID) <= w {
			head += "  " + rule
			lines = append(lines, head)
		} else {
			lines = append(lines, textutil.TruncateStyled(head, w, th.Icons.Ellipsis), "  "+rule)
		}
		if f.Detail != "" {
			for _, l := range textutil.Wrap(f.Detail, max(10, w-2)) {
				lines = append(lines, "  "+s.Muted.Render(l))
			}
		}
		if withFix && f.Fix != "" {
			lines = append(lines, "  "+s.Faint.Render("Fix"))
			lines = append(lines, codeBlock(th, f.Fix, w-2)...)
		}
	}
	return lines
}

// codeBlock renders a snippet with a left rule, YAML-highlighted when it
// looks like YAML; long lines are cut, not wrapped (copy-friendly).
func codeBlock(th *theme.Theme, code string, w int) []string {
	s := &th.S
	src := strings.Split(strings.TrimRight(code, "\n"), "\n")
	yamlish := false
	for _, l := range src {
		if k, _, ok := strings.Cut(strings.TrimSpace(l), ":"); ok && k != "" && !strings.Contains(k, " ") {
			yamlish = true
			break
		}
	}
	var styled []string
	if yamlish {
		styled = highlightYAML(th, code)
	} else {
		for _, l := range src {
			styled = append(styled, s.Code.Render(l))
		}
	}
	bar := s.Faint.Render(th.Icons.Box.V) + " "
	out := make([]string, 0, len(styled))
	for _, l := range styled {
		out = append(out, "  "+bar+textutil.TruncateStyled(l, max(4, w-2), th.Icons.Ellipsis))
	}
	return out
}

func (t *securityTab) imageLines(w int) []string {
	th := t.env.Theme
	s := &th.S
	eng := t.env.Engine
	scanner := eng.Scanner()
	head := s.Accent.Bold(true).Render("Image vulnerabilities")
	if scanner != "" {
		head += s.Faint.Render("  " + th.Icons.Dot + " " + scanner)
	}
	lines := []string{head}
	if t.scanning {
		lines = append(lines, s.Accent.Render(t.env.SpinnerFrame())+" "+s.Muted.Render("Scanning images…"))
	}
	if t.scanErr != "" {
		lines = append(lines, s.Danger.Render(th.Icons.Error+" "+t.scanErr))
	}
	reps := eng.ImageReports(t.target.Ref)
	if len(reps) == 0 {
		switch {
		case scanner == "":
			lines = append(lines, s.Muted.Render("No image scanner · install trivy or Trivy Operator to see CVEs"))
		case !t.scanning:
			lines = append(lines, s.Muted.Render("No report yet · press "+t.env.Keys.Label("i")+" to scan the images"))
		}
		return lines
	}
	sevs := security.Severities()
	for _, r := range reps {
		lines = append(lines, "")
		var counts []string
		for i := len(sevs) - 1; i >= 1; i-- {
			if n := r.Counts[sevs[i]]; n > 0 {
				counts = append(counts, th.SeverityStyle(int(sevs[i])).Render(fmt.Sprintf("%d%s", n, sevs[i].Letter())))
			}
		}
		badge := strings.Join(counts, " ")
		if badge == "" && r.Err == "" {
			badge = th.HealthStyle(render.HealthOK).Render(th.Icons.Check + " clean")
		}
		img := s.Code.Render(r.Image)
		meta := ""
		if r.Container != "" {
			meta = s.Faint.Render(" (" + r.Container + ")")
		}
		lines = append(lines, textutil.TruncateStyled(img+meta+"  "+badge, w, th.Icons.Ellipsis))
		if r.Err != "" {
			lines = append(lines, "  "+s.Danger.Render(th.Icons.Error+" "+r.Err))
			continue
		}
		vs := slices.Clone(r.Vulns)
		slices.SortStableFunc(vs, func(a, b images.Vulnerability) int { return int(b.Severity) - int(a.Severity) })
		const maxCVE = 8
		idW := 0
		for i, v := range vs {
			if i < maxCVE {
				idW = max(idW, textutil.Width(v.ID))
			}
		}
		for i, v := range vs {
			if i == maxCVE {
				lines = append(lines, "  "+s.Faint.Render(fmt.Sprintf("+%d more", len(vs)-maxCVE)))
				break
			}
			fixed := v.Fixed
			fixSt := th.HealthStyle(render.HealthOK)
			if fixed == "" {
				fixed, fixSt = "no fix", s.Faint
			}
			l := "  " + th.SeverityStyle(int(v.Severity)).Render(textutil.Pad(v.Severity.Letter(), 1, false, "")) + " " +
				s.Base.Render(textutil.Pad(v.ID, idW, false, "")) + "  " +
				s.Muted.Render(v.Package+" "+v.Installed) + s.Faint.Render(" → ") + fixSt.Render(fixed)
			if v.Title != "" {
				l += s.Faint.Render("  " + v.Title)
			}
			lines = append(lines, textutil.TruncateStyled(l, w, th.Icons.Ellipsis))
		}
	}
	return lines
}

func (t *securityTab) Status() string {
	if !t.target.Valid {
		return ""
	}
	return t.scroll.Position()
}

func (t *securityTab) KeyHelp() []key.Binding {
	return []key.Binding{t.env.Keys.Scan, t.env.Keys.Down}
}
func (t *securityTab) Busy() bool { return t.scanning }
func (t *securityTab) Close()     { t.stopScan() }
