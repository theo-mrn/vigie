package engine

import (
	"context"
	"errors"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/plugin"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// Contributions served by the plugin host (§9.3, ADR 0007 #9). Without a
// plugin manager (Options.Plugins nil) every list is empty.

// errNoPlugins is returned when no plugin manager is wired.
var errNoPlugins = errors.New("plugins are not available")

func (e *engine) plugins() (*plugin.Manager, error) {
	if e.plug.mgr == nil {
		return nil, errNoPlugins
	}
	return e.plug.mgr, nil
}

// Commands implements Contributions.
func (e *engine) Commands() []Command {
	m, err := e.plugins()
	if err != nil {
		return nil
	}
	cmds := m.Commands()
	out := make([]Command, 0, len(cmds))
	for _, c := range cmds {
		out = append(out, Command{ID: c.ID, Title: c.Title, Key: c.Key, Source: contrib.Plugin(c.Plugin)})
	}
	return out
}

// RunCommand implements Contributions.
func (e *engine) RunCommand(ctx context.Context, id string, sel action.Target) (action.Result, error) {
	m, err := e.plugins()
	if err != nil {
		return action.Result{}, err
	}
	if sel.Context == "" {
		if st, _ := e.current(); st != nil {
			sel.Context = st.name
		}
	}
	return m.RunCommand(ctx, id, sel)
}

// DetailTabs implements Contributions.
func (e *engine) DetailTabs(k resource.Kind) []TabInfo {
	m, err := e.plugins()
	if err != nil {
		return nil
	}
	tabs := m.DetailTabs(k.ID())
	out := make([]TabInfo, 0, len(tabs))
	for _, t := range tabs {
		out = append(out, TabInfo{ID: t.ID, Title: t.Title, Kinds: t.Kinds, Source: contrib.Plugin(t.Plugin)})
	}
	return out
}

// RenderTab implements Contributions.
func (e *engine) RenderTab(ctx context.Context, tabID string, ref resource.Ref) (TabContent, error) {
	m, err := e.plugins()
	if err != nil {
		return TabContent{}, err
	}
	t, err := m.RenderTab(ctx, tabID, ref)
	if err != nil {
		return TabContent{}, said(err)
	}
	out := TabContent{Details: t.Details}
	for _, l := range t.Lines {
		out.Lines = append(out.Lines, TextLine{Spans: l})
	}
	return out, nil
}

// Views implements Contributions.
func (e *engine) Views() []ViewInfo {
	m, err := e.plugins()
	if err != nil {
		return nil
	}
	views := m.Views()
	out := make([]ViewInfo, 0, len(views))
	for _, v := range views {
		out = append(out, ViewInfo{ID: v.ID, Title: v.Title, Alias: v.Alias, Source: contrib.Plugin(v.Plugin)})
	}
	return out
}

// ViewRows implements Contributions.
func (e *engine) ViewRows(ctx context.Context, viewID string) (Snapshot, error) {
	m, err := e.plugins()
	if err != nil {
		return Snapshot{}, err
	}
	st, id := e.current()
	if st == nil {
		return Snapshot{}, ErrNoSession
	}
	v, err := m.ViewRows(ctx, viewID)
	if err != nil {
		return Snapshot{SessionID: id}, said(err)
	}
	return Snapshot{SessionID: id, Namespace: (pluginBackend{e}).Namespace(), Kind: v.RowKind, Columns: v.Columns, Rows: v.Rows, Refs: v.Refs, Synced: true}, nil
}

// StatusSegments implements Contributions.
func (e *engine) StatusSegments() []StatusSegment {
	m, err := e.plugins()
	if err != nil {
		return nil
	}
	segs := m.StatusSegments()
	out := make([]StatusSegment, 0, len(segs))
	for _, s := range segs {
		out = append(out, StatusSegment{ID: s.ID, Text: s.Text, Health: s.Health, Source: contrib.Plugin(s.Plugin)})
	}
	return out
}

// UIEvents implements Contributions. The channel is closed by Close.
func (e *engine) UIEvents() <-chan UIEvent { return e.plug.events }

// RespondConfirm implements Contributions.
func (e *engine) RespondConfirm(id string, ok bool) {
	if m, err := e.plugins(); err == nil {
		m.RespondConfirm(id, ok)
	}
}

// Plugins implements Contributions.
func (e *engine) Plugins() []PluginInfo {
	m, err := e.plugins()
	if err != nil {
		return nil
	}
	infos := m.Plugins()
	out := make([]PluginInfo, 0, len(infos))
	for _, in := range infos {
		pi := PluginInfo{
			Name: in.Name, Version: in.Version, Description: in.Description, Tier: in.Tier,
			State: pluginState(in.State), StateDetail: in.StateDetail, Signed: in.Signed, SignedBy: in.SignedBy,
			Contributions: in.Contributions, Crashes: in.Crashes, Dev: in.Dev,
		}
		if in.Builtin {
			pi.Builtin, pi.Tier = true, "built-in"
			pi.Signed, pi.SignedBy = true, "Vigie (part of this binary)"
		}
		for _, p := range in.Permissions {
			pi.Permissions = append(pi.Permissions, PluginPermission{Raw: p.Raw, Risk: p.Risk, Granted: p.Granted, Summary: p.Summary})
		}
		out = append(out, pi)
	}
	return out
}

func pluginState(s plugin.State) PluginState {
	switch s {
	case plugin.StateRunning:
		return PluginRunning
	case plugin.StateDisabled:
		return PluginDisabled
	case plugin.StateCrashed:
		return PluginCrashed
	case plugin.StateNeedsGrant:
		return PluginNeedsGrant
	case plugin.StateInvalid:
		return PluginInvalid
	default:
		return PluginStopped
	}
}

// SetPluginEnabled implements Contributions.
func (e *engine) SetPluginEnabled(name string, enabled bool) error {
	m, err := e.plugins()
	if err != nil {
		return err
	}
	if enabled {
		return m.Enable(name)
	}
	return m.Disable(name)
}

// GrantPlugin implements Contributions.
func (e *engine) GrantPlugin(name string) error {
	m, err := e.plugins()
	if err != nil {
		return err
	}
	return m.Grant(name)
}

// PluginLogs implements Contributions.
func (e *engine) PluginLogs(name string, n int) []string {
	m, err := e.plugins()
	if err != nil {
		return nil
	}
	return m.Logs(name, n)
}

// pluginSaid is an error in the words of a plugin.
type pluginSaid struct {
	message string
	err     error
}

func (e pluginSaid) Error() string { return "Not available: " + e.message }
func (e pluginSaid) Unwrap() error { return e.err }

// said leaves out of an error what only means something to who writes
// plugins: the code of an answer such as "no Falco pod found".
func said(err error) error {
	var p *protocol.Error
	if errors.As(err, &p) && p.Message != "" && (p.Code == protocol.CodeInternalError || p.Code == protocol.CodeUnavailable) {
		return pluginSaid{p.Message, err}
	}
	return err
}
