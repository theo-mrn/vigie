package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/components/modal"
	"github.com/theo-mrn/vigie/internal/tui/components/toast"
	"github.com/theo-mrn/vigie/internal/tui/views"
)

// The write path (§5.5, §9.11 #5): action key or palette entry → params
// prompt → eng.Plan in a command → confirmation dialog according to
// ConfirmMode (or a refusal when guard rails block) → eng.Execute in a
// command → toast, clipboard, terminal hand-over, follow-up plan. Errors
// become toasts; nothing here blocks the UI.

type (
	planMsg struct {
		session uint64
		plan    action.Plan
		err     error
	}
	execMsg struct {
		session uint64
		plan    action.Plan
		result  action.Result
		err     error
	}
	// paramsMsg carries the parameters resolved by eng.ActionParams for
	// the prompt that asked for them.
	paramsMsg struct {
		session uint64
		prompt  *modal.Prompt
		params  []action.Param
		err     error
	}
	termDoneMsg struct {
		session uint64
		plan    action.Plan
		then    func(ctx context.Context, termErr error) (action.Result, error)
		err     error
	}
)

func (m *Model) startAction(d action.Descriptor, explicit *action.Target) tea.Cmd {
	var t action.Target
	if explicit != nil {
		t = *explicit
	} else {
		var sel views.Selection
		if m.drawer.Focused() {
			sel = m.drawer.Selection()
		} else {
			v := m.top()
			if v == nil {
				return nil
			}
			sel = v.Selection()
		}
		if !sel.HasKind || len(sel.Refs) == 0 {
			return m.toast(toast.Warn, "Select an object first")
		}
		refs := sel.Refs
		if len(refs) > 1 && !d.Multi {
			if sel.Current == nil {
				return nil
			}
			refs = []resource.Ref{*sel.Current}
		}
		t = action.Target{Context: m.env.Session.Context, Kind: sel.Kind, Refs: refs}
	}
	if t.Context == "" {
		t.Context = m.env.Session.Context
	}
	if len(d.Params) > 0 && len(t.Params) == 0 {
		return m.resolveParams(d, t)
	}
	return m.plan(d.ID, t)
}

// ParamsTimeout bounds eng.ActionParams: past it, the static parameters
// are used.
const ParamsTimeout = 5 * time.Second

// resolveParams opens the parameters prompt in its loading state and asks
// the engine for defaults and choices (current replicas, secret keys,
// containers, ports) in a command.
func (m *Model) resolveParams(d action.Descriptor, t action.Target) tea.Cmd {
	p := modal.NewResolvingPrompt(m.env.Theme, d, t, m.env.Frame)
	m.pal = nil
	m.setModal(p)
	m.inflight++
	eng, ctx, sid := m.eng, m.ctx, m.env.Session.ID
	run := func() tea.Msg {
		cctx, cancel := context.WithTimeout(ctx, ParamsTimeout)
		defer cancel()
		params, err := eng.ActionParams(cctx, d.ID, t)
		return paramsMsg{session: sid, prompt: p, params: params, err: err}
	}
	return tea.Batch(run, m.startSpin())
}

func (m *Model) paramsResolved(msg paramsMsg) tea.Cmd {
	m.inflight = max(0, m.inflight-1)
	if msg.session != m.env.Session.ID || m.modal != modal.Modal(msg.prompt) {
		return nil // cancelled, or another context
	}
	msg.prompt.Resolved(msg.params, msg.err)
	if cmd, done := msg.prompt.Done(); done {
		m.modal = nil // every parameter had a single choice
		return cmd
	}
	return nil
}

func (m *Model) plan(id string, t action.Target) tea.Cmd {
	m.inflight++
	eng, ctx, sid := m.eng, m.ctx, m.env.Session.ID
	run := func() tea.Msg {
		p, err := eng.Plan(ctx, id, t)
		return planMsg{session: sid, plan: p, err: err}
	}
	return tea.Batch(run, m.startSpin())
}

func (m *Model) planned(msg planMsg) tea.Cmd {
	m.inflight = max(0, m.inflight-1)
	if msg.session != m.env.Session.ID {
		return nil // planned for a context that is no longer active
	}
	if msg.err != nil {
		return m.toast(toast.Error, msg.err.Error())
	}
	return m.confirm(msg.plan)
}

// confirm shows the plan according to its ConfirmMode.
func (m *Model) confirm(p action.Plan) tea.Cmd {
	if p.Blocked == "" && p.Confirm == action.ConfirmNone {
		return m.execute(p)
	}
	m.pal = nil
	m.setModal(modal.NewConfirm(m.env.Theme, p, m.env.Session.Context))
	return nil
}

func (m *Model) execute(p action.Plan) tea.Cmd {
	if p.Blocked != "" {
		return m.toast(toast.Error, "Blocked: "+p.Blocked)
	}
	m.inflight++
	eng, ctx, sid := m.eng, m.ctx, m.env.Session.ID
	run := func() tea.Msg {
		r, err := eng.Execute(ctx, p)
		return execMsg{session: sid, plan: p, result: r, err: err}
	}
	return tea.Batch(run, m.startSpin())
}

// clipClearMsg clears the clipboard after a sensitive copy, unless
// something else was copied since (seq).
type clipClearMsg struct{ seq int }

// ClipboardClearAfter is how long a copied secret stays in the clipboard.
const ClipboardClearAfter = 30 * time.Second

func (m *Model) executed(msg execMsg) tea.Cmd {
	m.inflight = max(0, m.inflight-1)
	if msg.err != nil {
		// An error may come with an output (failed drain, T1 command exit
		// status) or a follow-up plan (edit conflict → forced apply).
		cmds := []tea.Cmd{m.toast(toast.Error, msg.err.Error())}
		if msg.session == m.env.Session.ID {
			switch {
			case msg.result.Output != "":
				m.pal = nil
				m.setModal(modal.NewOutput(m.env.Theme, msg.plan.Action.Title+" — failed", msg.result.Output, msg.err.Error()))
			case msg.result.Next != nil:
				cmds = append(cmds, m.confirm(*msg.result.Next))
			}
		}
		return tea.Batch(cmds...)
	}
	if msg.session != m.env.Session.ID {
		return nil
	}
	if len(msg.plan.Target.Refs) > 1 {
		if lv, ok := m.top().(interface{ ClearMarks() }); ok {
			lv.ClearMarks()
		}
	}
	return m.handleResult(msg.plan, msg.result)
}

func (m *Model) handleResult(p action.Plan, r action.Result) tea.Cmd {
	var cmds []tea.Cmd
	if r.Copy != "" {
		m.clipSeq++
		cmds = append(cmds, tea.SetClipboard(r.Copy))
		if r.Message == "" {
			r.Message = "Copied to the clipboard"
		}
		if sensitiveCopy(p.Action) {
			seq := m.clipSeq
			cmds = append(cmds, tea.Tick(ClipboardClearAfter, func(time.Time) tea.Msg { return clipClearMsg{seq: seq} }))
			r.Message += " · clipboard will be cleared in 30s"
		}
	}
	if r.Message != "" {
		if p.Action.ID == actionPortForward {
			r.Message += " · see palette › Port-forwards"
		}
		cmds = append(cmds, m.toast(toast.Success, r.Message))
	}
	if r.Output != "" {
		m.pal = nil
		m.setModal(modal.NewOutput(m.env.Theme, p.Action.Title, r.Output, ""))
		if r.Terminal == nil && r.Next == nil {
			return tea.Batch(cmds...)
		}
	}
	switch {
	case r.Terminal != nil:
		sid, then := m.env.Session.ID, r.Then
		cmds = append(cmds, tea.Exec(r.Terminal, func(err error) tea.Msg {
			return termDoneMsg{session: sid, plan: p, then: then, err: err}
		}))
	case r.Next != nil:
		cmds = append(cmds, m.confirm(*r.Next))
	}
	return tea.Batch(cmds...)
}

// terminalDone runs Result.Then after a terminal hand-over.
func (m *Model) terminalDone(msg termDoneMsg) tea.Cmd {
	if msg.then == nil {
		if msg.err != nil {
			return m.toast(toast.Error, fmt.Sprintf("%s: %v", msg.plan.Action.Title, msg.err))
		}
		return nil
	}
	m.inflight++
	ctx, then, p, sid := m.ctx, msg.then, msg.plan, msg.session
	termErr := msg.err
	run := func() tea.Msg {
		r, err := then(ctx, termErr)
		return execMsg{session: sid, plan: action.Plan{Action: p.Action, Target: action.Target{Refs: p.Target.Refs[:min(1, len(p.Target.Refs))]}}, result: r, err: err}
	}
	return tea.Batch(run, m.startSpin())
}

// actionPortForward is the built-in port-forward action ID.
const actionPortForward = "pod.port-forward"

// sensitiveCopy reports whether a copied value must not linger in the
// clipboard: secret values and audited actions.
func sensitiveCopy(d action.Descriptor) bool {
	return d.Audit && d.ID != actionPortForward || strings.HasPrefix(d.ID, "secret.")
}
