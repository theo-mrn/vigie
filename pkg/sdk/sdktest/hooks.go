package sdktest

import (
	"context"
	"fmt"
	"slices"
	"strings"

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
			raw, err := protocol.PrepareObject(w.Raw, w.Kind, h.perms.RevealSecret)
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
	case "problemDetectors":
		ids = c.ProblemDetectors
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

// RenderRowDetails calls "details/render" for a row of a view. The object
// behind the row (its Ref), when it is in the fake cluster, is sent too.
func (h *Host) RenderRowDetails(tab, view string, row sdk.Row) (sdk.Details, error) {
	if err := h.declared("detailTabs", tab); err != nil {
		return sdk.Details{}, err
	}
	if err := h.declared("views", view); err != nil {
		return sdk.Details{}, err
	}
	if h.opts.Manifest != nil && !slices.ContainsFunc(h.opts.Manifest.Contributes.DetailTabs, func(t manifest.DetailTab) bool {
		return t.ID == tab && slices.Contains(t.Views, view)
	}) {
		return sdk.Details{}, fmt.Errorf("sdktest: tab %s is not shown for view %s", tab, view)
	}
	objs, err := h.behind([]sdk.Row{row})
	if err != nil {
		return sdk.Details{}, err
	}
	p := protocol.DetailsRenderParams{Tab: tab, Context: h.Session().Context, View: view, Row: &row}
	if len(objs) > 0 {
		p.Object = objs[0]
	}
	ctx, cancel := h.hookCtx()
	defer cancel()
	var d sdk.Details
	if err := h.conn.Call(ctx, protocol.MethodDetailsRender, p, &d); err != nil {
		return d, err
	}
	if err := d.Validate(); err != nil {
		return d, invalid("%v", err)
	}
	return d, nil
}

// behind returns the objects the rows point at, as Vigie sends them: a
// reference without content when the object is not in the fake cluster.
func (h *Host) behind(rows []sdk.Row) ([]protocol.Object, error) {
	out := []protocol.Object{}
	for _, r := range rows {
		if r.Ref == nil {
			continue
		}
		o, ok := h.Object(r.Ref.Kind, r.Ref.Namespace, r.Ref.Name)
		if !ok {
			out = append(out, protocol.Object{Ref: *r.Ref})
			continue
		}
		w, err := h.wire([]sdk.Object{o})
		if err != nil {
			return nil, err
		}
		out = append(out, w...)
	}
	return out, nil
}

func (h *Host) rowActionParams(action, view string, rows []sdk.Row, params map[string]string) (protocol.ActionParams, error) {
	if err := h.declared("actions", action); err != nil {
		return protocol.ActionParams{}, err
	}
	if err := h.declared("views", view); err != nil {
		return protocol.ActionParams{}, err
	}
	if len(rows) == 0 {
		return protocol.ActionParams{}, fmt.Errorf("sdktest: action %s needs at least one row", action)
	}
	if a, ok := h.manifestAction(action); ok {
		if !slices.Contains(a.Views, view) {
			return protocol.ActionParams{}, fmt.Errorf("sdktest: action %s does not apply to view %s", action, view)
		}
		if len(rows) > 1 && !a.Multi {
			return protocol.ActionParams{}, fmt.Errorf("sdktest: action %s is not multi", action)
		}
	}
	objs, err := h.behind(rows)
	if err != nil {
		return protocol.ActionParams{}, err
	}
	kind := ""
	for i, o := range objs {
		if i == 0 {
			kind = o.Kind
		} else if o.Kind != kind {
			kind = ""
			break
		}
	}
	return protocol.ActionParams{
		Action: action, Context: h.Session().Context, Kind: kind, Targets: objs, Params: params, View: view, Rows: rows,
	}, nil
}

// PreviewRowAction calls "action/preview" on rows of a view.
func (h *Host) PreviewRowAction(action, view string, rows []sdk.Row, params map[string]string) (sdk.Preview, error) {
	ap, err := h.rowActionParams(action, view, rows, params)
	if err != nil {
		return sdk.Preview{}, err
	}
	return h.preview(ap)
}

// RunRowAction runs an action on rows of a view, through the same flow as
// [Host.RunAction]. The confirmation covers writes on the objects behind
// the rows.
func (h *Host) RunRowAction(action, view string, rows []sdk.Row, params map[string]string) (sdk.Result, error) {
	ap, err := h.rowActionParams(action, view, rows, params)
	if err != nil {
		return sdk.Result{}, err
	}
	return h.run(ap)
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
	return h.preview(ap)
}

func (h *Host) preview(ap protocol.ActionParams) (sdk.Preview, error) {
	pv, _, err := h.previewWrites(ap)
	return pv, err
}

// previewWrites also returns the dry-run writes made by the preview.
func (h *Host) previewWrites(ap protocol.ActionParams) (pv sdk.Preview, w *dryWrites, err error) {
	ctx, cancel := h.hookCtx()
	defer cancel()
	w = &dryWrites{}
	h.mu.Lock()
	h.previewing = w
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.previewing = nil
		h.mu.Unlock()
	}()
	if err := h.conn.Call(ctx, protocol.MethodActionPreview, ap, &pv); err != nil {
		return pv, w, err
	}
	if err := pv.Validate(); err != nil {
		return pv, w, invalid("%v", err)
	}
	return pv, w, nil
}

// RunAction runs an action through Vigie's flow: for actions that write
// (per the manifest; every action without a manifest), refuse in read-only
// sessions, call "action/preview", ask the user (Options.Confirm; a
// declined prompt returns protocol.CodeRejected without running), then
// call "action/run" with a run token covering the confirmed targets and the
// exact writes the preview dry-ran.
func (h *Host) RunAction(action string, targets []sdk.Object, params map[string]string) (sdk.Result, error) {
	ap, err := h.actionParams(action, targets, params)
	if err != nil {
		return sdk.Result{}, err
	}
	return h.run(ap)
}

func (h *Host) run(ap protocol.ActionParams) (sdk.Result, error) {
	action := ap.Action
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
		pv, w, err := h.previewWrites(ap)
		if err != nil {
			return sdk.Result{}, err
		}
		scope.previewed = w.fingerprints
		diff := pv.Diff
		if len(w.diffs) > 0 {
			diff = strings.Join(w.diffs, "\n")
		}
		if !h.ask(Prompt{Kind: PromptAction, Title: action, Message: pv.Summary, Diff: diff, Destructive: scope.destructive}) {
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

// DetectProblems calls "problems/detect" for a namespace ("" for the whole
// cluster). Problems outside the namespace are an error (Vigie drops them).
func (h *Host) DetectProblems(detector, namespace string) ([]sdk.Problem, error) {
	if err := h.declared("problemDetectors", detector); err != nil {
		return nil, err
	}
	ctx, cancel := h.hookCtx()
	defer cancel()
	var res protocol.ProblemsDetectResult
	if err := h.conn.Call(ctx, protocol.MethodProblemsDetect, protocol.ProblemsDetectParams{
		Detector: detector, Context: h.Session().Context, Namespace: namespace,
	}, &res); err != nil {
		return nil, err
	}
	for i, p := range res.Problems {
		if err := p.Validate(); err != nil {
			return res.Problems, invalid("problem %d: %v", i, err)
		}
		if namespace != "" && p.Target.Namespace != "" && p.Target.Namespace != namespace {
			return res.Problems, invalid("problem %d targets %s, outside namespace %s", i, p.Target, namespace)
		}
	}
	return res.Problems, nil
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
