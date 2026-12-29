package views

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security/rbac"
	"github.com/theo-mrn/vigie/internal/tui/components/input"
	"github.com/theo-mrn/vigie/internal/tui/components/panel"
	"github.com/theo-mrn/vigie/internal/tui/components/table"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/keys"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
)

// source is where a list gets its rows.
type source interface {
	load(e engine.Engine) engine.Snapshot
	subscribe(e engine.Engine) (<-chan engine.Change, func())
	crumb() string
	kind() resource.Kind
	allNamespaces() bool
}

// mixedSource is implemented by sources whose rows are of different kinds
// (the problems view): the kind of a row comes from the source.
type mixedSource interface {
	rowKind(e engine.Engine, r render.Row) (resource.Kind, bool)
}

// polledSource is implemented by sources without change notifications:
// the list reloads them on the root's one-second tick.
type polledSource interface {
	polled()
}

// decoratedSource is implemented by sources that add a summary to the
// title and their own empty text.
type decoratedSource interface {
	badge(env *Env) string
	emptyText(env *Env) string
}

type querySource struct{ q engine.Query }

func (s querySource) load(e engine.Engine) engine.Snapshot { return e.List(s.q) }
func (s querySource) subscribe(e engine.Engine) (<-chan engine.Change, func()) {
	return e.Subscribe(s.q)
}
func (s querySource) crumb() string {
	if s.q.Title != "" {
		return s.q.Title
	}
	return s.q.Kind.Title()
}
func (s querySource) kind() resource.Kind { return s.q.Kind }
func (s querySource) allNamespaces() bool {
	return s.q.Kind.Namespaced && s.q.Namespace == engine.AllNamespaces
}

type containersSource struct {
	pod     resource.Ref
	podKind resource.Kind
}

func (s containersSource) load(e engine.Engine) engine.Snapshot { return e.Containers(s.pod) }
func (s containersSource) subscribe(e engine.Engine) (<-chan engine.Change, func()) {
	return e.Subscribe(engine.Query{Kind: s.podKind, Namespace: s.pod.Namespace})
}
func (s containersSource) crumb() string       { return "po/" + s.pod.Name }
func (s containersSource) kind() resource.Kind { return resource.Kind{} }
func (s containersSource) allNamespaces() bool { return false }

// changeMsg is a notification from the engine for one list.
type changeMsg struct {
	view   int
	change engine.Change
}

// refreshMsg is the throttled redraw of one list.
type refreshMsg struct{ view int }

const (
	focusList = iota
	focusPanel
)

// ListView shows the table of a query (or of a pod's containers) and the
// detail panel of the selected row.
type ListView struct {
	env   *Env
	id    int
	src   source
	title string

	table     table.Model
	panel     *DetailPanel
	focus     int
	filter    input.Model
	filtering bool

	snapKind  resource.Kind
	synced    bool
	forbidden bool
	err       error
	loaded    bool

	ch      <-chan engine.Change
	unsub   func()
	done    chan struct{}
	last    time.Time
	pending bool

	selectNS, selectName string

	listRect, panelRect rect
	// grip is the border that resizes the split; lastW/lastH the size of
	// the last frame (keyboard resize, drag math).
	grip         rect
	lastW, lastH int
	dragging     bool
	grabOff      int
}

// NewListView returns a list for a query.
func NewListView(env *Env, q engine.Query) *ListView {
	return newList(env, querySource{q: q}, q.Kind.Title())
}

// NewContainersView returns the containers of a pod.
func NewContainersView(env *Env, pod resource.Ref, podKind resource.Kind) *ListView {
	return newList(env, containersSource{pod: pod, podKind: podKind}, "Containers")
}

func newList(env *Env, src source, title string) *ListView {
	v := &ListView{env: env, id: env.NewID(), src: src, title: title}
	v.table = table.New(env.Theme, env.Now)
	v.table.SetAllNamespaces(src.allNamespaces())
	v.table.SetWide(env.Wide)
	v.table.SetEmptyText("No " + strings.ToLower(title))
	v.panel = NewDetailPanel(env)
	v.filter = input.New(env.Theme, "/ ", "fuzzy filter · l:app=api for labels")
	return v
}

// SelectAfterLoad selects an object by name once the rows arrive.
func (v *ListView) SelectAfterLoad(ns, name string) {
	v.selectNS, v.selectName = ns, name
	if v.loaded {
		v.applySelect()
	}
}

func (v *ListView) applySelect() {
	if v.selectName != "" && v.table.SelectName(v.selectNS, v.selectName) {
		v.selectNS, v.selectName = "", ""
	}
}

// ID implements View.
func (v *ListView) ID() int { return v.id }

// Title implements View: the breadcrumb label.
func (v *ListView) Title() string { return v.src.crumb() }

// Kind returns the kind listed (zero for containers).
func (v *ListView) Kind() resource.Kind { return v.src.kind() }

// kindOf is the kind of a row: the list's, or the row's own in a mixed
// list.
func (v *ListView) kindOf(r render.Row) resource.Kind {
	if ms, ok := v.src.(mixedSource); ok {
		if k, ok := ms.rowKind(v.env.Engine, r); ok {
			return k
		}
		return resource.Kind{}
	}
	return v.src.kind()
}

// selectedKind is the kind of the selected row (the list's kind when
// nothing is selected).
func (v *ListView) selectedKind() resource.Kind {
	if r, ok := v.table.Selected(); ok {
		return v.kindOf(r)
	}
	if _, ok := v.src.(mixedSource); ok {
		return resource.Kind{}
	}
	return v.src.kind()
}

func (v *ListView) isContainers() bool {
	_, ok := v.src.(containersSource)
	return ok
}

// Query returns the query of the list (ok false for containers).
func (v *ListView) Query() (engine.Query, bool) {
	if qs, ok := v.src.(querySource); ok {
		return qs.q, true
	}
	return engine.Query{}, false
}

// Table exposes the table (tests).
func (v *ListView) Table() *table.Model { return &v.table }

// Panel exposes the detail panel (tests).
func (v *ListView) Panel() *DetailPanel { return v.panel }

// Capturing implements View.
func (v *ListView) Capturing() bool {
	return v.filtering || (v.focus == focusPanel && v.panel.Capturing())
}

// ClaimsKey implements KeyClaimer: the focused tab may use global keys
// (n/N in the logs tab, c to copy a secret value).
func (v *ListView) ClaimsKey(msg tea.KeyPressMsg) bool {
	return v.focus == focusPanel && v.panelVisible() && v.panel.ClaimsKey(msg)
}

// SetInitialTab shows a detail tab from the start (security overview →
// object, with its Security tab open).
func (v *ListView) SetInitialTab(id string) {
	v.panel.active, v.panel.chosen = id, true
	v.env.Layout.Collapsed = false
	if v.env.Layout.Zoom == ZoomList {
		v.env.Layout.Zoom = ZoomNone
	}
}

// Suspend is called when another view is pushed on top: streams stop and
// revealed secrets are masked.
func (v *ListView) Suspend() { v.panel.Suspend() }

// Resume is called when the view is on top again.
func (v *ListView) Resume() tea.Cmd { return v.panel.Resume() }

// Busy implements View.
func (v *ListView) Busy() bool {
	return (!v.synced && !v.forbidden && v.err == nil) || v.panel.Busy()
}

// Selection implements View.
func (v *ListView) Selection() Selection {
	k := v.selectedKind()
	sel := Selection{Kind: k, HasKind: k.GVR.Resource != ""}
	if r, ok := v.table.Selected(); ok {
		ref := r.Ref(k)
		sel.Current = &ref
	}
	if marked := v.table.Marked(); len(marked) > 0 {
		for _, r := range marked {
			// A bulk action applies to one kind: in a mixed list, the
			// marked rows of the selected row's kind.
			if mk := v.kindOf(r); mk.ID() == k.ID() {
				sel.Refs = append(sel.Refs, r.Ref(k))
			}
		}
		return sel
	}
	if r, ok := v.table.Selected(); ok {
		sel.Refs = []resource.Ref{r.Ref(k)}
	}
	return sel
}

// ClearMarks unmarks every row (after a bulk action).
func (v *ListView) ClearMarks() { v.table.ClearMarks() }

// Init implements View: first load from cache and subscription.
func (v *ListView) Init() tea.Cmd {
	v.done = make(chan struct{})
	v.ch, v.unsub = v.src.subscribe(v.env.Engine)
	cmd := v.reload()
	return tea.Batch(cmd, v.wait())
}

// Close implements View.
func (v *ListView) Close() {
	if v.done != nil {
		select {
		case <-v.done:
		default:
			close(v.done)
		}
	}
	if v.unsub != nil {
		v.unsub()
		v.unsub = nil
	}
	v.panel.Close()
}

// wait reads the next change notification; it is re-armed after each one.
func (v *ListView) wait() tea.Cmd {
	ch, done, id := v.ch, v.done, v.id
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		select {
		case c, ok := <-ch:
			if !ok {
				return nil
			}
			return changeMsg{view: id, change: c}
		case <-done:
			return nil
		}
	}
}

// reload re-reads the rows from the engine cache.
func (v *ListView) reload() tea.Cmd {
	snap := v.src.load(v.env.Engine)
	if snap.SessionID != 0 && snap.SessionID != v.env.Session.ID {
		return nil // the engine already serves another session: wait for the switch
	}
	v.last = time.Now()
	v.snapKind = snap.Kind
	v.synced, v.forbidden, v.err = snap.Synced, snap.Forbidden, snap.Err
	if ds, ok := v.src.(decoratedSource); ok {
		v.table.SetEmptyText(ds.emptyText(v.env))
	}
	v.table.SetCustom(snap.Kind.CRD)
	if text := v.elsewhere(snap); text != "" {
		v.table.SetEmptyText(text)
	}
	v.table.SetData(snap.Columns, snap.Rows)
	if snap.Synced && !snap.Forbidden && snap.Err == nil {
		v.loaded = true
		v.applySelect()
	}
	cmd := v.syncPanel()
	if v.Busy() {
		return tea.Batch(cmd, msgs.Cmd(msgs.Spin{}))
	}
	return cmd
}

// elsewhere is the text of an empty list, with the namespaces that do have
// objects of the kind ("" when the list is not empty, or not a plain one).
func (v *ListView) elsewhere(snap engine.Snapshot) string {
	q, ok := v.Query()
	if !ok || !snap.Synced || len(snap.Rows) > 0 || !q.Kind.Namespaced || q.Namespace == engine.AllNamespaces ||
		q.LabelSelector != "" || q.OwnerUID != "" || q.NodeName != "" {
		return ""
	}
	text := "No " + strings.ToLower(v.title) + " in " + q.Namespace
	counts, _ := v.env.Engine.CountByNamespace(q.Kind)
	names := slices.SortedFunc(maps.Keys(counts), func(a, b string) int {
		return cmp.Or(cmp.Compare(counts[b], counts[a]), cmp.Compare(a, b))
	})
	if len(names) == 0 {
		return text
	}
	more := ""
	if n := len(names) - 3; n > 0 {
		names, more = names[:3], fmt.Sprintf(" +%d", n)
	}
	return text + "\nFound in " + strings.Join(names, ", ") + more + " (" + v.env.Keys.Namespace.Help().Key + " to switch)"
}

// syncPanel points the detail panel at the selected row.
func (v *ListView) syncPanel() tea.Cmd {
	tg := Target{}
	if r, ok := v.table.Selected(); ok {
		k := v.kindOf(r)
		tg = Target{Kind: k, Row: r, Columns: v.table.SourceColumns(), Valid: k.GVR.Resource != "" || v.isContainers()}
		if cs, isC := v.src.(containersSource); isC {
			tg.Pseudo = true
			tg.Owner = cs.pod
			tg.Ref = resource.Ref{Kind: "containers", Namespace: cs.pod.Namespace, Name: r.Name}
		} else {
			tg.Ref = r.Ref(k)
		}
	}
	return v.panel.SetTarget(tg)
}

// Update implements View.
func (v *ListView) Update(msg tea.Msg) (View, tea.Cmd) {
	cmd := v.update(msg)
	return v, cmd
}

func (v *ListView) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case changeMsg:
		if msg.view != v.id {
			return nil
		}
		if msg.change.SessionID != v.env.Session.ID {
			return v.wait() // stale session: ignore, keep listening
		}
		elapsed := time.Since(v.last)
		if elapsed >= v.env.Refresh {
			return tea.Batch(v.reload(), v.wait())
		}
		if v.pending {
			return v.wait()
		}
		v.pending = true
		id := v.id
		tick := tea.Tick(v.env.Refresh-elapsed, func(time.Time) tea.Msg { return refreshMsg{view: id} })
		return tea.Batch(tick, v.wait())
	case refreshMsg:
		if msg.view != v.id {
			return nil
		}
		v.pending = false
		return v.reload()
	case TickMsg:
		if _, ok := v.src.(polledSource); ok {
			return tea.Batch(v.reload(), v.panel.Update(msg))
		}
	case tea.KeyPressMsg:
		return v.handleKey(msg)
	case msgs.ShowTab:
		cmd := v.showTab(msg.ID)
		if msg.Focus {
			v.focus = focusPanel
			v.env.Layout.Zoom = ZoomPanel
		}
		return cmd
	case tea.MouseMsg:
		return v.handleMouse(msg)
	case tea.PasteMsg:
		if !v.filtering && v.focus == focusPanel && v.panel.Capturing() {
			return v.panel.Update(msg)
		}
		if v.filtering && v.filter.Update(msg) {
			v.table.SetFilter(v.filter.Value())
			return v.syncPanel()
		}
		return nil
	}
	return v.panel.Update(msg)
}

func (v *ListView) panelVisible() bool {
	return !v.env.Layout.Collapsed || v.env.Layout.Zoom == ZoomPanel
}

func (v *ListView) handleKey(msg tea.KeyPressMsg) tea.Cmd {
	km := v.env.Keys
	if v.filtering {
		switch msg.String() {
		case "esc":
			v.filtering = false
			v.filter.Reset()
			v.table.SetFilter("")
			return v.syncPanel()
		case "enter":
			v.filtering = false
			return nil
		case "down", "up", "ctrl+n", "ctrl+p":
			if msg.String() == "down" || msg.String() == "ctrl+n" {
				v.table.MoveDown(1)
			} else {
				v.table.MoveUp(1)
			}
			return v.syncPanel()
		}
		if v.filter.Update(msg) {
			v.table.SetFilter(v.filter.Value())
			return v.syncPanel()
		}
		return nil
	}

	// A text input in the focused tab (logs search) takes every key.
	if v.focus == focusPanel && v.panel.Capturing() {
		_, cmd := v.panel.HandleKey(msg)
		return cmd
	}

	// Panel-level keys, whichever side has focus.
	switch {
	case key.Matches(msg, km.NextPanel):
		if v.focus == focusList {
			if v.env.Layout.Collapsed {
				v.env.Layout.Collapsed = false
			}
			v.focus = focusPanel
			if v.env.Layout.Zoom == ZoomList {
				v.env.Layout.Zoom = ZoomPanel
			}
		} else {
			v.focus = focusList
			if v.env.Layout.Zoom == ZoomPanel {
				v.env.Layout.Zoom = ZoomList
			}
		}
		return nil
	case key.Matches(msg, km.Collapse):
		v.env.Layout.Collapsed = !v.env.Layout.Collapsed
		v.env.Layout.Zoom = ZoomNone
		if v.env.Layout.Collapsed {
			v.focus = focusList
		}
		return nil
	case key.Matches(msg, km.Fullscreen):
		if v.env.Layout.Zoom != ZoomNone {
			v.env.Layout.Zoom = ZoomNone
		} else if v.focus == focusPanel {
			v.env.Layout.Zoom = ZoomPanel
		} else {
			v.env.Layout.Zoom = ZoomList
		}
		return nil
	case key.Matches(msg, km.SplitShrink):
		return v.resize(-1)
	case key.Matches(msg, km.SplitGrow):
		return v.resize(1)
	case key.Matches(msg, km.SplitReset):
		v.env.Layout.Reset()
		return msgs.Cmd(msgs.LayoutChanged{})
	case key.Matches(msg, km.SplitToggle):
		v.env.Layout.ToggleOrientation(v.lastW, v.lastH)
		if v.env.Layout.Zoom != ZoomNone {
			v.env.Layout.Zoom = ZoomNone
		}
		return msgs.Cmd(msgs.LayoutChanged{})
	case key.Matches(msg, km.YAML):
		return v.showTab(TabYAML)
	case key.Matches(msg, km.Logs) && !v.hasActionKey(msg):
		return v.openLogs()
	case key.Matches(msg, km.Scan) && v.panel.Active() == TabSecurity && v.panelVisible():
		_, cmd := v.panel.HandleKey(msg)
		return cmd
	case key.Matches(msg, km.Security):
		cmd := v.showTab(TabSecurity)
		if v.panel.Active() == TabSecurity {
			v.focus = focusPanel
			v.env.Layout.Zoom = ZoomPanel
		}
		return cmd
	}

	if v.focus == focusPanel {
		if ok, cmd := v.panel.HandleKey(msg); ok {
			return cmd
		}
		if key.Matches(msg, km.Back) {
			v.focus = focusList
			if v.env.Layout.Zoom == ZoomPanel {
				v.env.Layout.Zoom = ZoomNone
			}
			return nil
		}
		return v.actionKey(msg)
	}

	switch {
	case key.Matches(msg, km.Filter):
		v.filtering = true
		v.filter.SetValue(v.table.Filter())
		return nil
	case key.Matches(msg, km.Enter):
		return v.enter()
	case key.Matches(msg, km.Back):
		switch {
		case v.table.Filter() != "":
			v.filter.Reset()
			v.table.SetFilter("")
			return v.syncPanel()
		case v.table.MarkedCount() > 0:
			v.table.ClearMarks()
			return nil
		case v.env.Layout.Zoom != ZoomNone:
			v.env.Layout.Zoom = ZoomNone
			return nil
		}
		return msgs.Cmd(msgs.Pop{})
	case key.Matches(msg, km.PrevTab):
		return v.panel.StepTab(-1)
	case key.Matches(msg, km.NextTab):
		return v.panel.StepTab(1)
	}
	if v.table.HandleKey(msg, km) {
		return v.syncPanel()
	}
	return v.actionKey(msg)
}

// resize moves the split one step (dir -1: smaller list, 1: larger), and
// shows both panels first when one is hidden.
func (v *ListView) resize(dir int) tea.Cmd {
	lay := &v.env.Layout
	if lay.Collapsed || lay.Zoom != ZoomNone {
		lay.Collapsed, lay.Zoom = false, ZoomNone
		return msgs.Cmd(msgs.LayoutChanged{})
	}
	step := SplitStep
	if lay.Stacked(v.lastW, v.lastH) {
		step = SplitStepV
	}
	lay.Resize(dir*step, v.lastW, v.lastH)
	return msgs.Cmd(msgs.LayoutChanged{})
}

// openLogs opens the logs view of the selection (marked pods or
// workloads are merged), or of the selected container.
func (v *ListView) openLogs() tea.Cmd {
	r, ok := v.table.Selected()
	if !ok {
		return nil
	}
	if cs, isC := v.src.(containersSource); isC {
		return msgs.Cmd(msgs.OpenLogs{Targets: []resource.Ref{cs.pod}, Container: r.Name, Title: cs.pod.Name + "/" + r.Name})
	}
	k := v.kindOf(r)
	if !msgs.Loggable(k.ID()) {
		return msgs.Cmd(msgs.Toast{Level: 2, Text: "No logs for " + strings.ToLower(k.Title()) + " · select a pod, workload or service"})
	}
	if _, mixed := v.src.(mixedSource); mixed {
		return msgs.Cmd(msgs.OpenLogs{Targets: []resource.Ref{r.Ref(k)}})
	}
	return msgs.Cmd(msgs.OpenLogs{Targets: v.Selection().Refs})
}

func (v *ListView) showTab(id string) tea.Cmd {
	if v.env.Layout.Collapsed {
		v.env.Layout.Collapsed = false
	}
	if v.env.Layout.Zoom == ZoomList {
		v.env.Layout.Zoom = ZoomNone
	}
	return v.panel.SetTab(id)
}

func (v *ListView) currentActions() []action.Descriptor {
	k := v.selectedKind()
	if k.GVR.Resource == "" {
		return nil
	}
	return v.env.Engine.Actions(k)
}

func (v *ListView) hasActionKey(msg tea.KeyPressMsg) bool {
	_, ok := v.env.Keys.MatchAction(msg, v.currentActions())
	return ok
}

// actionKey maps a key to an engine action (Descriptor.Key or override).
func (v *ListView) actionKey(msg tea.KeyPressMsg) tea.Cmd {
	d, ok := v.env.Keys.MatchAction(msg, v.currentActions())
	if !ok {
		return nil
	}
	if _, sel := v.table.Selected(); !sel {
		return nil
	}
	return msgs.Cmd(msgs.RunAction{Action: d})
}

// enter drills into the selected object (§6.1 navigation stack).
func (v *ListView) enter() tea.Cmd {
	r, ok := v.table.Selected()
	if !ok {
		return nil
	}
	if _, isC := v.src.(containersSource); isC {
		return v.showTab(TabLogs)
	}
	k := v.kindOf(r)
	if k.GVR.Resource == "" {
		return nil
	}
	ref := r.Ref(k)
	if _, mixed := v.src.(mixedSource); mixed {
		// From a mixed list, enter opens the object in its own list
		// (where its children and actions live), on its detail panel.
		return v.openInList(k, ref)
	}
	switch k.ID() {
	case resource.Pods.ID():
		return msgs.Cmd(msgs.OpenContainers{Pod: ref})
	case resource.ServiceAccounts.ID():
		return msgs.Cmd(msgs.OpenSubject{Subject: rbac.ServiceAccount(ref.Namespace, ref.Name)})
	}
	if q, ok := v.env.Engine.Drill(ref); ok {
		return msgs.Cmd(msgs.OpenQuery{Query: q})
	}
	// No children: open the details instead.
	v.env.Layout.Collapsed = false
	v.focus = focusPanel
	return v.panel.SetTab(TabDetails)
}

func (v *ListView) handleMouse(msg tea.MouseMsg) tea.Cmd {
	m := msg.Mouse()
	lay := &v.env.Layout
	stacked := lay.Stacked(v.lastW, v.lastH)
	if v.dragging {
		switch msg.(type) {
		case tea.MouseMotionMsg:
			pos := m.X
			if stacked {
				pos = m.Y
			}
			lay.DragTo(pos-v.grabOff, v.lastW, v.lastH)
		case tea.MouseReleaseMsg:
			v.dragging, lay.Dragging = false, false
			return msgs.Cmd(msgs.LayoutChanged{})
		}
		return nil
	}
	if c, ok := msg.(tea.MouseClickMsg); ok && c.Button == tea.MouseLeft && v.grip.contains(m.X, m.Y) {
		v.dragging, lay.Dragging = true, true
		if stacked {
			v.grabOff = m.Y - v.listRect.h
		} else {
			v.grabOff = m.X - v.listRect.w
		}
		return nil
	}
	switch {
	case v.listRect.contains(m.X, m.Y):
		if _, click := msg.(tea.MouseClickMsg); click {
			v.focus = focusList
		}
		rel := relMouse(msg, v.listRect)
		// Inside the border, the table starts one line below the top edge
		// (two when the filter line is shown).
		top := 1
		if v.filterShown() {
			top = 2
		}
		if v.table.HandleMouse(rel, rel.Mouse().Y-top) {
			return v.syncPanel()
		}
	case v.panelVisible() && v.panelRect.contains(m.X, m.Y):
		if _, click := msg.(tea.MouseClickMsg); click {
			v.focus = focusPanel
		}
		return v.panel.HandleMouse(relMouse(msg, v.panelRect))
	}
	return nil
}

func (v *ListView) filterShown() bool { return v.filtering }

// KeyHelp implements View: the most relevant bindings for the focus and
// selection, then the applicable actions.
func (v *ListView) KeyHelp() []key.Binding {
	km := v.env.Keys
	if v.filtering {
		return []key.Binding{
			key.NewBinding(key.WithKeys("enter"), key.WithHelp(km.Label("enter"), "apply")),
			key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "clear")),
			key.NewBinding(key.WithKeys("down"), key.WithHelp("↑↓", "move")),
		}
	}
	if v.focus == focusPanel {
		return v.panel.KeyHelp()
	}
	var out []key.Binding
	enter := km.Enter
	sk := v.selectedKind()
	_, mixed := v.src.(mixedSource)
	switch {
	case mixed:
		enter.SetHelp(km.Label("enter"), "open in list")
	case sk.ID() == resource.Pods.ID():
		enter.SetHelp(km.Label("enter"), "containers")
	case v.isContainers():
		enter.SetHelp(km.Label("enter"), "logs")
	case sk.ID() == resource.ServiceAccounts.ID():
		enter.SetHelp(km.Label("enter"), "permissions")
	}
	out = append(out, enter)
	if _, ok := v.table.Selected(); ok {
		n := 0
		if msgs.Loggable(sk.ID()) || v.isContainers() {
			out = append(out, km.Logs)
		}
		for _, d := range v.currentActions() {
			if !keys.Listed(d) {
				continue
			}
			b := km.ActionBinding(d)
			if !d.Source.IsBuiltin() {
				// A plugin action carries its origin marker ("R argo: rollback◇").
				b.SetHelp(b.Help().Key, b.Help().Desc+v.env.Theme.Icons.Plugin)
			}
			if b.Enabled() && n < 4 {
				out = append(out, b)
				n++
			}
		}
	}
	out = append(out, km.Filter, km.YAML)
	if v.table.MarkedCount() > 0 {
		out = append(out, key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "unmark")))
	}
	return out
}

// View implements View: the list and the detail panel side by side, or
// stacked on narrow but tall terminals, split as the user resized them.
func (v *ListView) View(w, h int) string {
	if w <= 0 || h <= 0 {
		return ""
	}
	v.lastW, v.lastH = w, h
	lay := &v.env.Layout
	showPanel := v.panelVisible() && lay.Zoom != ZoomList
	showList := lay.Zoom != ZoomPanel
	if v.focus == focusPanel && !showPanel {
		v.focus = focusList
	}
	v.listRect, v.panelRect, v.grip = rect{}, rect{}, rect{}
	focused := v.focus == focusPanel && !v.env.Blurred
	switch {
	case showList && showPanel && lay.Stacked(w, h):
		lh := lay.ListHeight(h)
		v.listRect = rect{x: 0, y: 0, w: w, h: lh}
		v.panelRect = rect{x: 0, y: lh, w: w, h: h - lh}
		v.grip = rect{x: 0, y: lh - 1, w: w, h: 1}
		g, pg := panel.GripNone, panel.GripNone
		if v.dragging {
			g, pg = panel.GripBottom, panel.GripTop
		}
		return v.listBox(w, lh, g) + "\n" + v.panel.View(w, h-lh, focused, pg)
	case showList && showPanel:
		lw := lay.ListWidth(w)
		v.listRect = rect{x: 0, y: 0, w: lw, h: h}
		v.panelRect = rect{x: lw, y: 0, w: w - lw, h: h}
		v.grip = rect{x: lw - 1, y: 0, w: 2, h: h}
		g, pg := panel.GripNone, panel.GripNone
		if v.dragging {
			g, pg = panel.GripRight, panel.GripLeft
		}
		return joinH(v.listBox(lw, h, g), v.panel.View(w-lw, h, focused, pg))
	case showPanel:
		v.panelRect = rect{x: 0, y: 0, w: w, h: h}
		return v.panel.View(w, h, focused, panel.GripNone)
	default:
		v.listRect = rect{x: 0, y: 0, w: w, h: h}
		return v.listBox(w, h, panel.GripNone)
	}
}

func (v *ListView) listBox(w, h int, grip panel.Grip) string {
	th := v.env.Theme
	s := &th.S
	iw, ih := panel.Inner(w, h)
	focused := v.focus == focusList && !v.env.Blurred

	// Title: "Pods (42)", filter, marks.
	count := fmt.Sprintf("(%d)", v.table.Total())
	if v.table.Filtering() {
		count = fmt.Sprintf("(%d/%d)", v.table.Len(), v.table.Total())
	}
	titleStyle := s.PanelTitle
	if focused {
		titleStyle = s.PanelTitleFocus
	}
	title := titleStyle.Render(v.title) + s.Muted.Render(" "+count)
	if qs, ok := v.src.(querySource); ok && qs.q.Title != "" {
		title += s.Muted.Render(" "+th.Icons.Dot+" ") + s.Accent.Render(qs.q.Title)
	} else if cs, ok := v.src.(containersSource); ok {
		title += s.Muted.Render(" "+th.Icons.Dot+" ") + s.Accent.Render(cs.pod.Name)
	}
	if ds, ok := v.src.(decoratedSource); ok {
		if b := ds.badge(v.env); b != "" {
			title += s.Muted.Render(" "+th.Icons.Dot+" ") + b
		}
	}
	if f := v.table.Filter(); f != "" && !v.filtering {
		title += s.Muted.Render(" "+th.Icons.Dot+" ") + s.Accent.Render(th.Icons.Filter+" "+f)
	}
	if n := v.table.MarkedCount(); n > 0 {
		title += s.Muted.Render(" "+th.Icons.Dot+" ") + s.Marked.Render(fmt.Sprintf("%s %d marked", th.Icons.Marked, n))
	}
	right := ""
	if id, desc := v.table.SortState(); id != "" {
		arrow := th.Icons.SortAsc
		if desc {
			arrow = th.Icons.SortDesc
		}
		right = s.Muted.Render("sort " + arrow + " " + id)
	}
	footer := ""
	if v.table.Len() > 0 {
		footer = s.Faint.Render(fmt.Sprintf("%d of %d", v.table.Cursor()+1, v.table.Len()))
	}
	footerLeft := ""
	if v.dragging {
		pct := v.listRect.w * 100 / max(1, v.lastW)
		if v.env.Layout.Stacked(v.lastW, v.lastH) {
			pct = v.listRect.h * 100 / max(1, v.lastH)
		}
		footerLeft = s.Grip.Render(fmt.Sprintf("%s %d%%", th.Icons.Resize, pct))
	} else if n := v.table.HiddenColumns(); n > 0 {
		footerLeft = s.Faint.Render(fmt.Sprintf("+%d columns", n))
	} else if v.env.Wide {
		footerLeft = s.Faint.Render("wide")
	}

	var body string
	switch {
	case v.forbidden:
		body = v.message(iw, ih, s.Danger.Render(th.Icons.Error+" Forbidden"),
			fmt.Sprintf("You are not allowed to list %s%s.", strings.ToLower(v.title), v.scopeText()),
			"Ask for the 'list' verb on this resource, or switch namespace (n) or context (c).")
	case v.err != nil:
		body = v.message(iw, ih, s.Danger.Render(th.Icons.Error+" Cannot list "+strings.ToLower(v.title)), v.err.Error(), "")
	case !v.synced:
		body = v.message(iw, ih, s.Accent.Render(v.env.SpinnerFrame())+" "+s.Muted.Render("Loading "+strings.ToLower(v.title)+"…"), "", "")
	default:
		tableH := ih
		var lines []string
		if v.filtering {
			lines = append(lines, v.filter.View(iw, true))
			tableH--
		}
		v.table.SetSize(iw, tableH)
		v.table.SetFocused(focused)
		lines = append(lines, v.table.View())
		body = strings.Join(lines, "\n")
	}
	return panel.Render(th, panel.Box{
		Width: w, Height: h, Title: title, Right: right, Footer: footer, FooterLeft: footerLeft,
		Focused: focused, Body: body, Grip: grip,
	})
}

func (v *ListView) scopeText() string {
	if q, ok := v.Query(); ok && q.Kind.Namespaced {
		if q.Namespace == engine.AllNamespaces {
			return " across all namespaces"
		}
		return " in namespace " + q.Namespace
	}
	return ""
}

// message renders a centered state message (loading, forbidden, error).
func (v *ListView) message(w, h int, headline, text, hint string) string {
	s := &v.env.Theme.S
	lines := make([]string, 0, 8)
	for range max(0, h/3-1) {
		lines = append(lines, "")
	}
	lines = append(lines, centerStyled(headline, w))
	if text != "" {
		lines = append(lines, "")
		for _, l := range textutil.Wrap(text, max(10, w-6)) {
			lines = append(lines, s.Base.Render(textutil.Center(l, w)))
		}
	}
	if hint != "" {
		lines = append(lines, "")
		for _, l := range textutil.Wrap(hint, max(10, w-6)) {
			lines = append(lines, s.Muted.Render(textutil.Center(l, w)))
		}
	}
	return textutil.Fit(strings.Join(lines, "\n"), w, h)
}

func centerStyled(s string, w int) string {
	gap := w - textutil.StyledWidth(s)
	if gap <= 0 {
		return s
	}
	return strings.Repeat(" ", gap/2) + s
}

// joinH joins two blocks of equal height side by side.
func joinH(a, b string) string {
	la, lb := strings.Split(a, "\n"), strings.Split(b, "\n")
	n := max(len(la), len(lb))
	var sb strings.Builder
	for i := 0; i < n; i++ {
		if i > 0 {
			sb.WriteByte('\n')
		}
		if i < len(la) {
			sb.WriteString(la[i])
		}
		if i < len(lb) {
			sb.WriteString(lb[i])
		}
	}
	return sb.String()
}

// SetWide propagates the wide mode.
func (v *ListView) SetWide(w bool) { v.table.SetWide(w) }

// SnapshotKind returns the kind reported by the last snapshot.
func (v *ListView) SnapshotKind() resource.Kind { return v.snapKind }

var _ View = (*ListView)(nil)
