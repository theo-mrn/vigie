package tui

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/tui/components/modal"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/components/toast"
	"github.com/theo-mrn/vigie/internal/tui/keys"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
)

// Contributions and plugin messages at the root (§9.3, §9.5, §9.9):
// contributed palette commands and their keys, status segments in the
// footer, the plugin message loop (eng.UIEvents: notifications,
// confirmations, URLs, clipboard), and the consent screen. The UI never
// asks whether something is a plugin: it only shows the Source badge.

type (
	// uiEventMsg is one message read from eng.UIEvents.
	uiEventMsg struct{ ev engine.UIEvent }
	// confirmAnswerMsg is the user's answer to a plugin confirmation.
	confirmAnswerMsg struct {
		id string
		ok bool
	}
	// urlOpenedMsg reports the OS opener's result.
	urlOpenedMsg struct {
		src contrib.Source
		url string
		err error
	}
	// commandDoneMsg carries the result of eng.RunCommand.
	commandDoneMsg struct {
		session uint64
		cmd     msgs.RunCommand
		result  action.Result
		err     error
	}
	// grantDoneMsg carries the result of eng.GrantPlugin.
	grantDoneMsg struct {
		name string
		err  error
	}
)

// CommandTimeout bounds eng.RunCommand from the UI side (the engine bounds
// the plugin call at 60s).
const CommandTimeout = 65 * time.Second

// confirmGuard is how long a plugin confirmation ignores "yes" keys after
// it appears: a keystroke meant for the screen underneath must not approve
// an unsolicited prompt.
const confirmGuard = 400 * time.Millisecond

// errNoOpener is returned when no URL opener is installed.
var errNoOpener = errors.New("no URL opener found")

// ---- message loop ---------------------------------------------------------------

// waitUIEvent reads the next plugin message; it is re-armed after each
// one. A nil channel (no plugin) gives no command at all: nothing spins.
func (m *Model) waitUIEvent() tea.Cmd {
	ch, done := m.uiEvents, m.ctx.Done()
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		select {
		case ev, ok := <-ch:
			if !ok {
				return nil
			}
			return uiEventMsg{ev: ev}
		case <-done:
			return nil
		}
	}
}

// pluginName is how a message's sender is named in the UI.
func pluginName(src contrib.Source) string {
	if n := src.PluginName(); n != "" {
		return textutil.Clean(n)
	}
	return "Vigie"
}

func (m *Model) uiEvent(ev engine.UIEvent) tea.Cmd {
	cmds := []tea.Cmd{m.waitUIEvent()}
	who := pluginName(ev.Source)
	switch ev.Kind {
	case engine.EventNotify:
		text := textutil.Clean(ev.Message)
		if text == "" {
			text = textutil.Clean(ev.Title)
		}
		cmds = append(cmds, m.toasts.PushCoalesce(notifyLevel(ev.Level), who+": "+text))
	case engine.EventConfirm:
		m.confirms = append(m.confirms, ev)
		if !m.idle() {
			cmds = append(cmds, m.toasts.PushCoalesce(toast.Info, who+" is waiting for your confirmation"))
		}
	case engine.EventOpenURL:
		cmds = append(cmds, m.openURL(ev.Source, ev.URL))
	case engine.EventClipboard:
		m.clipSeq++
		preview := textutil.Truncate(textutil.Clean(ev.Text), 40, m.env.Theme.Icons.Ellipsis)
		cmds = append(cmds, tea.SetClipboard(ev.Text), m.toast(toast.Info, who+" copied to the clipboard: "+preview))
	}
	return tea.Batch(cmds...)
}

func notifyLevel(l string) toast.Level {
	switch strings.ToLower(l) {
	case "success", "ok":
		return toast.Success
	case "warn", "warning":
		return toast.Warn
	case "error":
		return toast.Error
	}
	return toast.Info
}

// ---- confirmations --------------------------------------------------------------

// idle reports whether a plugin confirmation may take the screen: no
// dialog, palette or help open, and no text input focused.
func (m *Model) idle() bool {
	if m.modal != nil || m.pal != nil || m.help {
		return false
	}
	t := m.top()
	return t == nil || !t.Capturing()
}

// pumpConfirms shows the next queued plugin confirmation when the screen
// is free; one at a time.
func (m *Model) pumpConfirms() {
	if m.asking != nil || len(m.confirms) == 0 || !m.idle() {
		return
	}
	ev := m.confirms[0]
	m.confirms = m.confirms[1:]
	m.asking = &ev
	m.askedAt = time.Now()
	answer := func(id string) func(bool) tea.Msg {
		return func(ok bool) tea.Msg { return confirmAnswerMsg{id: id, ok: ok} }
	}(ev.ID)
	if ev.Plan != nil {
		p := *ev.Plan
		p.Preview.Summary = cleanBlock(p.Preview.Summary)
		p.Preview.Diff = cleanBlock(p.Preview.Diff)
		p.Action.Title = textutil.Clean(p.Action.Title)
		if t := textutil.Clean(ev.Title); t != "" && p.Action.Title == "" {
			p.Action.Title = t
		}
		m.modal = modal.NewConfirm(m.env.Theme, p, m.env.Session.Context).ForPlugin(ev.Source, ev.Deadline, m.env.Now, answer)
		return
	}
	m.modal = modal.NewAsk(m.env.Theme, ev.Source, textutil.Clean(ev.Title), cleanBlock(ev.Message), ev.Deadline, m.env.Now, answer)
}

// cleanBlock sanitizes multi-line plugin text line by line.
func cleanBlock(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\t", "    "), "\n")
	for i, l := range lines {
		lines[i] = textutil.Clean(l)
	}
	return strings.Join(lines, "\n")
}

// guardKey swallows the approving keys of a plugin confirmation that just
// appeared (confirmGuard). Esc and "n" always work.
func (m *Model) guardKey(msg tea.KeyPressMsg) bool {
	if m.asking == nil || time.Since(m.askedAt) >= confirmGuard {
		return false
	}
	switch msg.String() {
	case "y", "Y", "enter", "space":
		return true
	}
	return false
}

func (m *Model) confirmAnswered(msg confirmAnswerMsg) tea.Cmd {
	if m.asking != nil && m.asking.ID == msg.id {
		m.asking = nil
	}
	m.eng.RespondConfirm(msg.id, msg.ok)
	return nil
}

// expireConfirms answers "no" to the confirmations past their deadline,
// shown or queued (checked on the one-second tick).
func (m *Model) expireConfirms() tea.Cmd {
	now := m.env.Now()
	expired := func(ev engine.UIEvent) bool { return !ev.Deadline.IsZero() && !now.Before(ev.Deadline) }
	var cmds []tea.Cmd
	if m.asking != nil && expired(*m.asking) {
		ev := *m.asking
		m.asking, m.modal = nil, nil
		m.eng.RespondConfirm(ev.ID, false)
		cmds = append(cmds, m.toast(toast.Warn, pluginName(ev.Source)+": confirmation timed out, cancelled"))
	}
	kept := m.confirms[:0]
	for _, ev := range m.confirms {
		if expired(ev) {
			m.eng.RespondConfirm(ev.ID, false)
			cmds = append(cmds, m.toast(toast.Warn, pluginName(ev.Source)+": confirmation timed out, cancelled"))
			continue
		}
		kept = append(kept, ev)
	}
	m.confirms = kept
	return tea.Batch(cmds...)
}

// setModal shows a dialog. A plugin confirmation it replaces goes back to
// the front of the queue (shown again once the screen is free).
func (m *Model) setModal(md modal.Modal) {
	m.requeueAsking()
	m.modal = md
}

func (m *Model) requeueAsking() {
	if m.asking != nil {
		m.confirms = append([]engine.UIEvent{*m.asking}, m.confirms...)
		m.asking = nil
	}
}

// ---- open URL, opener -------------------------------------------------------------

// openerArgv is the command opening a URL on an OS: the URL is always one
// argument of its own, never parsed by a shell.
func openerArgv(goos, u string) (string, []string) {
	switch goos {
	case "darwin":
		return "open", []string{u}
	case "windows":
		return "rundll32", []string{"url.dll,FileProtocolHandler", u}
	default:
		return "xdg-open", []string{u}
	}
}

// systemOpener opens a URL with the OS opener, without a shell.
func systemOpener(u string) error {
	name, args := openerArgv(runtime.GOOS, u)
	path, err := exec.LookPath(name)
	if err != nil {
		return errNoOpener
	}
	cmd := exec.Command(path, args...) //nolint:gosec // fixed opener binary; the URL is a single, validated argument
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }() // reap the opener
	return nil
}

// validURL accepts absolute http(s) URLs only (the engine checked the
// plugin's network permission; this is defense in depth).
func validURL(raw string) (string, bool) {
	if raw == "" || raw != textutil.Clean(raw) || strings.ContainsAny(raw, " \"'<>`") {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", false
	}
	return u.String(), true
}

func (m *Model) openURL(src contrib.Source, raw string) tea.Cmd {
	u, ok := validURL(raw)
	if !ok {
		return m.toast(toast.Error, pluginName(src)+" asked to open an invalid URL: not opened")
	}
	open := m.opener
	if open == nil {
		open = systemOpener
	}
	return func() tea.Msg { return urlOpenedMsg{src: src, url: u, err: open(u)} }
}

func (m *Model) urlOpened(msg urlOpenedMsg) tea.Cmd {
	who := pluginName(msg.src)
	if msg.err != nil {
		m.clipSeq++
		why := "Could not open"
		if errors.Is(msg.err, errNoOpener) {
			why = "No browser opener found for"
		}
		return tea.Batch(tea.SetClipboard(msg.url),
			m.toast(toast.Warn, fmt.Sprintf("%s %s · URL copied to the clipboard", why, msg.url)))
	}
	return m.toast(toast.Info, who+" opened "+msg.url)
}

// ---- commands -----------------------------------------------------------------------

// runCommand runs a contributed command on the current selection.
func (m *Model) runCommand(c msgs.RunCommand) tea.Cmd {
	t := action.Target{Context: m.env.Session.Context}
	if v := m.top(); v != nil {
		sel := v.Selection()
		if sel.HasKind {
			t.Kind = sel.Kind
		}
		t.Refs = sel.Refs
	}
	m.inflight++
	eng, ctx, sid := m.eng, m.ctx, m.env.Session.ID
	run := func() tea.Msg {
		cctx, cancel := context.WithTimeout(ctx, CommandTimeout)
		defer cancel()
		r, err := eng.RunCommand(cctx, c.ID, t)
		return commandDoneMsg{session: sid, cmd: c, result: r, err: err}
	}
	return tea.Batch(run, m.startSpin())
}

func (m *Model) commandDone(msg commandDoneMsg) tea.Cmd {
	m.inflight = max(0, m.inflight-1)
	title := textutil.Clean(msg.cmd.Title)
	if msg.err != nil {
		return m.toast(toast.Error, title+": "+textutil.Clean(msg.err.Error()))
	}
	if msg.session != m.env.Session.ID {
		return nil
	}
	r := msg.result
	r.Message = textutil.Clean(r.Message)
	if r.Output != "" {
		r.Output = cleanBlock(r.Output)
	}
	p := action.Plan{Action: action.Descriptor{ID: msg.cmd.ID, Title: title, Source: msg.cmd.Source}}
	return m.handleResult(p, r)
}

// matchContribCommand runs a contributed command bound to a key, unless the
// key belongs to a built-in binding or an action of the selection.
func (m *Model) matchContribCommand(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	k := msg.String()
	if m.env.Keys.Bound(k) {
		return nil, false
	}
	if t := m.top(); t != nil {
		if sel := t.Selection(); sel.HasKind {
			if _, ok := m.env.Keys.MatchAction(msg, m.eng.Actions(sel.Kind)); ok {
				return nil, false
			}
		}
	}
	for _, c := range m.eng.Commands() {
		if c.Key != "" && c.Key == k {
			return m.runCommand(msgs.RunCommand{ID: c.ID, Title: c.Title, Source: c.Source}), true
		}
	}
	return nil, false
}

// ---- consent ----------------------------------------------------------------------------

func (m *Model) reviewPlugin(name string) tea.Cmd {
	for _, in := range m.eng.Plugins() {
		if in.Name == name {
			m.pal = nil
			m.setModal(modal.NewConsent(m.env.Theme, in))
			return nil
		}
	}
	return m.toast(toast.Warn, "Unknown plugin "+name)
}

func (m *Model) consented(msg modal.ConsentMsg) tea.Cmd {
	if !msg.OK {
		return nil
	}
	eng, name := m.eng, msg.Name
	m.inflight++
	return tea.Batch(func() tea.Msg { return grantDoneMsg{name: name, err: eng.GrantPlugin(name)} }, m.startSpin())
}

func (m *Model) granted(msg grantDoneMsg) tea.Cmd {
	m.inflight = max(0, m.inflight-1)
	if msg.err != nil {
		return m.toast(toast.Error, "Cannot approve "+msg.name+": "+textutil.Clean(msg.err.Error()))
	}
	return tea.Batch(m.toast(toast.Success, "Approved "+msg.name+" · it starts when first needed"),
		m.broadcast(msgs.PluginsChanged{}))
}

// pluginStartupToast says once, without blocking, that plugins wait for
// the user's approval.
func (m *Model) pluginStartupToast() tea.Cmd {
	n := 0
	for _, in := range m.eng.Plugins() {
		if in.State == engine.PluginNeedsGrant {
			n++
		}
	}
	switch n {
	case 0:
		return nil
	case 1:
		return m.toast(toast.Warn, "1 plugin needs your approval — open Plugins (:plugins)")
	}
	return m.toast(toast.Warn, fmt.Sprintf("%d plugins need your approval — open Plugins (:plugins)", n))
}

// ---- status segments ---------------------------------------------------------------------

type segSpan struct {
	x0, x1 int
	seg    engine.StatusSegment
}

// segmentsView renders the status segments (compact badges: health glyph
// and text) within maxW cells, and records their positions from x0.
func (m *Model) segmentsView(maxW, x0 int) string {
	th := m.env.Theme
	m.segSpans = m.segSpans[:0]
	if len(m.segments) == 0 || maxW < 8 {
		return ""
	}
	var b strings.Builder
	used := 0
	for _, sg := range m.segments {
		text := textutil.Truncate(textutil.Clean(sg.Text), 24, th.Icons.Ellipsis)
		if text == "" {
			continue
		}
		w := 2 + textutil.Width(text) + 2 // glyph, space, text, gap
		if used+w > maxW {
			break
		}
		st := th.HealthStyle(sg.Health)
		if sg.Health == render.HealthUnknown {
			st = th.S.Muted
		}
		b.WriteString(th.HealthBadge(sg.Health) + " " + st.Render(text) + "  ")
		m.segSpans = append(m.segSpans, segSpan{x0: x0 + used, x1: x0 + used + w - 2, seg: sg})
		used += w
	}
	return b.String()
}

// segmentClick shows the origin of a clicked status segment.
func (m *Model) segmentClick(x int) tea.Cmd {
	for _, s := range m.segSpans {
		if x >= s.x0 && x < s.x1 {
			text := textutil.Clean(s.seg.Text)
			if o := m.env.Theme.Origin(s.seg.Source); o != "" {
				text += " · from " + o
			}
			return m.toast(toast.Info, text)
		}
	}
	return nil
}

// ---- help ----------------------------------------------------------------------------------

// helpDescMax bounds the plugin entries of the help overlay, so that it
// keeps its columns.
const helpDescMax = 18

// pluginGroups list the contributed keys and status segments in the help
// overlay, one group per plugin titled with its origin badge ("◇
// argo-helper"): the actions of the selection, the commands (key, or
// "palette"), the status segments.
func (m *Model) pluginGroups(sel []actionBinding) []keys.Group {
	th := m.env.Theme
	var order []contrib.Source
	by := map[contrib.Source][]key.Binding{}
	add := func(src contrib.Source, b key.Binding) {
		if _, ok := by[src]; !ok {
			order = append(order, src)
		}
		h := b.Help()
		b.SetHelp(h.Key, textutil.Truncate(textutil.Clean(h.Desc), helpDescMax, th.Icons.Ellipsis))
		by[src] = append(by[src], b)
	}
	for _, a := range sel {
		add(a.src, a.binding)
	}
	for _, c := range m.eng.Commands() {
		if c.Source.IsBuiltin() {
			continue
		}
		k, label := "·", "palette"
		if c.Key != "" {
			k, label = c.Key, m.env.Keys.Label(c.Key)
		}
		add(c.Source, key.NewBinding(key.WithKeys(k), key.WithHelp(label, c.Title)))
	}
	for _, sg := range m.segments {
		if !sg.Source.IsBuiltin() {
			add(sg.Source, key.NewBinding(key.WithKeys("status"), key.WithHelp("status", sg.Text)))
		}
	}
	out := make([]keys.Group, 0, len(order))
	for _, src := range order {
		out = append(out, keys.Group{Title: textutil.Clean(th.Origin(src)), Bindings: by[src]})
	}
	return out
}

// actionBinding is an action of the selection for the help overlay.
type actionBinding struct {
	binding key.Binding
	src     contrib.Source
}

// selectionActions are the help bindings of the selection's actions.
func (m *Model) selectionActions() []actionBinding {
	t := m.top()
	if t == nil {
		return nil
	}
	sel := t.Selection()
	if !sel.HasKind {
		return nil
	}
	var out []actionBinding
	for _, d := range m.eng.Actions(sel.Kind) {
		if !keys.Listed(d) {
			continue
		}
		b := m.env.Keys.ActionBinding(d)
		if !b.Enabled() {
			b = key.NewBinding(key.WithKeys("·"), key.WithHelp("palette", d.Title))
		}
		out = append(out, actionBinding{binding: b, src: d.Source})
	}
	return out
}
