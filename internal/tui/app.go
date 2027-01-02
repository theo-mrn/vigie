package tui

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/components/modal"
	"github.com/theo-mrn/vigie/internal/tui/components/toast"
	"github.com/theo-mrn/vigie/internal/tui/keys"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
	"github.com/theo-mrn/vigie/internal/tui/palette"
	"github.com/theo-mrn/vigie/internal/tui/state"
	"github.com/theo-mrn/vigie/internal/tui/theme"
	"github.com/theo-mrn/vigie/internal/tui/views"
)

// Layout constants: header, security line and help bar take one line each.
const (
	headerH   = 1
	footerH   = 2
	minWidth  = 60
	minHeight = 12
	// narrowWidth is the width under which the detail panel starts collapsed.
	narrowWidth = 100
)

type (
	tickMsg     time.Time
	spinTickMsg struct{}
	switchedMsg struct {
		name string
		info engine.SessionInfo
		err  error
	}
)

// Model is the root model: it owns the session, the view stack, the
// palette, the dialogs and the toasts (§6.1).
type Model struct {
	env    *views.Env
	eng    engine.Engine
	opts   Options
	ctx    context.Context
	cancel context.CancelFunc

	stack []views.View
	// drawer lists the problems of the namespace under every view;
	// drawerTop is its first line on screen (mouse), drawerH its height.
	drawer             *views.ProblemsDrawer
	drawerTop, drawerH int
	viewDefs           *views.ViewRegistry
	palettes           *palette.Registry
	history            *palette.History
	pal                *palette.Model
	palRect            rect
	help               bool
	modal              modal.Modal
	toasts             toast.Stack

	themeName string // requested: a name or "auto"
	profile   colorprofile.Profile
	isDark    bool
	custom    *theme.Custom // user theme file, if any
	themeMod  time.Time     // its modification time (hot reload)

	saver    *state.Saver
	saved    persistKey
	saveSeq  uint64
	lastKind map[string]string // context → kind ID listed last
	pinned   []string
	wdCrit   map[string]int // last synced critical count per pinned context
	startup  []startupNote  // toasts for Init

	frame     int
	ticks     int
	clipSeq   int
	sec       secLineCache
	spinning  bool
	switching string
	inflight  int
	noSession error

	width, height int
	sized         bool

	// Plugins and contributions (plugins.go).
	uiEvents <-chan engine.UIEvent
	confirms []engine.UIEvent   // plugin confirmations waiting their turn
	asking   *engine.UIEvent    // the plugin confirmation shown
	askedAt  time.Time          // when it appeared (confirmGuard)
	opener   func(string) error // opens a URL (nil: the OS opener)
	segments []engine.StatusSegment
	segSpans []segSpan

	lastFrame atomic.Pointer[string]
}

type rect struct{ x, y, w, h int }

func (r rect) contains(x, y int) bool {
	return x >= r.x && x < r.x+r.w && y >= r.y && y < r.y+r.h
}

func newModel(ctx context.Context, eng engine.Engine, opts Options, now func() time.Time, profile colorprofile.Profile) (*Model, error) {
	if opts.RefreshInterval <= 0 {
		opts.RefreshInterval = DefaultRefreshInterval
	}
	if opts.Theme == "" {
		opts.Theme = theme.Auto
	}
	cctx, cancel := context.WithCancel(ctx)
	m := &Model{
		eng: eng, opts: opts, ctx: cctx, cancel: cancel,
		themeName: opts.Theme, profile: profile, isDark: true,
		history: palette.NewHistory(state.MaxHistory),
	}
	th := m.resolveTheme()
	km := keys.Default()
	km.SetASCII(th.Icons.Mode == theme.IconsASCII)
	if err := km.Apply(opts.Keys); err != nil {
		m.startup = append(m.startup, startupNote{toast.Warn, "Config " + err.Error()})
	}
	m.env = &views.Env{
		Engine: eng, Theme: th, Keys: km, Now: now, Wide: opts.Wide,
		Refresh: opts.RefreshInterval, Tabs: views.DefaultTabs(), Ctx: cctx,
	}
	m.env.Frame = func() string {
		fr := m.env.Theme.Icons.Spinner
		return fr[m.frame%len(fr)]
	}
	m.viewDefs = views.DefaultViews(opts.Audit)
	m.palettes = palette.DefaultRegistry(m.paletteViews(), m.commands())
	m.loadState()

	s, err := eng.Session()
	if err != nil {
		m.noSession = err
	}
	m.env.Session = s
	switch {
	case opts.AllNamespaces:
		m.env.Namespace = engine.AllNamespaces
	case opts.Namespace != "":
		m.env.Namespace = opts.Namespace
	case s.Namespace != "":
		m.env.Namespace = s.Namespace
	default:
		m.env.Namespace = "default"
	}
	eng.SetNamespace(m.env.Namespace)
	if err == nil {
		m.stack = []views.View{m.startView(s.Context)}
	}
	m.drawer = views.NewProblemsDrawer(m.env)
	if len(m.pinned) > 0 {
		eng.WatchdogStatus(m.pinned) // starts watching them
	}
	m.saved = m.persistKey() // nothing to write until something changes
	m.uiEvents = eng.UIEvents()
	m.segments = eng.StatusSegments()
	return m, nil
}

// Close releases every view and cancels pending work.
func (m *Model) Close() {
	for _, v := range m.stack {
		v.Close()
	}
	m.stack = nil
	m.cancel()
}

// startView is the first screen: the root view shown last on the context
// (a kind list, or the full problems view), pods the first time.
func (m *Model) startView(ctxName string) views.View {
	if m.lastKind[ctxName] == views.ViewProblems {
		return views.NewProblemsView(m.env)
	}
	return m.newList(m.startKind(ctxName))
}

// newRoot rebuilds the root view after a namespace or context change:
// the problems view stays the problems view, a list keeps its kind.
func (m *Model) newRoot() views.View {
	if len(m.stack) > 0 && views.IsProblemsView(m.stack[0]) {
		return views.NewProblemsView(m.env)
	}
	return m.newList(m.rootKind())
}

func (m *Model) newList(k resource.Kind) *views.ListView {
	ns := m.env.Namespace
	if !k.Namespaced {
		ns = engine.AllNamespaces
	}
	return views.NewListView(m.env, engine.Query{Kind: k, Namespace: ns})
}

func (m *Model) top() views.View {
	if len(m.stack) == 0 {
		return nil
	}
	return m.stack[len(m.stack)-1]
}

// Init implements tea.Model.
func (m *Model) Init() tea.Cmd {
	cmds := []tea.Cmd{m.tick()}
	if m.themeName == theme.Auto {
		cmds = append(cmds, tea.RequestBackgroundColor)
	}
	for _, v := range m.stack {
		cmds = append(cmds, v.Init())
	}
	if m.noSession != nil {
		cmds = append(cmds, m.toast(toast.Error, "No active session: "+m.noSession.Error()+" — pick a context (c)."))
	}
	for _, n := range m.startup {
		cmds = append(cmds, m.toast(n.level, n.text))
	}
	m.startup = nil
	cmds = append(cmds, m.keymapProblems(), m.pluginStartupToast(), m.waitUIEvent())
	return tea.Batch(cmds...)
}

// tick re-renders every second so ages stay fresh; it reads nothing.
func (m *Model) tick() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func (m *Model) toast(level toast.Level, text string) tea.Cmd {
	return m.toasts.Push(level, text)
}

func (m *Model) busy() bool {
	if m.switching != "" || m.inflight > 0 {
		return true
	}
	if t := m.top(); t != nil {
		return t.Busy()
	}
	return false
}

func (m *Model) startSpin() tea.Cmd {
	if m.spinning {
		return nil
	}
	m.spinning = true
	return tea.Tick(90*time.Millisecond, func(time.Time) tea.Msg { return spinTickMsg{} })
}

// Update implements tea.Model.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmd := m.update(msg)
	m.pumpConfirms()
	if save := m.persist(); save != nil {
		cmd = tea.Batch(cmd, save)
	}
	return m, cmd
}

func (m *Model) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		if !m.sized {
			m.sized = true
			// Narrow terminals start with the details collapsed, unless
			// they are tall enough to stack them under the list.
			m.env.Layout.Collapsed = msg.Width < narrowWidth && !m.env.Layout.Stacked(msg.Width, msg.Height-headerH-footerH)
		}
		return nil
	case tea.BackgroundColorMsg:
		m.isDark = msg.IsDark()
		if m.themeName == theme.Auto {
			m.rebuildTheme()
		}
		return nil
	case tea.ColorProfileMsg:
		if msg.Profile != m.profile {
			m.profile = msg.Profile
			m.rebuildTheme()
		}
		return nil
	case tickMsg:
		m.ticks++
		m.segments = m.eng.StatusSegments()
		m.drawer.Refresh()
		var wdCmd tea.Cmd
		if len(m.pinned) > 0 {
			wdCmd = m.refreshWatchdog()
		}
		return tea.Batch(m.tick(), m.updateTop(views.TickMsg{Now: time.Time(msg)}), m.watchTheme(), m.expireConfirms(), wdCmd)
	case themeFileMsg:
		return m.themeFileChanged(msg)
	case stateSavedMsg:
		return m.toast(toast.Warn, "UI state not saved: "+msg.err.Error())
	case msgs.LayoutChanged:
		return nil // persisted after the update
	case clipClearMsg:
		if msg.seq == m.clipSeq {
			return tea.SetClipboard("")
		}
		return nil
	case spinTickMsg:
		m.frame++
		if m.busy() {
			return tea.Tick(90*time.Millisecond, func(time.Time) tea.Msg { return spinTickMsg{} })
		}
		m.spinning = false
		return nil
	case msgs.Spin:
		return m.startSpin()
	case toast.ExpireMsg:
		m.toasts.Expire(msg.ID)
		return nil
	case msgs.Toast:
		return m.toast(toast.Level(msg.Level), msg.Text)
	case tea.KeyPressMsg:
		return m.handleKey(msg)
	case tea.MouseMsg:
		return m.handleMouse(msg)
	case tea.PasteMsg:
		switch {
		case m.modal != nil:
			cmd, closed := m.modal.Update(msg)
			if closed {
				m.modal = nil
			}
			return cmd
		case m.pal != nil:
			cmd, closed := m.pal.Update(msg)
			if closed {
				m.pal = nil
			}
			return cmd
		}
		return m.updateTop(msg)

	case msgs.OpenKind:
		return m.replaceStack(m.newList(msg.Kind))
	case msgs.OpenQuery:
		v := views.NewListView(m.env, msg.Query)
		if msg.Select != "" {
			v.SelectAfterLoad(msg.SelectNamespace, msg.Select)
		}
		if msg.Tab != "" {
			v.SetInitialTab(msg.Tab)
		}
		return m.push(v)
	case msgs.OpenLogs:
		if len(msg.Targets) == 0 {
			return nil
		}
		return m.push(views.NewLogsView(m.env, msg.Targets, msg.Container, msg.Title))
	case msgs.OpenView:
		d, ok := m.viewDefs.Lookup(msg.ID)
		if !ok {
			for _, v := range m.eng.Views() {
				if v.ID == msg.ID {
					return m.update(msgs.OpenContribView{ID: v.ID, Title: v.Title, Source: v.Source})
				}
			}
			return m.toast(toast.Warn, "Unknown view "+msg.ID)
		}
		if m.noSession != nil {
			return m.toast(toast.Warn, "No active session — pick a context (c)")
		}
		if msg.ID == views.ViewProblems {
			// A root view, like a kind list.
			return m.replaceStack(d.New(m.env))
		}
		if msg.ID == views.ViewDiff {
			return m.push(views.NewDiffViewFor(m.env, m.currentRef()))
		}
		if cur, ok := m.top().(views.AppScreen); ok {
			if next, ok := d.New(m.env).(views.AppScreen); ok {
				// The application screens replace each other, on the same
				// application.
				next.SelectApp(cur.AppKey())
				cur.Close()
				m.stack[len(m.stack)-1] = next
				return next.Init()
			}
		}
		return m.push(d.New(m.env))
	case msgs.OpenSubject:
		return m.push(views.NewSubjectView(m.env, msg.Subject))
	case msgs.OpenContainers:
		k, ok := m.eng.LookupKind(resource.Pods.ID())
		if !ok {
			k = resource.Pods
		}
		return m.push(views.NewContainersView(m.env, msg.Pod, k))
	case msgs.Pop:
		return m.pop()
	case msgs.SwitchNamespace:
		return m.switchNamespace(msg.Namespace)
	case msgs.SwitchContext:
		return m.switchContext(msg.Name)
	case msgs.PromptImpersonate:
		d := action.Descriptor{
			ID:    "session.impersonate",
			Title: "Impersonate ServiceAccount / User",
			Params: []action.Param{
				{Name: "user", Prompt: "User or ServiceAccount (user, ns/sa or sa:ns/sa)", Optional: true},
				{Name: "groups", Prompt: "Groups (optional, comma-separated)", Optional: true},
			},
		}
		m.modal = modal.NewPrompt(m.env.Theme, d, action.Target{})
		return nil
	case msgs.Impersonate:
		return m.startImpersonate(msg.User, msg.Groups)
	case msgs.ClearImpersonation:
		return m.clearImpersonation()
	case msgs.PinContext:
		if msg.Name == "" || slices.Contains(m.pinned, msg.Name) {
			return nil
		}
		if len(m.pinned) >= 5 {
			return m.toast(toast.Warn, "Watchdog supports at most 5 pinned contexts")
		}
		m.pinned = append(m.pinned, msg.Name)
		m.eng.WatchdogStatus(m.pinned) // starts watching it
		return m.toast(toast.Success, "Pinned "+msg.Name+" to Watchdog")
	case msgs.UnpinContext:
		if i := slices.Index(m.pinned, msg.Name); i >= 0 {
			m.pinned = slices.Delete(m.pinned, i, i+1)
			delete(m.wdCrit, msg.Name)
			return m.toast(toast.Info, "Unpinned "+msg.Name+" from Watchdog")
		}
		return nil
	case msgs.StartPortForwardProfile:
		name := msg.Name
		eng, ctx := m.eng, m.env.Ctx
		return func() tea.Msg {
			started, err := eng.StartPortForwardProfile(ctx, name)
			if err != nil {
				return msgs.Toast{Level: int(toast.Error), Text: fmt.Sprintf("Profile %s: %d started, error: %v", name, len(started), err)}
			}
			return msgs.Toast{Level: int(toast.Success), Text: fmt.Sprintf("Profile %s: started %d port-forward(s)", name, len(started))}
		}
	case msgs.StopPortForwardProfile:
		n := m.eng.StopPortForwardProfile(msg.Name)
		return m.toast(toast.Info, fmt.Sprintf("Profile %s: stopped %d port-forward(s)", msg.Name, n))
	case switchedMsg:
		return m.contextSwitched(msg)
	case msgs.OpenPalette:
		m.openPalette(msg.Query, msg.Command)
		return nil
	case msgs.Command:
		return m.command(msg.ID)

	case msgs.RunAction:
		return m.startAction(msg.Action, msg.Target)
	case paramsMsg:
		return m.paramsResolved(msg)
	case modal.ParamsMsg:
		if msg.Action.ID == "session.impersonate" {
			user := strings.TrimSpace(msg.Target.Params["user"])
			var groups []string
			for _, g := range strings.Split(msg.Target.Params["groups"], ",") {
				if g = strings.TrimSpace(g); g != "" {
					groups = append(groups, g)
				}
			}
			if user == "" && len(groups) == 0 {
				return m.toast(toast.Warn, "Impersonation cancelled: enter a user, ServiceAccount or group")
			}
			return m.startImpersonate(user, groups)
		}
		return m.plan(msg.Action.ID, msg.Target)
	case planMsg:
		return m.planned(msg)
	case modal.ConfirmedMsg:
		return m.execute(msg.Plan)
	case modal.CancelledMsg:
		return nil
	case execMsg:
		return m.executed(msg)
	case termDoneMsg:
		return m.terminalDone(msg)

	case msgs.RunCommand:
		return m.runCommand(msg)
	case commandDoneMsg:
		return m.commandDone(msg)
	case msgs.OpenContribView:
		if m.noSession != nil {
			return m.toast(toast.Warn, "No active session — pick a context (c)")
		}
		return m.push(views.NewContribView(m.env, engine.ViewInfo{ID: msg.ID, Title: msg.Title, Source: msg.Source}))
	case msgs.ReviewPlugin:
		return m.reviewPlugin(msg.Name)
	case modal.ConsentMsg:
		return m.consented(msg)
	case grantDoneMsg:
		return m.granted(msg)
	case uiEventMsg:
		return m.uiEvent(msg.ev)
	case confirmAnswerMsg:
		return m.confirmAnswered(msg)
	case urlOpenedMsg:
		return m.urlOpened(msg)
	}
	// Anything else (engine notifications, async tab results…) goes to
	// every view: each one ignores what is not addressed to it.
	return m.broadcast(msg)
}

func (m *Model) updateTop(msg tea.Msg) tea.Cmd {
	t := m.top()
	if t == nil {
		return nil
	}
	nv, cmd := t.Update(msg)
	m.stack[len(m.stack)-1] = nv
	return cmd
}

func (m *Model) broadcast(msg tea.Msg) tea.Cmd {
	cmds := make([]tea.Cmd, 0, len(m.stack))
	for i, v := range m.stack {
		nv, cmd := v.Update(msg)
		m.stack[i] = nv
		cmds = append(cmds, cmd)
	}
	return tea.Batch(cmds...)
}

// suspender and resumer are optional View hooks: a view hidden under
// another one stops streaming and masks revealed secrets.
type (
	suspender interface{ Suspend() }
	resumer   interface{ Resume() tea.Cmd }
)

func (m *Model) push(v views.View) tea.Cmd {
	if s, ok := m.top().(suspender); ok {
		s.Suspend()
	}
	m.stack = append(m.stack, v)
	return v.Init()
}

func (m *Model) pop() tea.Cmd {
	if len(m.stack) <= 1 {
		return nil
	}
	t := m.top()
	t.Close()
	m.stack = m.stack[:len(m.stack)-1]
	if r, ok := m.top().(resumer); ok {
		return r.Resume()
	}
	return nil
}

func (m *Model) replaceStack(v views.View) tea.Cmd {
	for _, old := range m.stack {
		old.Close()
	}
	m.stack = []views.View{v}
	return v.Init()
}

func (m *Model) rootKind() resource.Kind {
	if len(m.stack) > 0 {
		if lv, ok := m.stack[0].(*views.ListView); ok && lv.Kind().GVR.Resource != "" {
			return lv.Kind()
		}
	}
	return resource.Pods
}

func (m *Model) rebuildTheme() {
	th, err := m.buildTheme(m.themeName)
	if err != nil {
		return
	}
	*m.env.Theme = *th // in place: every component holds this pointer
}

// ---- keys -----------------------------------------------------------------

func (m *Model) handleKey(msg tea.KeyPressMsg) tea.Cmd {
	km := m.env.Keys
	if msg.String() == "ctrl+c" {
		return tea.Quit
	}
	if m.modal != nil {
		if m.guardKey(msg) {
			return nil
		}
		cmd, closed := m.modal.Update(msg)
		if closed {
			m.modal = nil
		}
		return cmd
	}
	if m.pal != nil {
		cmd, closed := m.pal.Update(msg)
		if closed {
			m.pal = nil
		}
		return cmd
	}
	if m.help {
		if key.Matches(msg, km.Back, km.Help, km.Quit) || msg.String() == "enter" {
			m.help = false
		}
		return nil
	}
	drawerFocused := m.drawer.Focused() && m.noSession == nil
	if drawerFocused {
		if key.Matches(msg, km.Problems) {
			return m.drawer.Toggle()
		}
		if ok, cmd := m.drawer.HandleKey(msg); ok {
			return cmd
		}
	} else {
		if t := m.top(); t != nil && t.Capturing() {
			return m.updateTop(msg)
		}
		if kc, ok := m.top().(views.KeyClaimer); ok && kc.ClaimsKey(msg) {
			return m.updateTop(msg)
		}
	}
	switch {
	case key.Matches(msg, km.Problems) && m.noSession == nil:
		return m.drawer.Toggle()
	case key.Matches(msg, km.Apps) && m.noSession == nil:
		id := views.ViewApps
		if t, ok := m.top().(views.AppScreen); ok {
			id = views.NextAppScreen(t.ScreenID())
		}
		return m.update(msgs.OpenView{ID: id})
	case key.Matches(msg, km.Palette):
		m.openPalette("", false)
		return nil
	case key.Matches(msg, km.Find) && m.noSession == nil:
		if _, ok := m.top().(*views.FindView); !ok {
			return m.update(msgs.OpenView{ID: views.ViewFind})
		}
		return nil
	case key.Matches(msg, km.Command):
		m.openPalette("", true)
		return nil
	case key.Matches(msg, km.Help):
		m.help = true
		return nil
	case key.Matches(msg, km.Quit):
		return tea.Quit
	case key.Matches(msg, km.Namespace):
		m.openPalette("ns ", false)
		return nil
	case key.Matches(msg, km.Context):
		m.openPalette("ctx ", false)
		return nil
	case key.Matches(msg, km.Wide):
		return m.command(msgs.CmdToggleWide)
	}
	if cmd, ok := m.matchCommand(msg); ok {
		return cmd
	}
	if cmd, ok := m.matchContribCommand(msg); ok {
		return cmd
	}
	if m.top() == nil || drawerFocused {
		return nil // the drawer has the keyboard: nothing reaches the view
	}
	return m.updateTop(msg)
}

func (m *Model) openPalette(query string, command bool) {
	m.pal = palette.New(m.env.Theme, m.palettes.Entries(m.paletteContext()), m.history, query, command)
}

// ---- mouse ----------------------------------------------------------------

func (m *Model) handleMouse(msg tea.MouseMsg) tea.Cmd {
	mouse := msg.Mouse()
	_, click := msg.(tea.MouseClickMsg)
	switch {
	case m.modal != nil:
		cmd, closed := m.modal.Update(msg)
		if closed {
			m.modal = nil
		}
		return cmd
	case m.pal != nil:
		if !m.palRect.contains(mouse.X, mouse.Y) {
			if click {
				m.pal = nil
			}
			return nil
		}
		if click {
			cmd, closed := m.pal.Click(mouse.Y - m.palRect.y)
			if closed {
				m.pal = nil
			}
			return cmd
		}
		cmd, _ := m.pal.Update(msg)
		return cmd
	case m.help:
		if click {
			m.help = false
		}
		return nil
	}
	if m.env.Layout.Dragging {
		// A split drag follows the mouse anywhere, and ends on release
		// even outside the body.
		return m.updateTop(views.ShiftMouse(msg, 0, headerH))
	}
	if click && mouse.Y == m.height-footerH {
		return m.segmentClick(mouse.X)
	}
	if mouse.Y < headerH || mouse.Y >= m.height-footerH {
		return nil
	}
	if m.drawerH > 0 && mouse.Y >= m.drawerTop {
		m.drawer.HandleMouse(msg, mouse.Y-m.drawerTop)
		return nil
	}
	if click {
		m.drawer.Blur()
	}
	return m.updateTop(views.ShiftMouse(msg, 0, headerH))
}

// ---- commands ---------------------------------------------------------------

// paletteViews are the screens of the view registry, for the palette.
func (m *Model) paletteViews() []palette.View {
	defs := m.viewDefs.All()
	out := make([]palette.View, 0, len(defs))
	for _, d := range defs {
		out = append(out, palette.View{ID: d.ID, Title: d.Title, Detail: d.Detail, Alias: d.Alias, Keywords: d.Keywords, Source: d.Source})
	}
	return out
}

// commands are the global commands contributed to the palette.
func (m *Model) commands() []palette.Command {
	c := func(id, title, hint string, kw ...string) palette.Command {
		return palette.Command{ID: id, Title: title, Hint: hint, Keywords: kw, Msg: msgs.Command{ID: id}}
	}
	return []palette.Command{
		c(msgs.CmdCycleTheme, "Theme: next (dark → light → high contrast)", "", "theme", "color", "dark", "light"),
		c(msgs.CmdToggleWide, "Toggle wide columns", "w", "wide", "columns"),
		c(msgs.CmdToggleDetails, "Toggle details panel", "z", "panel", "collapse"),
		c(msgs.CmdFullscreen, "Toggle fullscreen panel", "f", "zoom", "maximize"),
		c(msgs.CmdToggleStack, "Layout: stack panels / side by side", "|", "layout", "vertical", "horizontal", "split", "stack"),
		c(msgs.CmdResetLayout, "Layout: reset split", "=", "layout", "split", "reset", "resize"),
		c(msgs.CmdHelp, "Keyboard shortcuts", "?", "help", "keys"),
		c(msgs.CmdBack, "Go back", "esc", "back", "pop"),
		c(msgs.CmdQuit, "Quit Vigie", "q", "exit", "quit"),
	}
}

func (m *Model) command(id string) tea.Cmd {
	switch id {
	case msgs.CmdQuit:
		return tea.Quit
	case msgs.CmdHelp:
		m.help = true
	case msgs.CmdBack:
		return m.pop()
	case msgs.CmdToggleWide:
		m.env.Wide = !m.env.Wide
		for _, v := range m.stack {
			if lv, ok := v.(*views.ListView); ok {
				lv.SetWide(m.env.Wide)
			}
		}
	case msgs.CmdToggleDetails:
		m.env.Layout.Collapsed = !m.env.Layout.Collapsed
		m.env.Layout.Zoom = views.ZoomNone
	case msgs.CmdFullscreen:
		if m.env.Layout.Zoom == views.ZoomNone {
			m.env.Layout.Zoom = views.ZoomList
		} else {
			m.env.Layout.Zoom = views.ZoomNone
		}
	case msgs.CmdToggleStack:
		m.env.Layout.ToggleOrientation(m.width, max(0, m.height-headerH-footerH))
		m.env.Layout.Zoom = views.ZoomNone
	case msgs.CmdResetLayout:
		m.env.Layout.Reset()
		return m.toast(toast.Info, "Layout reset")
	case msgs.CmdCycleTheme:
		m.themeName = theme.NextIn(m.themeName, m.themeNames())
		m.rebuildTheme()
		return m.toast(toast.Info, "Theme: "+m.env.Theme.Name)
	}
	return nil
}

// ---- namespace & context ------------------------------------------------------

func (m *Model) switchNamespace(ns string) tea.Cmd {
	m.env.Namespace = ns
	m.eng.SetNamespace(ns)
	defer m.drawer.Refresh()
	if m.noSession != nil {
		return nil
	}
	return m.replaceRoot(m.newRoot())
}

// replaceRoot replaces the stack after a namespace or context change; an
// application screen on top stays, for the new scope.
func (m *Model) replaceRoot(root views.View) tea.Cmd {
	screen, ok := m.top().(views.AppScreen)
	cmd := m.replaceStack(root)
	if !ok {
		return cmd
	}
	return tea.Batch(cmd, m.update(msgs.OpenView{ID: screen.ScreenID()}))
}

// switchContext opens (or reuses) a session in a command: the UI stays
// responsive and the cache of the new context warms up hot (§5.1).
func (m *Model) switchContext(name string) tea.Cmd {
	if name == m.env.Session.Context && m.noSession == nil {
		if impersonateLabel(m.env.Session) != "" {
			return m.clearImpersonation() // back to the context as oneself
		}
		return m.toast(toast.Info, "Already on "+name)
	}
	if m.switching != "" {
		return m.toast(toast.Warn, "Already switching to "+m.switching)
	}
	m.switching = name
	eng, ctx := m.eng, m.ctx
	run := func() tea.Msg {
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		info, err := eng.SwitchContext(cctx, name)
		return switchedMsg{name: name, info: info, err: err}
	}
	return tea.Batch(run, m.startSpin())
}

func (m *Model) contextSwitched(msg switchedMsg) tea.Cmd {
	m.switching = ""
	if msg.err != nil {
		return m.toast(toast.Error, fmt.Sprintf("Cannot switch to %s: %v", msg.name, msg.err))
	}
	prevAll := m.env.Namespace == engine.AllNamespaces
	kind := m.rootKind()
	problemsRoot := len(m.stack) > 0 && views.IsProblemsView(m.stack[0])
	m.env.Session = msg.info
	m.noSession = nil
	var cancelled tea.Cmd
	if m.asking != nil {
		// A write confirmation belongs to the context it was asked on.
		m.eng.RespondConfirm(m.asking.ID, false)
		cancelled = m.toast(toast.Warn, pluginName(m.asking.Source)+": confirmation cancelled, the context changed")
		m.asking = nil
	}
	m.modal, m.pal = nil, nil
	switch {
	case prevAll:
	case msg.info.Namespace != "":
		m.env.Namespace = msg.info.Namespace
	default:
		m.env.Namespace = "default"
	}
	m.eng.SetNamespace(m.env.Namespace)
	if k, ok := m.eng.LookupKind(kind.ID()); ok {
		kind = k
	} else {
		kind = resource.Pods
	}
	var root views.View = m.newList(kind)
	if problemsRoot {
		root = views.NewProblemsView(m.env)
	}
	m.drawer.Refresh()
	cmds := []tea.Cmd{m.replaceRoot(root), cancelled}
	if msg.info.Impersonating != "" || len(msg.info.ImpersonateGroups) > 0 {
		cmds = append(cmds, m.toast(toast.Warn, "Impersonating "+impersonateLabel(msg.info)+" (read-only mode)"))
	} else if msg.info.Protected {
		cmds = append(cmds, m.toast(toast.Warn, msg.info.Context+" is a protected context: writes require retyping the resource name"))
	} else {
		cmds = append(cmds, m.toast(toast.Success, "Switched to "+msg.info.Context))
	}
	return tea.Batch(cmds...)
}

// currentRef is the object under the cursor (drawer or view), nil if none.
func (m *Model) currentRef() *resource.Ref {
	if m.drawer.Focused() {
		return m.drawer.Selection().Current
	}
	if t := m.top(); t != nil {
		return t.Selection().Current
	}
	return nil
}

func (m *Model) startImpersonate(user string, groups []string) tea.Cmd {
	if m.noSession != nil {
		return m.toast(toast.Warn, "No active session")
	}
	if m.switching != "" {
		return m.toast(toast.Warn, "Already switching to "+m.switching)
	}
	m.switching = user
	if m.switching == "" {
		m.switching = strings.Join(groups, ",")
	}
	eng, ctx, base := m.eng, m.ctx, m.env.Session.Context
	run := func() tea.Msg {
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		info, err := eng.Impersonate(cctx, user, groups)
		return switchedMsg{name: base, info: info, err: err}
	}
	return tea.Batch(run, m.startSpin())
}

func (m *Model) clearImpersonation() tea.Cmd {
	if m.noSession != nil {
		return m.toast(toast.Warn, "No active session")
	}
	if m.switching != "" {
		return m.toast(toast.Warn, "Already switching to "+m.switching)
	}
	m.switching = "real user"
	eng, ctx, base := m.eng, m.ctx, m.env.Session.Context
	run := func() tea.Msg {
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		info, err := eng.ClearImpersonation(cctx)
		return switchedMsg{name: base, info: info, err: err}
	}
	return tea.Batch(run, m.startSpin())
}

func (m *Model) refreshWatchdog() tea.Cmd {
	health := m.eng.WatchdogStatus(m.pinned)
	if m.wdCrit == nil {
		m.wdCrit = map[string]int{}
	}
	var alerts []string
	for _, h := range health {
		if !h.Connected || !h.Synced {
			continue
		}
		prev, seen := m.wdCrit[h.Context]
		m.wdCrit[h.Context] = h.Critical
		// The first reading is the baseline: the alert
		// is for a cluster that turns red while Vigie runs.
		if seen && prev == 0 && h.Critical > 0 {
			alerts = append(alerts, fmt.Sprintf("%s: %d critical", h.Context, h.Critical))
		}
	}
	if len(alerts) == 0 {
		return nil
	}
	// The bell goes through the program: stderr is the log file (fd 2 is
	// redirected while the TUI owns the terminal).
	return tea.Batch(tea.Raw("\a"), m.toast(toast.Error, "Watchdog alert — "+strings.Join(alerts, ", ")))
}
