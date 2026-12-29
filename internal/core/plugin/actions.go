package plugin

import (
	"context"
	"crypto/rand"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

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

	mu        sync.Mutex
	previewed map[string]previewedWrites // by action.Preview.Token
}

// previewedWrites are the writes one preview showed, kept until the user
// answers its confirmation.
type previewedWrites struct {
	writes  []string
	expires time.Time
}

// previewTTL bounds how long a preview can wait for its confirmation; past
// it, the writes are confirmed one by one.
const previewTTL = 30 * time.Minute

func (a *pluginAction) remember(writes []string) string {
	token := rand.Text()
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	maps.DeleteFunc(a.previewed, func(_ string, p previewedWrites) bool { return now.After(p.expires) })
	if a.previewed == nil {
		a.previewed = map[string]previewedWrites{}
	}
	a.previewed[token] = previewedWrites{writes: writes, expires: now.Add(previewTTL)}
	return token
}

// take returns the writes of a preview, once.
func (a *pluginAction) take(token string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	p := a.previewed[token]
	delete(a.previewed, token)
	if time.Now().After(p.expires) {
		return nil
	}
	return p.writes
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
func (a *pluginAction) Applies(k resource.Kind) bool {
	return a.m.current().targets(a.plugin, a.def.Kinds, a.def.Views, k.ID())
}

func (a *pluginAction) params(ctx context.Context, t action.Target) (*host.Instance, protocol.ActionParams, error) {
	in, err := a.m.instance(a.plugin)
	if err != nil {
		return nil, protocol.ActionParams{}, err
	}
	sess, err := a.m.session(t.Context)
	if err != nil {
		return nil, protocol.ActionParams{}, err
	}
	p := protocol.ActionParams{Action: a.def.ID, Context: sess.Context}
	if viewID, ok := resource.ParseViewRowKind(t.Kind.ID()); ok {
		if p.Rows, err = a.m.rows.get(viewID, sess.Context, t.Refs); err != nil {
			return nil, protocol.ActionParams{}, err
		}
		p.View = viewID
		p.Targets, p.Kind = behindRows(ctx, sess, p.Rows, in.Permissions())
	} else {
		p.Kind = t.Kind.ID()
		if p.Targets, err = wireRefs(ctx, sess, t.Kind, t.Refs, in.Permissions()); err != nil {
			return nil, protocol.ActionParams{}, err
		}
	}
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
	res, err := in.Preview(ctx, p)
	if err != nil {
		return action.Preview{}, hookError{a.plugin, err}
	}
	pv, diffs := res.Preview, res.Diffs
	out := action.Preview{Summary: protocol.SanitizeBlock(pv.Summary, 64<<10)}
	if out.Summary == "" {
		out.Summary = fmt.Sprintf("%s (plugin %s) on %d object(s)", a.def.Title, a.plugin, len(t.Refs))
	}
	if p.View != "" && a.def.WritesCluster() {
		if s := behindSummary(p.Targets); s != "" {
			out.Summary += "\n" + s
		}
	}
	// The diff shown is the one Vigie computed for the plugin's dry-run
	// writes; the plugin's own diff is informational.
	if len(diffs) > 0 {
		out.Diff = protocol.SanitizeBlock(strings.Join(diffs, "\n"), protocol.MaxBlockBytes)
	} else if pv.Diff != "" {
		out.Diff = "# diff provided by plugin " + a.plugin + " (not verified by Vigie)\n" +
			protocol.SanitizeBlock(pv.Diff, protocol.MaxBlockBytes)
	}
	if len(res.Writes) > 0 {
		out.Token = a.remember(res.Writes)
	}
	return out, nil
}

// Run implements action.Action. The run token lets the plugin's writes on
// the confirmed targets skip a second confirmation (protocol §13.1).
func (a *pluginAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	return a.run(ctx, t, nil)
}

// RunPreviewed implements action.PreviewedRunner: the exact writes shown by
// the confirmed preview are covered too.
func (a *pluginAction) RunPreviewed(ctx context.Context, t action.Target, token string) (action.Result, error) {
	return a.run(ctx, t, a.take(token))
}

func (a *pluginAction) run(ctx context.Context, t action.Target, previewed []string) (action.Result, error) {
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
		Writes: a.def.WritesCluster(), Destructive: a.def.Destructive, Previewed: previewed,
	})
	if err != nil {
		return action.Result{}, err
	}
	defer release()
	p.RunToken = token
	var res protocol.RunResult
	if err := in.Call(ctx, protocol.MethodActionRun, a.def.ID, p, &res); err != nil {
		return action.Result{}, hookError{a.plugin, err}
	}
	return action.Result{
		Message: protocol.SanitizeLine(res.Message, protocol.MaxCellRunes),
		Output:  protocol.SanitizeBlock(res.Output, protocol.MaxBlockBytes),
	}, nil
}
