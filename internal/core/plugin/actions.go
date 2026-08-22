package plugin

import (
	"context"
	"fmt"
	"strings"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/plugin/host"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// pluginAction adapts a manifest action to action.Action: Preview calls
// action/preview (and collects the diffs of the plugin's dry-run writes),
// Run calls action/run with a run token covering the confirmed targets.
// The executor applies the guard rails and audits it like any action.
type pluginAction struct {
	m      *Manager
	plugin string
	def    manifest.Action
	fp     string // fingerprint: re-registered when the manifest changes
}

func newPluginAction(m *Manager, plugin string, def manifest.Action) *pluginAction {
	return &pluginAction{m: m, plugin: plugin, def: def, fp: fmt.Sprintf("%#v", def)}
}

// Descriptor implements action.Action.
func (a *pluginAction) Descriptor() action.Descriptor {
	d := action.Descriptor{
		ID: a.def.ID, Title: protocol.SanitizeLine(a.def.Title, protocol.MaxCellRunes), Key: a.def.Key,
		Destructive: a.def.Destructive, Writes: a.def.WritesCluster(), Multi: a.def.Multi,
		Source: source(a.plugin),
	}
	for _, p := range a.def.Params {
		ap := action.Param{Name: p.Name, Prompt: p.Prompt, Default: p.Default, Choices: p.Choices, Optional: !p.Required}
		if ap.Prompt == "" {
			ap.Prompt = p.Name
		}
		d.Params = append(d.Params, ap)
	}
	return d
}

// Applies implements action.Action.
func (a *pluginAction) Applies(k resource.Kind) bool { return appliesTo(a.def.Kinds, k.ID()) }

func (a *pluginAction) params(ctx context.Context, t action.Target) (*host.Instance, protocol.ActionParams, error) {
	in, err := a.m.instance(a.plugin)
	if err != nil {
		return nil, protocol.ActionParams{}, err
	}
	sess, err := a.m.session(t.Context)
	if err != nil {
		return nil, protocol.ActionParams{}, err
	}
	objs, err := wireRefs(ctx, sess, t.Kind, t.Refs, in.Permissions())
	if err != nil {
		return nil, protocol.ActionParams{}, err
	}
	p := protocol.ActionParams{Action: a.def.ID, Context: sess.Context, Kind: t.Kind.ID(), Targets: objs}
	if len(t.Params) > 0 {
		p.Params = make(map[string]string, len(t.Params))
		for k, v := range t.Params {
			p.Params[k] = v
		}
	}
	return in, p, nil
}

// Preview implements action.Action.
func (a *pluginAction) Preview(ctx context.Context, t action.Target) (action.Preview, error) {
	in, p, err := a.params(ctx, t)
	if err != nil {
		return action.Preview{}, err
	}
	pv, diffs, err := in.Preview(ctx, p)
	if err != nil {
		return action.Preview{}, fmt.Errorf("plugin %s: %w", a.plugin, err)
	}
	out := action.Preview{Summary: protocol.SanitizeBlock(pv.Summary, 64<<10)}
	if out.Summary == "" {
		out.Summary = fmt.Sprintf("%s (plugin %s) on %d object(s)", a.def.Title, a.plugin, len(t.Refs))
	}
	// The diff shown is the one Vigie computed for the plugin's dry-run
	// writes; the plugin's own diff is informational.
	if len(diffs) > 0 {
		out.Diff = protocol.SanitizeBlock(strings.Join(diffs, "\n"), protocol.MaxBlockBytes)
	} else if pv.Diff != "" {
		out.Diff = "# diff provided by plugin " + a.plugin + " (not verified by Vigie)\n" +
			protocol.SanitizeBlock(pv.Diff, protocol.MaxBlockBytes)
	}
	return out, nil
}

// Run implements action.Action. The run token lets the plugin's writes on
// the confirmed targets skip a second confirmation (protocol §13.2).
func (a *pluginAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	in, p, err := a.params(ctx, t)
	if err != nil {
		return action.Result{}, err
	}
	targets := make([]protocol.Ref, 0, len(p.Targets))
	for _, o := range p.Targets {
		targets = append(targets, o.Ref)
	}
	token, release, err := a.m.Shared().NewRunToken(host.RunScope{
		Plugin: a.plugin, Action: a.def.ID, Context: p.Context, Targets: targets,
		Writes: a.def.WritesCluster(), Destructive: a.def.Destructive,
	})
	if err != nil {
		return action.Result{}, err
	}
	defer release()
	p.RunToken = token
	var res protocol.RunResult
	if err := in.Call(ctx, protocol.MethodActionRun, a.def.ID, p, &res); err != nil {
		return action.Result{}, fmt.Errorf("plugin %s: %w", a.plugin, err)
	}
	return action.Result{
		Message: protocol.SanitizeLine(res.Message, protocol.MaxCellRunes),
		Output:  protocol.SanitizeBlock(res.Output, protocol.MaxBlockBytes),
	}, nil
}
