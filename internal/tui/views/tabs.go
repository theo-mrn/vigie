package views

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security/rbac"
	"github.com/theo-mrn/vigie/internal/tui/components/table"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
)

// Built-in tab IDs.
const (
	TabDetails   = "details"
	TabYAML      = "yaml"
	TabDescribe  = "describe"
	TabEvents    = "events"
	TabLogs      = "logs"
	TabRevisions = "revisions"
	TabSecurity  = "security"
	TabUsedBy    = "used-by"
	TabExposure  = "exposure"
)

// Target is the object a detail panel shows.
type Target struct {
	Kind resource.Kind
	Ref  resource.Ref
	Row  render.Row
	// Columns describe Row.Cells, index by index.
	Columns []render.Column
	// Pseudo is true for rows that are not API objects (containers).
	Pseudo bool
	// Owner is the pod of a container row (Pseudo).
	Owner resource.Ref
	Valid bool
}

func (t Target) same(o Target) bool {
	return t.Valid == o.Valid && t.Ref == o.Ref && t.Row.UID == o.Row.UID
}

// Tab is a detail-panel tab contribution.
type Tab interface {
	ID() string
	Title() string
	Source() contrib.Source
	Applies(t Target) bool
	New(env *Env) TabInstance
}

// TabInstance is one tab inside one panel.
type TabInstance interface {
	// SetTarget is called when the selection or the object changes. active
	// tells whether the tab is visible: hidden tabs stay lazy.
	SetTarget(t Target, changed, active bool) tea.Cmd
	// Activate is called when the tab becomes visible.
	Activate() tea.Cmd
	Update(msg tea.Msg) tea.Cmd
	HandleKey(msg tea.KeyPressMsg) (bool, tea.Cmd)
	HandleMouse(msg tea.MouseMsg) tea.Cmd
	View(w, h int, focused bool) string
	// Status is shown in the bottom border (scroll position…).
	Status() string
	KeyHelp() []key.Binding
	Busy() bool
	Close()
}

// TabRegistry holds the tab contributions, in display order: static tabs,
// then the tabs of providers (contributions that depend on the target, such
// as the engine's eng.DetailTabs).
type TabRegistry struct {
	tabs      []Tab
	providers []TabProvider
}

// TabProvider returns tabs contributed for a target, computed when the
// panel draws (cache reads only).
type TabProvider func(env *Env, tg Target) []Tab

// RegisterProvider adds a provider of dynamic tabs.
func (r *TabRegistry) RegisterProvider(p TabProvider) { r.providers = append(r.providers, p) }

// For returns the tabs applying to a target: static tabs first, then the
// providers' tabs. For a custom resource it is the other way around: Vigie
// knows nothing of it but its fields, the plugin does.
func (r *TabRegistry) For(env *Env, tg Target) []Tab {
	var out []Tab
	for _, t := range r.tabs {
		if t.Applies(tg) {
			out = append(out, t)
		}
	}
	var contributed []Tab
	for _, p := range r.providers {
		for _, t := range p(env, tg) {
			if t.Applies(tg) {
				contributed = append(contributed, t)
			}
		}
	}
	if tg.Kind.CRD {
		return append(contributed, out...)
	}
	return append(out, contributed...)
}

// lookup finds a tab by ID among the static tabs and the target's tabs.
func (r *TabRegistry) lookup(env *Env, tg Target, id string) (Tab, bool) {
	for _, t := range r.tabs {
		if t.ID() == id {
			return t, true
		}
	}
	for _, p := range r.providers {
		for _, t := range p(env, tg) {
			if t.ID() == id {
				return t, true
			}
		}
	}
	return nil, false
}

// Register adds (or replaces, by ID) a tab.
func (r *TabRegistry) Register(t Tab) {
	for i, cur := range r.tabs {
		if cur.ID() == t.ID() {
			r.tabs[i] = t
			return
		}
	}
	r.tabs = append(r.tabs, t)
}

// All returns the tabs in order.
func (r *TabRegistry) All() []Tab { return slices.Clone(r.tabs) }

// DefaultTabs returns the registry of built-in tabs.
func DefaultTabs() *TabRegistry {
	r := &TabRegistry{}
	r.Register(simpleTab{id: TabDetails, title: "Details", mk: func(e *Env) TabInstance { return &detailsTab{env: e, id: e.NewID()} }})
	r.Register(simpleTab{id: TabYAML, title: "YAML", apiOnly: true, mk: func(e *Env) TabInstance { return &yamlTab{env: e} }})
	r.Register(simpleTab{id: TabDescribe, title: "Describe", apiOnly: true, mk: func(e *Env) TabInstance { return &describeTab{env: e, id: e.NewID()} }})
	r.Register(simpleTab{id: TabEvents, title: "Events", apiOnly: true, mk: func(e *Env) TabInstance { return newEventsTab(e) }})
	r.Register(simpleTab{id: TabLogs, title: "Logs",
		applies: func(tg Target) bool { _, ok := logRequest(tg); return ok || !tg.Valid },
		mk:      func(e *Env) TabInstance { return newLogsTab(e) }})
	r.Register(simpleTab{id: TabRevisions, title: "Revisions",
		applies: isRevisionTarget,
		mk:      func(e *Env) TabInstance { return newRevisionsTab(e) }})
	r.Register(simpleTab{id: TabSecurity, title: "Security", apiOnly: true, mk: func(e *Env) TabInstance { return newSecurityTab(e) }})
	r.Register(simpleTab{id: TabUsedBy, title: "Used by",
		applies: isUsedByTarget,
		mk:      func(e *Env) TabInstance { return newUsedByTab(e) }})
	r.Register(simpleTab{id: TabExposure, title: "Exposure",
		applies: isExposureTarget,
		mk:      func(e *Env) TabInstance { return newExposureTab(e) }})
	r.RegisterProvider(contribTabs)
	return r
}

type simpleTab struct {
	id, title string
	apiOnly   bool
	applies   func(Target) bool
	mk        func(*Env) TabInstance
}

func (t simpleTab) ID() string             { return t.id }
func (t simpleTab) Title() string          { return t.title }
func (t simpleTab) Source() contrib.Source { return contrib.Builtin }
func (t simpleTab) Applies(tg Target) bool {
	if t.applies != nil {
		return t.applies(tg)
	}
	return !t.apiOnly || !tg.Pseudo
}
func (t simpleTab) New(e *Env) TabInstance { return t.mk(e) }

// Optional TabInstance interfaces.
type (
	// tabDeactivator is told when its tab is hidden (another tab, another
	// view on top): streams stop, revealed secrets are masked again.
	tabDeactivator interface{ Deactivate() }
	// tabCapturer has a text input that may take every key.
	tabCapturer interface{ Capturing() bool }
	// tabClaimer uses keys the root treats as global.
	tabClaimer interface {
		ClaimsKey(msg tea.KeyPressMsg) bool
	}
)

// ansiStripPad removes styles and pads to w, for lines re-styled as a whole.
func ansiStripPad(s string, w int) string { return textutil.Pad(ansi.Strip(s), w, false, "") }

// noSelection renders the empty state of a tab.
func noSelection(env *Env, w, h int) string {
	return textutil.Fit("\n"+env.Theme.S.Muted.Render(textutil.Center("No selection", w)), w, h)
}

// ---- Details ---------------------------------------------------------------

type detailsTab struct {
	env     *Env
	id      int
	secrets secretState
	keys    []string // secret key of each item ("" for links)
	target  Target
	details render.Details
	err     error
	scroll  scrollText
	links   []int // line index of each link field
	linkRef []resource.Ref
	sel     int // selected link, -1 none
	width   int
	use     usage
	// viewed is set when the tab is drawn: the next tick re-reads the
	// metrics only if it was (no polling of hidden panels).
	viewed bool
}

func (t *detailsTab) SetTarget(tg Target, changed, active bool) tea.Cmd {
	t.target = tg
	if changed {
		t.sel = -1
		t.scroll.offset = 0
		t.secrets.mask()
	}
	t.load()
	return nil
}

// Deactivate masks revealed secret values when the tab is hidden.
func (t *detailsTab) Deactivate() { t.secrets.mask() }

func (t *detailsTab) load() {
	t.details, t.err = render.Details{}, nil
	t.use.load(t.env, t.target)
	if !t.target.Valid {
		return
	}
	if !t.target.Pseudo {
		t.details, t.err = t.env.Engine.Details(t.target.Ref)
	}
	if len(t.details.Sections) == 0 {
		t.details = summaryFromRow(t.target)
	}
}

// summaryFromRow builds details from the row's cells when the engine has
// none (CRDs, containers): one field per column.
func summaryFromRow(tg Target) render.Details {
	sec := render.Section{Title: "Summary"}
	for i, c := range tg.Columns {
		if i >= len(tg.Row.Cells) {
			break
		}
		cell := tg.Row.Cells[i]
		v := cell.Text
		if c.Type == render.ColumnAge {
			continue
		}
		if cell.Pending {
			v = "…"
		}
		sec.Fields = append(sec.Fields, render.Field{Key: titleCase(c.Title), Value: v, Health: cell.Health, Attr: cell.Attr})
	}
	if tg.Row.Namespace != "" {
		sec.Fields = append([]render.Field{{Key: "Namespace", Value: tg.Row.Namespace}}, sec.Fields...)
	}
	return render.Details{Sections: []render.Section{sec}}
}

func titleCase(s string) string {
	s = strings.ToLower(s)
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func (t *detailsTab) Activate() tea.Cmd { t.load(); return nil }
func (t *detailsTab) Update(msg tea.Msg) tea.Cmd {
	if _, tick := msg.(TickMsg); tick {
		if t.viewed && t.use.applies {
			t.use.load(t.env, t.target)
		}
		t.viewed = false
	}
	return t.secrets.update(t.id, msg)
}

// selectedKey is the secret key under the cursor ("" when none).
func (t *detailsTab) selectedKey() string {
	if t.sel >= 0 && t.sel < len(t.keys) {
		return t.keys[t.sel]
	}
	return ""
}

// ClaimsKey implements tabClaimer: "c" copies the selected secret key.
func (t *detailsTab) ClaimsKey(msg tea.KeyPressMsg) bool {
	return t.selectedKey() != "" && key.Matches(msg, t.env.Keys.LogCopy, t.env.Keys.Reveal)
}

func (t *detailsTab) HandleKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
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
	case t.selectedKey() != "" && key.Matches(msg, km.Reveal, km.Enter):
		k := t.selectedKey()
		if t.secrets.shown(k) && key.Matches(msg, km.Enter) {
			t.secrets.hide(k)
			return true, nil
		}
		return true, t.secrets.reveal(t.env, t.id, t.target.Ref, k)
	case t.selectedKey() != "" && key.Matches(msg, km.LogCopy):
		return true, copySecret(t.env, t.target, t.selectedKey())
	case key.Matches(msg, km.Enter) && t.sel >= 0 && t.sel < len(t.linkRef):
		return true, followLink(t.env, t.linkRef[t.sel])
	}
	return t.scroll.HandleKey(msg, km), nil
}

func (t *detailsTab) reveal() {
	line := t.links[t.sel]
	if line < t.scroll.offset {
		t.scroll.offset = line
	}
	if h := max(1, t.scroll.height); line >= t.scroll.offset+h {
		t.scroll.offset = line - h + 1
	}
}

// followLink opens the list of the linked object's kind with it selected.
//
// ServiceAccounts (a pod's service account, a binding's subjects) open the
// subject view instead: what matters about them is what they can do.
func followLink(env *Env, ref resource.Ref) tea.Cmd {
	switch {
	case ref.Kind == resource.ServiceAccounts.ID():
		return msgs.Cmd(msgs.OpenSubject{Subject: rbac.ServiceAccount(ref.Namespace, ref.Name)})
	case ref.Kind == resource.SubjectUser:
		return msgs.Cmd(msgs.OpenSubject{Subject: rbac.User(ref.Name)})
	case ref.Kind == resource.SubjectGroup:
		return msgs.Cmd(msgs.OpenSubject{Subject: rbac.Group(ref.Name)})
	}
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
		SelectNamespace: ref.Namespace, Select: ref.Name,
	})
}

func (t *detailsTab) HandleMouse(msg tea.MouseMsg) tea.Cmd {
	if c, ok := msg.(tea.MouseClickMsg); ok {
		line := t.scroll.offset + c.Y
		for i, l := range t.links {
			if l == line {
				if t.sel == i {
					if k := t.keys[i]; k != "" {
						return t.secrets.reveal(t.env, t.id, t.target.Ref, k)
					}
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

func (t *detailsTab) View(w, h int, focused bool) string {
	if !t.target.Valid {
		return noSelection(t.env, w, h)
	}
	th := t.env.Theme
	s := &th.S
	t.viewed = true
	keyW := t.use.keyWidth()
	for _, sec := range t.details.Sections {
		for _, f := range sec.Fields {
			keyW = max(keyW, textutil.Width(f.Key))
		}
	}
	keyW = min(keyW+1, max(8, w/3))
	var lines []string
	t.links, t.linkRef, t.keys = t.links[:0], t.linkRef[:0], t.keys[:0]
	if t.err != nil {
		lines = append(lines, s.Danger.Render(th.Icons.Error+" "+t.err.Error()), "")
	}
	lines = append(lines, t.use.lines(th, keyW, w)...)
	for si, sec := range t.details.Sections {
		if si > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, s.Accent.Bold(true).Render(sec.Title))
		for _, f := range sec.Fields {
			if f.SecretKey && !t.target.Pseudo {
				lines = t.secretField(lines, f, keyW, w, focused)
				continue
			}
			valW := max(4, w-keyW-2)
			val := f.Value
			prefix := ""
			if f.Health != render.HealthUnknown {
				prefix = th.HealthBadge(f.Health) + " "
				valW -= 2
			}
			st := th.CellStyle(f.Health, f.Attr)
			isLink := f.Link != nil
			if isLink {
				st = st.Underline(true)
				if f.Health == render.HealthUnknown && !f.Attr.Has(render.AttrCode) {
					st = st.Foreground(th.Accent)
				}
			}
			wrapped := textutil.Wrap(val, valW)
			if len(wrapped) == 0 {
				wrapped = []string{""}
			}
			for i, part := range wrapped {
				k := ""
				if i == 0 {
					k = f.Key
				}
				line := s.Muted.Render(textutil.Pad(k, keyW, false, th.Icons.Ellipsis)) + "  "
				if i == 0 {
					line += prefix
				} else if prefix != "" {
					line += "  "
				}
				line += st.Render(part)
				if isLink && i == len(wrapped)-1 {
					line += s.Faint.Render(" " + th.Icons.Link)
				}
				if isLink && i == 0 {
					t.links = append(t.links, len(lines))
					t.linkRef = append(t.linkRef, *f.Link)
					t.keys = append(t.keys, "")
					if focused && t.sel == len(t.links)-1 {
						line = s.Selected.Render(ansiStripPad(line, w))
					}
				}
				lines = append(lines, line)
			}
		}
	}
	t.scroll.SetLines(lines, true)
	t.width = w
	return t.scroll.View(th, w, h)
}

func (t *detailsTab) Status() string { return t.scroll.Position() }

func (t *detailsTab) KeyHelp() []key.Binding {
	km := t.env.Keys
	if k := t.selectedKey(); k != "" {
		reveal := withDesc(km.Reveal, "reveal "+k)
		if t.secrets.shown(k) {
			reveal = key.NewBinding(key.WithKeys("enter"), key.WithHelp(km.Label("enter"), "hide"))
		}
		return []key.Binding{reveal, withDesc(km.LogCopy, "copy value"), km.Down}
	}
	if len(t.links) > 0 {
		return []key.Binding{key.NewBinding(key.WithKeys("enter"), key.WithHelp(km.Label("enter"), "follow link")), km.Down}
	}
	return []key.Binding{km.Down, km.Up}
}
func (t *detailsTab) Busy() bool { return t.secrets.loading != "" }
func (t *detailsTab) Close()     { t.secrets.mask() }

// ---- YAML -------------------------------------------------------------------

type yamlTab struct {
	env    *Env
	target Target
	key    string // uid/rv/theme of the highlighted text
	err    error
	scroll scrollText
}

func (t *yamlTab) SetTarget(tg Target, changed, active bool) tea.Cmd {
	t.target = tg
	if changed {
		t.scroll.offset = 0
	}
	if active {
		t.load()
	}
	return nil
}

func (t *yamlTab) load() {
	if !t.target.Valid {
		return
	}
	k := fmt.Sprintf("%s/%s/%s", t.target.Row.UID, t.target.Row.ResourceVersion, t.env.Theme.Name)
	if k == t.key {
		return
	}
	t.key = k
	y, err := t.env.Engine.YAML(t.target.Ref)
	t.err = err
	if err != nil {
		t.scroll.SetLines(nil, false)
		return
	}
	t.scroll.numbers = true
	t.scroll.SetLines(highlightYAML(t.env.Theme, y), true)
}

func (t *yamlTab) Activate() tea.Cmd      { t.load(); return nil }
func (t *yamlTab) Update(tea.Msg) tea.Cmd { return nil }
func (t *yamlTab) HandleKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	return t.scroll.HandleKey(msg, t.env.Keys), nil
}
func (t *yamlTab) HandleMouse(msg tea.MouseMsg) tea.Cmd { t.scroll.HandleMouse(msg); return nil }
func (t *yamlTab) View(w, h int, _ bool) string {
	if !t.target.Valid {
		return noSelection(t.env, w, h)
	}
	t.load()
	if t.err != nil {
		return textutil.Fit(t.env.Theme.S.Danger.Render(t.env.Theme.Icons.Error+" "+t.err.Error()), w, h)
	}
	return t.scroll.View(t.env.Theme, w, h)
}
func (t *yamlTab) Status() string { return t.scroll.Position() }
func (t *yamlTab) KeyHelp() []key.Binding {
	return []key.Binding{t.env.Keys.Down, t.env.Keys.PageDown}
}
func (t *yamlTab) Busy() bool { return false }
func (t *yamlTab) Close()     {}

// ---- Describe ---------------------------------------------------------------

// describeMsg carries the result of an asynchronous Describe.
type describeMsg struct {
	tab     int
	seq     int
	session uint64
	uid     string
	text    string
	err     error
}

type describeTab struct {
	env     *Env
	id      int
	target  Target
	seq     int
	cancel  context.CancelFunc
	loading bool
	loaded  string
	err     error
	scroll  scrollText
}

func (t *describeTab) SetTarget(tg Target, changed, active bool) tea.Cmd {
	t.target = tg
	if changed {
		t.stop()
		t.loaded = ""
		t.err = nil
		t.scroll.SetLines(nil, false)
	}
	if active {
		return t.start()
	}
	return nil
}

func (t *describeTab) stop() {
	if t.cancel != nil {
		t.cancel()
		t.cancel = nil
	}
	t.loading = false
}

// start launches Describe in a command; a newer selection cancels it.
func (t *describeTab) start() tea.Cmd {
	if !t.target.Valid || t.loading || (t.loaded == string(t.target.Row.UID) && t.loaded != "") {
		return nil
	}
	t.stop()
	t.seq++
	ctx, cancel := context.WithCancel(t.env.Ctx)
	t.cancel = cancel
	t.loading = true
	eng, ref, seq, id, sid, uid := t.env.Engine, t.target.Ref, t.seq, t.id, t.env.Session.ID, string(t.target.Row.UID)
	run := func() tea.Msg {
		text, err := eng.Describe(ctx, ref)
		return describeMsg{tab: id, seq: seq, session: sid, uid: uid, text: text, err: err}
	}
	return tea.Batch(run, msgs.Cmd(msgs.Spin{}))
}

func (t *describeTab) Activate() tea.Cmd { return t.start() }

func (t *describeTab) Update(msg tea.Msg) tea.Cmd {
	m, ok := msg.(describeMsg)
	if !ok || m.tab != t.id || m.seq != t.seq || m.session != t.env.Session.ID {
		return nil // stale: another selection, or another session
	}
	t.loading = false
	t.cancel = nil
	if m.err != nil {
		if !strings.Contains(m.err.Error(), context.Canceled.Error()) {
			t.err = m.err
		}
		return nil
	}
	t.err = nil
	t.loaded = m.uid
	lines := strings.Split(strings.TrimRight(m.text, "\n"), "\n")
	s := &t.env.Theme.S
	for i, l := range lines {
		// Highlight "Key:" prefixes of describe output.
		if k, rest, ok := strings.Cut(l, ":"); ok && !strings.HasPrefix(l, " ") && !strings.Contains(k, " ") {
			lines[i] = s.Muted.Render(k+":") + rest
		}
	}
	t.scroll.SetLines(lines, false)
	return nil
}

func (t *describeTab) HandleKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	return t.scroll.HandleKey(msg, t.env.Keys), nil
}
func (t *describeTab) HandleMouse(msg tea.MouseMsg) tea.Cmd { t.scroll.HandleMouse(msg); return nil }
func (t *describeTab) View(w, h int, _ bool) string {
	th := t.env.Theme
	switch {
	case !t.target.Valid:
		return noSelection(t.env, w, h)
	case t.loading:
		return textutil.Fit("\n"+th.S.Muted.Render(textutil.Center(t.env.SpinnerFrame()+" Describing "+t.target.Ref.Name+"…", w)), w, h)
	case t.err != nil:
		return textutil.Fit(strings.Join(textutil.Wrap(th.Icons.Error+" "+t.err.Error(), w), "\n"), w, h)
	}
	return t.scroll.View(th, w, h)
}
func (t *describeTab) Status() string { return t.scroll.Position() }
func (t *describeTab) KeyHelp() []key.Binding {
	return []key.Binding{t.env.Keys.Down, t.env.Keys.PageDown}
}
func (t *describeTab) Busy() bool { return t.loading }
func (t *describeTab) Close()     { t.stop() }

// ---- Events -----------------------------------------------------------------

type eventsTab struct {
	env    *Env
	target Target
	table  table.Model
	n      int
}

func newEventsTab(e *Env) *eventsTab {
	t := &eventsTab{env: e, table: table.New(e.Theme, e.Now)}
	t.table.SetEmptyText("No events for this object")
	return t
}

func (t *eventsTab) SetTarget(tg Target, changed, active bool) tea.Cmd {
	t.target = tg
	if active || changed {
		t.load()
	}
	return nil
}

func (t *eventsTab) load() {
	if !t.target.Valid {
		t.table.SetData(nil, nil)
		return
	}
	snap := t.env.Engine.Events(t.target.Ref)
	t.n = len(snap.Rows)
	t.table.SetData(snap.Columns, snap.Rows)
}

func (t *eventsTab) Activate() tea.Cmd      { t.load(); return nil }
func (t *eventsTab) Update(tea.Msg) tea.Cmd { return nil }
func (t *eventsTab) HandleKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	return t.table.HandleKey(msg, t.env.Keys), nil
}
func (t *eventsTab) HandleMouse(msg tea.MouseMsg) tea.Cmd {
	t.table.HandleMouse(msg, msg.Mouse().Y)
	return nil
}
func (t *eventsTab) View(w, h int, focused bool) string {
	if !t.target.Valid {
		return noSelection(t.env, w, h)
	}
	t.table.SetSize(w, h)
	t.table.SetFocused(focused)
	return t.table.View()
}
func (t *eventsTab) Status() string {
	if t.n == 0 {
		return ""
	}
	return fmt.Sprintf("%d events", t.n)
}
func (t *eventsTab) KeyHelp() []key.Binding { return []key.Binding{t.env.Keys.Down} }
func (t *eventsTab) Busy() bool             { return false }
func (t *eventsTab) Close()                 {}
