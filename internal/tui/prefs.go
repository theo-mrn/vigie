package tui

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/components/toast"
	"github.com/theo-mrn/vigie/internal/tui/keys"
	"github.com/theo-mrn/vigie/internal/tui/palette"
	"github.com/theo-mrn/vigie/internal/tui/state"
	"github.com/theo-mrn/vigie/internal/tui/theme"
	"github.com/theo-mrn/vigie/internal/tui/views"
)

// User preferences around the root model: the persisted UI state
// (state.json), the user theme file, and the problems found in the
// keymap and aliases of the configuration. None of them is fatal: a
// broken file or binding falls back to the defaults and says so in a
// toast at startup.

// ---- state ------------------------------------------------------------------

// persistKey is what the state file holds, compared after every update:
// the file is written (in a command) only when it changed.
type persistKey struct {
	gen           int
	split, splitV float64
	orient        views.Orientation
	wide          bool
	ctx, kind     string
	pinned        string
}

// stateSavedMsg reports a failed write (successful writes send nothing).
type stateSavedMsg struct{ err error }

// loadState reads the state file and applies it: palette history, panel
// layout, wide mode. The last kind per context is applied when the first
// list opens (startKind).
func (m *Model) loadState() {
	m.saver = state.NewSaver(m.opts.StateDir)
	st, err := state.Load(m.opts.StateDir)
	if err != nil {
		m.startup = append(m.startup, startupNote{toast.Warn, "UI state: " + err.Error()})
	}
	m.history.Load(st.History)
	lay := &m.env.Layout
	lay.Split, lay.SplitV = st.Layout.Split, st.Layout.SplitV
	lay.Orientation = views.ParseOrientation(st.Layout.Orientation)
	if st.Wide != nil && !m.opts.Wide {
		m.env.Wide = *st.Wide
	}
	m.lastKind = st.LastKind
	if m.lastKind == nil {
		m.lastKind = map[string]string{}
	}
	if len(st.PinnedContexts) > 0 {
		m.pinned = append([]string(nil), st.PinnedContexts...)
	} else if len(m.opts.PinnedContexts) > 0 {
		m.pinned = append([]string(nil), m.opts.PinnedContexts...)
	}
}

// startKind is the kind to list first: the one listed last on this
// context when it still exists, else pods.
func (m *Model) startKind(ctxName string) resource.Kind {
	if id, ok := m.lastKind[ctxName]; ok {
		if k, ok := m.eng.LookupKind(id); ok {
			return k
		}
	}
	if k, ok := m.eng.LookupKind(resource.Pods.ID()); ok {
		return k
	}
	return resource.Pods
}

func (m *Model) persistKey() persistKey {
	lay := m.env.Layout
	k := persistKey{
		gen: m.history.Gen(), split: lay.Split, splitV: lay.SplitV, orient: lay.Orientation,
		wide: m.env.Wide, ctx: m.env.Session.Context,
		pinned: strings.Join(m.pinned, ","),
	}
	if m.noSession == nil && len(m.stack) > 0 {
		if views.IsProblemsView(m.stack[0]) {
			k.kind = views.ViewProblems
		} else if lv, ok := m.stack[0].(*views.ListView); ok && lv.Kind().GVR.Resource != "" {
			k.kind = lv.Kind().ID()
		}
	}
	return k
}

func (m *Model) snapshot() state.State {
	lay := m.env.Layout
	wide := m.env.Wide
	st := state.State{
		Version: state.Version,
		History: m.history.IDs(),
		Layout:  state.Layout{Split: lay.Split, SplitV: lay.SplitV, Orientation: lay.Orientation.String()},
		Wide:    &wide,
	}
	if len(m.lastKind) > 0 {
		st.LastKind = make(map[string]string, len(m.lastKind))
		for c, k := range m.lastKind {
			st.LastKind[c] = k
		}
	}
	if len(m.pinned) > 0 {
		st.PinnedContexts = append([]string(nil), m.pinned...)
	}
	return st
}

// persist returns a command writing the state when it changed since the
// last write (not while the split is being dragged: once, on release).
func (m *Model) persist() tea.Cmd {
	if m.saver.Dir() == "" || m.env.Layout.Dragging {
		return nil
	}
	k := m.persistKey()
	if k == m.saved {
		return nil
	}
	m.saved = k
	if k.ctx != "" && k.kind != "" {
		m.lastKind[k.ctx] = k.kind
	}
	m.saveSeq++
	seq, st, saver := m.saveSeq, m.snapshot(), m.saver
	return func() tea.Msg {
		if err := saver.Save(seq, st); err != nil {
			return stateSavedMsg{err: err}
		}
		return nil
	}
}

// flushState writes the state synchronously, on exit.
func (m *Model) flushState() error {
	if m.saver.Dir() == "" {
		return nil
	}
	m.saved = persistKey{} // force
	m.env.Layout.Dragging = false
	if cmd := m.persist(); cmd != nil {
		if msg, ok := cmd().(stateSavedMsg); ok {
			return msg.err
		}
	}
	return nil
}

// ---- theme ------------------------------------------------------------------

// startupNote is a toast shown once the program runs.
type startupNote struct {
	level toast.Level
	text  string
}

// resolveTheme builds the starting theme: a built-in name, auto, or a user
// theme file (YAML). Errors fall back to the automatic built-in theme.
func (m *Model) resolveTheme() *theme.Theme {
	name := m.opts.Theme
	if theme.IsFile(name) {
		c, err := theme.LoadFile(name)
		if err == nil {
			m.custom = c
			m.themeName = c.Name
			m.themeMod = modTime(name)
			return theme.NewCustom(c, m.profile, m.opts.Icons)
		}
		m.startup = append(m.startup, startupNote{toast.Error, err.Error() + " — using the built-in theme"})
		name = theme.Auto
	}
	th, err := theme.New(name, m.profile, true, m.opts.Icons)
	if err != nil {
		m.startup = append(m.startup, startupNote{toast.Error, err.Error() + " — using the built-in theme"})
		name = theme.Auto
		th = theme.MustNew(name, m.profile, true, m.opts.Icons)
	}
	m.themeName = name
	return th
}

// themeNames are the themes the cycle command walks through.
func (m *Model) themeNames() []string {
	names := theme.Names()
	if m.custom != nil {
		names = append([]string{m.custom.Name}, names...)
	}
	return names
}

func (m *Model) buildTheme(name string) (*theme.Theme, error) {
	if m.custom != nil && name == m.custom.Name {
		return theme.NewCustom(m.custom, m.profile, m.opts.Icons), nil
	}
	return theme.New(name, m.profile, m.isDark, m.opts.Icons)
}

func modTime(path string) time.Time {
	fi, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

// themeFileMsg reports a changed theme file (hot reload).
type themeFileMsg struct {
	mod    time.Time
	custom *theme.Custom
	err    error
}

// themeReloadEvery is how often (in ticks) the theme file is checked.
const themeReloadEvery = 2

// watchTheme checks the user theme file for changes, in a command.
func (m *Model) watchTheme() tea.Cmd {
	if m.custom == nil || m.ticks%themeReloadEvery != 0 {
		return nil
	}
	path, last := m.custom.Path, m.themeMod
	return func() tea.Msg {
		mod := modTime(path)
		if mod.IsZero() || !mod.After(last) {
			return nil
		}
		c, err := theme.LoadFile(path)
		return themeFileMsg{mod: mod, custom: c, err: err}
	}
}

func (m *Model) themeFileChanged(msg themeFileMsg) tea.Cmd {
	m.themeMod = msg.mod
	if msg.err != nil {
		return m.toast(toast.Error, msg.err.Error()+" — keeping the current theme")
	}
	wasCurrent := m.themeName == m.custom.Name
	m.custom = msg.custom
	if wasCurrent {
		m.themeName = msg.custom.Name
		m.rebuildTheme()
		return m.toast(toast.Info, "Theme reloaded: "+msg.custom.Name)
	}
	return nil
}

// ---- keymap & aliases ---------------------------------------------------------

// commandIDs are the global commands that config `keys` may bind.
func (m *Model) commandIDs() []string {
	cmds := m.commands()
	out := make([]string, 0, len(cmds))
	for _, c := range cmds {
		out = append(out, c.ID)
	}
	return out
}

// commandHint is the key shown in the palette for a command bound by
// config.
func (m *Model) commandHint(id string) string {
	if ks := m.env.Keys.CommandKeys(id); len(ks) > 0 {
		return m.env.Keys.Label(ks[0])
	}
	return ""
}

// keymapProblems checks the effective keymap against the actions of
// every kind and the commands, and the aliases against the palette
// entries: one toast for all of them.
func (m *Model) keymapProblems() tea.Cmd {
	if m.noSession != nil {
		return nil
	}
	km := m.env.Keys
	cmdIDs := m.commandIDs()
	var all []keys.Conflict
	var ids []string
	seen := map[string]bool{}
	for _, k := range m.eng.Kinds() {
		ds := m.eng.Actions(k)
		all = append(all, km.Conflicts(ds, cmdIDs)...)
		for _, d := range ds {
			if !seen[d.ID] {
				seen[d.ID] = true
				ids = append(ids, d.ID)
			}
		}
	}
	var problems []string
	for _, c := range keys.MergeConflicts(all) {
		problems = append(problems, "key "+c.String())
	}
	for _, n := range km.UnknownOverrides(ids, cmdIDs) {
		problems = append(problems, "keys: "+n+": no binding, action or command by that name")
	}
	if len(m.opts.Aliases) > 0 {
		ctx := m.paletteContext()
		for _, p := range palette.ApplyAliases(m.palettes.Entries(palette.Context{Engine: m.eng, Session: m.env.Session, Namespace: m.env.Namespace}), m.opts.Aliases, ctx) {
			problems = append(problems, p.String())
		}
	}
	if len(problems) == 0 {
		return nil
	}
	slices.Sort(problems)
	const show = 4
	text := strings.Join(problems[:min(show, len(problems))], "; ")
	if len(problems) > show {
		text += fmt.Sprintf("; +%d more", len(problems)-show)
	}
	return m.toast(toast.Warn, "Config: "+text)
}

// paletteContext is what palette sources see.
func (m *Model) paletteContext() palette.Context {
	ctx := palette.Context{
		Engine: m.eng, Session: m.env.Session, Namespace: m.env.Namespace, Keys: m.env.Keys,
		Aliases: m.opts.Aliases, CommandHint: m.commandHint, Pinned: m.pinned,
	}
	if m.drawer.Focused() {
		sel := m.drawer.Selection()
		ctx.Kind, ctx.HasKind, ctx.Selection = sel.Kind, sel.HasKind, sel.Refs
	} else if t := m.top(); t != nil {
		sel := t.Selection()
		ctx.Kind, ctx.HasKind, ctx.Selection = sel.Kind, sel.HasKind, sel.Refs
	}
	return ctx
}

// matchCommand runs a global command bound by config `keys`.
func (m *Model) matchCommand(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	id, ok := m.env.Keys.MatchCommand(msg, m.commandIDs())
	if !ok {
		return nil, false
	}
	return m.command(id), true
}
