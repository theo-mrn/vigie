package sdktest

import (
	"context"
	"fmt"
	"slices"

	"github.com/theo-mrn/vigie/pkg/sdk"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

func (h *Host) hookCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(h.ctx, h.opts.Timeout)
}

// wire prepares objects as Vigie would: content only with k8s:read on the
// kind, Secret values masked unless k8s:secrets.
func (h *Host) wire(objs []sdk.Object) ([]protocol.Object, error) {
	out := make([]protocol.Object, len(objs))
	for i, o := range objs {
		w := o.Wire()
		if !h.perms.CanRead(w.Kind) {
			w.Raw = nil
		} else if len(w.Raw) > 0 {
			raw, err := protocol.PrepareObject(w.Raw, w.Kind, h.perms.RevealSecrets())
			if err != nil {
				return nil, err
			}
			w.Raw = raw
		}
		out[i] = w
	}
	return out, nil
}

func (h *Host) declared(section, id string) error {
	if h.opts.Manifest == nil {
		return nil
	}
	c := h.opts.Manifest.Capabilities()
	var ids []string
	switch section {
	case "columns":
		ids = c.Columns
	case "actions":
		ids = c.Actions
	case "detailTabs":
		ids = c.DetailTabs
	case "rules":
		ids = c.Rules
	case "findingsProviders":
		ids = c.FindingsProviders
	case "commands":
		ids = c.Commands
	case "views":
		ids = c.Views
	case "statusSegments":
		ids = c.StatusSegments
	}
	if !slices.Contains(ids, id) {
		return fmt.Errorf("sdktest: %s/%s is not declared in the manifest: Vigie would never call it", section, id)
	}
	return nil
}

// ComputeColumn calls "columns/compute" and validates the cells.
func (h *Host) ComputeColumn(column, kind string, objs ...sdk.Object) (map[string]sdk.Cell, error) {
	res, err := h.ComputeColumnResult(column, kind, objs...)
	return res.Values, err
}

// ComputeColumnResult is ComputeColumn returning the full result
// (maxAgeSeconds included).
func (h *Host) ComputeColumnResult(column, kind string, objs ...sdk.Object) (protocol.ColumnsComputeResult, error) {
	if err := h.declared("columns", column); err != nil {
		return protocol.ColumnsComputeResult{}, err
	}
	if h.opts.Manifest != nil {
		for _, c := range h.opts.Manifest.Contributes.Columns {
			if c.ID == column && c.Kind != kind {
				return protocol.ColumnsComputeResult{}, fmt.Errorf("sdktest: column %s is declared for %s, not %s", column, c.Kind, kind)
			}
		}
	}
	wobjs, err := h.wire(objs)
	if err != nil {
		return protocol.ColumnsComputeResult{}, err
	}
	ctx, cancel := h.hookCtx()
	defer cancel()
	var res protocol.ColumnsComputeResult
	if err := h.conn.Call(ctx, protocol.MethodColumnsCompute, protocol.ColumnsComputeParams{
		Column: column, Context: h.Session().Context, Kind: kind, Objects: wobjs,
	}, &res); err != nil {
		return res, err
	}
	for uid, c := range res.Values {
		if err := c.Validate(); err != nil {
			return res, invalid("cell %s: %v", uid, err)
		}
	}
	return res, nil
}

// RenderDetails calls "details/render".
func (h *Host) RenderDetails(tab string, obj sdk.Object) (sdk.Details, error) {
	if err := h.declared("detailTabs", tab); err != nil {
		return sdk.Details{}, err
	}
	w, err := h.wire([]sdk.Object{obj})
	if err != nil {
		return sdk.Details{}, err
	}
	ctx, cancel := h.hookCtx()
	defer cancel()
	var d sdk.Details
	if err := h.conn.Call(ctx, protocol.MethodDetailsRender, protocol.DetailsRenderParams{
		Tab: tab, Context: h.Session().Context, Object: w[0],
	}, &d); err != nil {
		return d, err
	}
	if err := d.Validate(); err != nil {
		return d, invalid("%v", err)
	}
	return d, nil
}

func (h *Host) actionParams(action string, objs []sdk.Object, params map[string]string) (protocol.ActionParams, error) {
	if err := h.declared("actions", action); err != nil {
		return protocol.ActionParams{}, err
	}
	if len(objs) == 0 {
		return protocol.ActionParams{}, fmt.Errorf("sdktest: action %s needs at least one target", action)
	}
	kind := objs[0].Kind
	for _, o := range objs[1:] {
		if o.Kind != kind {
			return protocol.ActionParams{}, fmt.Errorf("sdktest: targets of different kinds")
		}
	}
	if a, ok := h.manifestAction(action); ok {
		if !slices.Contains(a.Kinds, kind) && !slices.Contains(a.Kinds, "*") {
			return protocol.ActionParams{}, fmt.Errorf("sdktest: action %s does not apply to %s", action, kind)
		}
		if len(objs) > 1 && !a.Multi {
			return protocol.ActionParams{}, fmt.Errorf("sdktest: action %s is not multi", action)
		}
	}
	w, err := h.wire(objs)
	if err != nil {
		return protocol.ActionParams{}, err
	}
	return protocol.ActionParams{Action: action, Context: h.Session().Context, Kind: kind, Targets: w, Params: params}, nil
}

func (h *Host) manifestAction(id string) (manifest.Action, bool) {
	if h.opts.Manifest == nil {
		return manifest.Action{}, false
	}
	return h.opts.Manifest.Action(id)
}

// PreviewAction calls "action/preview".
func (h *Host) PreviewAction(action string, targets []sdk.Object, params map[string]string) (sdk.Preview, error) {
	ap, err := h.actionParams(action, targets, params)
	if err != nil {
		return sdk.Preview{}, err
	}
	ctx, cancel := h.hookCtx()
	defer cancel()
	var pv sdk.Preview
	if err := h.conn.Call(ctx, protocol.MethodActionPreview, ap, &pv); err != nil {
		return pv, err
	}
	if err := pv.Validate(); err != nil {
		return pv, invalid("%v", err)
	}
	return pv, nil
}

// RunAction runs an action through Vigie's flow: for actions that write
// (per the manifest; every action without a manifest), refuse in read-only
// sessions, call "action/preview", ask the user (Options.Confirm; a
// declined prompt returns protocol.CodeRejected without running), then
// call "action/run" with a run token covering the confirmed targets.
func (h *Host) RunAction(action string, targets []sdk.Object, params map[string]string) (sdk.Result, error) {
	ap, err := h.actionParams(action, targets, params)
	if err != nil {
		return sdk.Result{}, err
	}
	scope := runScope{writes: true}
	if a, ok := h.manifestAction(action); ok {
		scope = runScope{writes: a.WritesCluster(), destructive: a.Destructive}
	}
	for _, t := range ap.Targets {
		scope.targets = append(scope.targets, t.Ref)
	}
	if scope.writes {
		if h.Session().ReadOnly {
			return sdk.Result{}, protocol.NewError(protocol.CodeReadOnly, "read-only session")
		}
		pv, err := h.PreviewAction(action, targets, params)
		if err != nil {
			return sdk.Result{}, err
		}
		if !h.ask(Prompt{Kind: PromptAction, Title: action, Message: pv.Summary, Diff: pv.Diff, Destructive: scope.destructive}) {
			return sdk.Result{}, protocol.NewError(protocol.CodeRejected, "the user declined")
		}
	}
	ap.RunToken = newToken()
	h.mu.Lock()
	h.runs[ap.RunToken] = scope
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.runs, ap.RunToken)
		h.mu.Unlock()
	}()
	ctx, cancel := h.hookCtx()
	defer cancel()
	var res sdk.Result
	if err := h.conn.Call(ctx, protocol.MethodActionRun, ap, &res); err != nil {
		return res, err
	}
	if err := res.Validate(); err != nil {
		return res, invalid("%v", err)
	}
	return res, nil
}

// RunCommand calls "command/run" with the current session and the given
// selection (may be empty). Commands have no confirmed targets: every write
// they make is confirmed on its own.
func (h *Host) RunCommand(command string, selection ...sdk.Object) (sdk.Result, error) {
	if err := h.declared("commands", command); err != nil {
		return sdk.Result{}, err
	}
	w, err := h.wire(selection)
	if err != nil {
		return sdk.Result{}, err
	}
	kind := ""
	if len(selection) > 0 {
		kind = selection[0].Kind
	}
	token := newToken()
	h.mu.Lock()
	h.runs[token] = runScope{}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.runs, token)
		h.mu.Unlock()
	}()
	s := h.Session()
	ctx, cancel := h.hookCtx()
	defer cancel()
	var res sdk.Result
	if err := h.conn.Call(ctx, protocol.MethodCommandRun, protocol.CommandRunParams{
		Command: command, Context: s.Context, Namespace: s.Namespace, Kind: kind, Selection: w, RunToken: token,
	}, &res); err != nil {
		return res, err
	}
	if err := res.Validate(); err != nil {
		return res, invalid("%v", err)
	}
	return res, nil
}

// CheckRule calls "security/check". Findings must target objects of the
// batch (Vigie drops the others; the fake host reports them as an error).
func (h *Host) CheckRule(rule string, objs ...sdk.Object) ([]sdk.Finding, error) {
	if err := h.declared("rules", rule); err != nil {
		return nil, err
	}
	w, err := h.wire(objs)
	if err != nil {
		return nil, err
	}
	ctx, cancel := h.hookCtx()
	defer cancel()
	var res protocol.FindingsResult
	if err := h.conn.Call(ctx, protocol.MethodSecurityCheck, protocol.SecurityCheckParams{
		Rule: rule, Context: h.Session().Context, Objects: w,
	}, &res); err != nil {
		return nil, err
	}
	for i, f := range res.Findings {
		if err := f.Validate(); err != nil {
			return res.Findings, invalid("finding %d: %v", i, err)
		}
		if !slices.ContainsFunc(objs, func(o sdk.Object) bool {
			return o.Kind == f.Target.Kind && o.Namespace == f.Target.Namespace && o.Name == f.Target.Name
		}) {
			return res.Findings, invalid("finding %d targets %s, which is not in the batch", i, f.Target)
		}
	}
	return res.Findings, nil
}

// Findings calls "security/findings" for the current namespace.
func (h *Host) Findings(provider string) ([]sdk.Finding, error) {
	if err := h.declared("findingsProviders", provider); err != nil {
		return nil, err
	}
	s := h.Session()
	ctx, cancel := h.hookCtx()
	defer cancel()
	var res protocol.FindingsResult
	if err := h.conn.Call(ctx, protocol.MethodSecurityFindings, protocol.SecurityFindingsParams{
		Provider: provider, Context: s.Context, Namespace: s.Namespace,
	}, &res); err != nil {
		return nil, err
	}
	for i, f := range res.Findings {
		if err := f.Validate(); err != nil {
			return res.Findings, invalid("finding %d: %v", i, err)
		}
	}
	return res.Findings, nil
}

// ViewRows calls "view/rows" for the current namespace and checks the
// cells against the view's declared columns when a manifest is set.
func (h *Host) ViewRows(view string) ([]sdk.Row, error) {
	if err := h.declared("views", view); err != nil {
		return nil, err
	}
	s := h.Session()
	ctx, cancel := h.hookCtx()
	defer cancel()
	var res protocol.ViewRowsResult
	if err := h.conn.Call(ctx, protocol.MethodViewRows, protocol.ViewRowsParams{
		View: view, Context: s.Context, Namespace: s.Namespace,
	}, &res); err != nil {
		return nil, err
	}
	var cols []string
	if h.opts.Manifest != nil {
		for _, v := range h.opts.Manifest.Contributes.Views {
			if v.ID == view {
				for _, c := range v.Columns {
					cols = append(cols, c.ID)
				}
			}
		}
	}
	for i, r := range res.Rows {
		if err := r.Validate(); err != nil {
			return res.Rows, invalid("row %d: %v", i, err)
		}
		for col := range r.Cells {
			if cols != nil && !slices.Contains(cols, col) {
				return res.Rows, invalid("row %d: column %q is not declared", i, col)
			}
		}
	}
	return res.Rows, nil
}

// RenderStatus calls "status/render".
func (h *Host) RenderStatus(segment string) (sdk.Cell, error) {
	if err := h.declared("statusSegments", segment); err != nil {
		return sdk.Cell{}, err
	}
	s := h.Session()
	ctx, cancel := h.hookCtx()
	defer cancel()
	var res protocol.StatusRenderResult
	if err := h.conn.Call(ctx, protocol.MethodStatusRender, protocol.StatusRenderParams{
		Segment: segment, Context: s.Context, Namespace: s.Namespace,
	}, &res); err != nil {
		return sdk.Cell{}, err
	}
	if err := res.Cell.Validate(); err != nil {
		return res.Cell, invalid("%v", err)
	}
	return res.Cell, nil
}

// ChangeContext switches the session and sends "context/changed" (if the
// plugin asked for it). Use [Eventually] to wait for its effects.
func (h *Host) ChangeContext(s protocol.SessionInfo) error {
	h.mu.Lock()
	h.session = s
	h.mu.Unlock()
	if !h.caps.ContextChanged {
		return nil
	}
	ctx, cancel := h.hookCtx()
	defer cancel()
	return h.conn.Notify(ctx, protocol.MethodContextChanged, protocol.ContextChangedParams{Session: s})
}
