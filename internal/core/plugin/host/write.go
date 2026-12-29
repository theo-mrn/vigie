package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/pmezard/go-difflib/difflib"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// Internal actions: every plugin write (and exec) is planned and executed
// through the action executor, the single write path (guard rails, audit
// with source plugin:<name>). They are hidden from menus ("internal."
// prefix, see builtin.IsInternal).
const (
	internalPrefix = "internal.plugin."
	opWrite        = "write"
	opDelete       = "delete"
	opExec         = "exec"
	// paramWrite carries the handle of the pending write.
	paramWrite = "write"
	// noValue fills informational parameters left empty (the executor
	// requires a value for every declared parameter).
	noValue = "-"
	// pendingTTL bounds how long a planned write waits for its confirmation.
	pendingTTL = protocol.UserDecisionTimeout + time.Minute
	// writeTimeout bounds the API call of a write.
	writeTimeout = 15 * time.Second
)

// InternalActionID returns the ID of a plugin's internal action for op
// ("write", "delete", "exec").
func InternalActionID(plugin, op string) string { return internalPrefix + plugin + "." + op }

// FieldManager is the server-side apply field manager of a plugin.
func FieldManager(plugin string) string { return "vigie-plugin-" + plugin }

// pendingWrite is a write (or exec) planned by the host API, waiting to be
// executed through the executor.
type pendingWrite struct {
	plugin  string
	op      string
	method  string
	context string
	kind    resource.Kind
	ref     protocol.Ref
	reason  string
	by      string
	summary string
	diff    string // returned to the plugin: Secret values as it may see them
	shown   string // shown to the user: Secret values always masked
	expires time.Time
	perms   protocol.PermissionSet

	patchType   types.PatchType
	subresource string
	data        []byte
	force       bool
	propagation string
	rv          string

	exec *ExecRequest

	result     *protocol.WriteResult
	execResult *protocol.K8sExecResult
}

func (s *Shared) putPending(pw *pendingWrite) (string, error) {
	h, err := randomToken("pw_")
	if err != nil {
		return "", err
	}
	pw.expires = time.Now().Add(pendingTTL)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, v := range s.pending {
		if now.After(v.expires) {
			delete(s.pending, k)
		}
	}
	s.pending[h] = pw
	return h, nil
}

func (s *Shared) getPending(h, plugin, op string) (*pendingWrite, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pw := s.pending[h]
	if pw == nil || pw.plugin != plugin || pw.op != op || time.Now().After(pw.expires) {
		return nil, fmt.Errorf("%w: unknown or expired plugin write", action.ErrInvalidTarget)
	}
	return pw, nil
}

func (s *Shared) dropPending(h string) {
	s.mu.Lock()
	delete(s.pending, h)
	s.mu.Unlock()
}

// RegisterActions registers the internal write, delete and exec actions of
// a plugin in the action registry.
func (s *Shared) RegisterActions(plugin string) error {
	if s.actions == nil {
		return nil
	}
	var errs []error
	for _, op := range []string{opWrite, opDelete, opExec} {
		id := InternalActionID(plugin, op)
		if _, ok := s.actions.Get(id); ok {
			continue
		}
		if err := s.actions.Register(&internalAction{s: s, plugin: plugin, op: op}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// UnregisterActions removes the internal actions of a plugin.
func (s *Shared) UnregisterActions(plugin string) {
	if s.actions == nil {
		return
	}
	for _, op := range []string{opWrite, opDelete, opExec} {
		s.actions.Unregister(InternalActionID(plugin, op))
	}
}

// internalAction executes the pending writes of one plugin.
type internalAction struct {
	s      *Shared
	plugin string
	op     string
}

func (a *internalAction) Descriptor() action.Descriptor {
	d := action.Descriptor{
		ID:     InternalActionID(a.plugin, a.op),
		Source: contrib.Plugin(a.plugin),
		Audit:  true,
		Params: []action.Param{
			{Name: paramWrite},
			{Name: "method", Default: noValue},
			{Name: "reason", Default: noValue},
			{Name: "by", Default: noValue},
		},
	}
	switch a.op {
	case opDelete:
		d.Title, d.Writes, d.Destructive = "Plugin "+a.plugin+": delete", true, true
	case opExec:
		// Exec does not write objects but must be audited and is refused
		// in read-only mode; it is confirmed only on protected contexts.
		d.Title, d.WriteIntent = "Plugin "+a.plugin+": exec", true
	default:
		d.Title, d.Writes = "Plugin "+a.plugin+": write", true
	}
	return d
}

func (a *internalAction) Applies(resource.Kind) bool { return true }

func (a *internalAction) pending(t action.Target) (*pendingWrite, error) {
	pw, err := a.s.getPending(t.Params[paramWrite], a.plugin, a.op)
	if err != nil {
		return nil, err
	}
	if t.Context != pw.context || len(t.Refs) != 1 || t.Refs[0].Name != pw.ref.Name ||
		t.Refs[0].Namespace != pw.ref.Namespace || t.Kind.ID() != pw.kind.ID() {
		return nil, fmt.Errorf("%w: target does not match the planned plugin write", action.ErrInvalidTarget)
	}
	return pw, nil
}

func (a *internalAction) Preview(_ context.Context, t action.Target) (action.Preview, error) {
	pw, err := a.pending(t)
	if err != nil {
		return action.Preview{}, err
	}
	return action.Preview{Summary: pw.summary, Diff: pw.shown}, nil
}

func (a *internalAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	pw, err := a.pending(t)
	if err != nil {
		return action.Result{}, err
	}
	sess, ok := a.s.backend.Session(pw.context)
	if !ok {
		return action.Result{}, fmt.Errorf("context %q is not open anymore", pw.context)
	}
	if pw.op == opExec {
		res, err := a.s.exec(ctx, sess, *pw.exec)
		if err != nil {
			return action.Result{}, err
		}
		pw.execResult = &res
		return action.Result{Message: fmt.Sprintf("%s ran a command in %s", a.plugin, pw.ref)}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	rc := resourceClient(sess.Dynamic(), pw.kind, pw.ref.Namespace)
	fm := FieldManager(a.plugin)
	var after *unstructured.Unstructured
	switch pw.method {
	case protocol.MethodK8sDelete:
		opts := metav1.DeleteOptions{}
		if pw.propagation != "" {
			pp := metav1.DeletionPropagation(pw.propagation)
			opts.PropagationPolicy = &pp
		}
		if pw.rv != "" {
			opts.Preconditions = &metav1.Preconditions{ResourceVersion: &pw.rv}
		}
		if err := rc.Delete(ctx, pw.ref.Name, opts); err != nil {
			return action.Result{}, err
		}
		pw.result = &protocol.WriteResult{Outcome: protocol.OutcomeDeleted, Diff: pw.diff}
		return action.Result{Message: fmt.Sprintf("%s deleted %s", a.plugin, pw.ref)}, nil
	case protocol.MethodK8sApply:
		force := pw.force
		after, err = rc.Patch(ctx, pw.ref.Name, types.ApplyPatchType, pw.data, metav1.PatchOptions{FieldManager: fm, Force: &force})
	default:
		after, err = rc.Patch(ctx, pw.ref.Name, pw.patchType, pw.data, metav1.PatchOptions{FieldManager: fm}, subresources(pw.subresource)...)
	}
	if err != nil {
		return action.Result{}, err
	}
	o, err := WireObject(pw.kind, after, pw.perms, nil)
	if err != nil {
		return action.Result{}, err
	}
	pw.result = &protocol.WriteResult{Outcome: protocol.OutcomeApplied, Object: &o, Diff: pw.diff}
	return action.Result{Message: fmt.Sprintf("%s updated %s", a.plugin, pw.ref)}, nil
}

// writeRequest is the decoded form of k8s/patch, k8s/apply and k8s/delete.
type writeRequest struct {
	method, context, kind, namespace, name string
	patchType                              protocol.PatchType
	patch                                  json.RawMessage
	object                                 json.RawMessage
	force                                  bool
	propagation, rv                        string
	opts                                   protocol.WriteOptions
	fingerprint, subresource               string
}

func decodeWrite(req *protocol.Request) (writeRequest, error) {
	fp, err := protocol.WriteFingerprint(req.Method, req.Params)
	if err != nil {
		return writeRequest{}, protocol.NewError(protocol.CodeInvalidParams, "params must be a JSON object")
	}
	w := writeRequest{method: req.Method, fingerprint: fp}
	switch req.Method {
	case protocol.MethodK8sPatch:
		var p protocol.K8sPatchParams
		if err := req.DecodeParams(&p); err != nil {
			return w, err
		}
		w.context, w.kind, w.namespace, w.name, w.patchType, w.patch, w.rv, w.opts =
			p.Context, p.Kind, p.Namespace, p.Name, p.PatchType, p.Patch, p.ResourceVersion, p.WriteOptions
		w.subresource = p.Subresource
		if w.subresource != "" && w.subresource != protocol.SubresourceStatus {
			return w, protocol.Errorf(protocol.CodeInvalidParams, "invalid subresource %q", protocol.SanitizeLine(w.subresource, 32))
		}
		if len(w.patch) == 0 || !json.Valid(w.patch) {
			return w, protocol.NewError(protocol.CodeInvalidParams, "patch must be a JSON document")
		}
	case protocol.MethodK8sApply:
		var p protocol.K8sApplyParams
		if err := req.DecodeParams(&p); err != nil {
			return w, err
		}
		w.context, w.kind, w.object, w.force, w.opts = p.Context, p.Kind, p.Object, p.Force, p.WriteOptions
	default:
		var p protocol.K8sDeleteParams
		if err := req.DecodeParams(&p); err != nil {
			return w, err
		}
		w.context, w.kind, w.namespace, w.name, w.propagation, w.rv, w.opts =
			p.Context, p.Kind, p.Namespace, p.Name, p.Propagation, p.ResourceVersion, p.WriteOptions
		switch w.propagation {
		case "", protocol.PropagationBackground, protocol.PropagationForeground, protocol.PropagationOrphan:
		default:
			return w, protocol.Errorf(protocol.CodeInvalidParams, "invalid propagation %q", protocol.SanitizeLine(w.propagation, 32))
		}
	}
	w.opts.Reason = protocol.SanitizeLine(w.opts.Reason, protocol.MaxCellRunes)
	return w, nil
}

var errMaskedWrite = protocol.NewError(protocol.CodeBlocked, "the write contains a masked Secret value").
	WithData(protocol.ErrorData{Reason: "masked-secret-value"})

// write implements the write flow of protocol §13 (guard rails in the
// order of §13.3; the permission was checked by Handle).
func (a *api) write(ctx context.Context, req *protocol.Request) (any, error) {
	w, err := decodeWrite(req)
	if err != nil {
		return nil, err
	}
	in := a.in
	sess, k, ctxName, err := a.target(w.context, w.kind)
	if err != nil {
		return nil, err
	}
	// 2. read-only session, unless dry run.
	guard := in.shared.backend.Guard(ctxName)
	if guard.ReadOnly && !w.opts.DryRun {
		return nil, protocol.NewError(protocol.CodeReadOnly, "the session is read-only")
	}
	// 3. masked Secret value.
	if protocol.HasMaskedValue(w.patch) || protocol.HasMaskedValue(w.object) {
		return nil, errMaskedWrite
	}
	// 4. target validation.
	var applyBody []byte
	if w.method == protocol.MethodK8sApply {
		applyBody, w.namespace, w.name, err = checkApplied(k, w.object)
		if err != nil {
			return nil, err
		}
	}
	if w.name == "" {
		return nil, protocol.NewError(protocol.CodeInvalidParams, "name is required")
	}
	if !k.Namespaced {
		w.namespace = ""
	} else if w.namespace == "" {
		return nil, protocol.Errorf(protocol.CodeInvalidTarget, "%s is namespaced: namespace is required", k.ID())
	}
	pt, err := patchType(w.patchType, w.method)
	if err != nil {
		return nil, err
	}
	rctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	rc := resourceClient(sess.Dynamic(), k, w.namespace)
	before, err := rc.Get(rctx, w.name, metav1.GetOptions{})
	exists := err == nil
	if err != nil && (w.method != protocol.MethodK8sApply || !protocol.IsCode(MapAPIError(err), protocol.CodeNotFound)) {
		return nil, MapAPIError(err)
	}
	if w.rv != "" && exists && before.GetResourceVersion() != w.rv {
		return nil, protocol.Errorf(protocol.CodeConflict, "%s/%s changed (resourceVersion %s, expected %s)",
			k.ID(), w.name, before.GetResourceVersion(), protocol.SanitizeLine(w.rv, 32))
	}
	target := protocol.Ref{Kind: k.ID(), Namespace: w.namespace, Name: w.name}
	if exists {
		target.UID = string(before.GetUID())
	}
	// 5. diff, from a server-side dry run.
	var after *unstructured.Unstructured
	data := w.patch
	switch w.method {
	case protocol.MethodK8sApply:
		data = applyBody
		force := w.force
		after, err = rc.Patch(rctx, w.name, types.ApplyPatchType, data, metav1.PatchOptions{
			FieldManager: FieldManager(in.name), Force: &force, DryRun: []string{metav1.DryRunAll},
		})
	case protocol.MethodK8sPatch:
		if w.rv != "" && pt != types.JSONPatchType {
			data = withResourceVersion(data, w.rv)
		}
		after, err = rc.Patch(rctx, w.name, pt, data, metav1.PatchOptions{
			FieldManager: FieldManager(in.name), DryRun: []string{metav1.DryRunAll},
		}, subresources(w.subresource)...)
	}
	if err != nil {
		return nil, MapAPIError(err)
	}
	reveal := in.perms.RevealSecret
	var beforeMap, afterMap map[string]any
	if exists {
		beforeMap = before.UnstructuredContent()
	}
	if after != nil {
		afterMap = after.UnstructuredContent()
	}
	isDelete := w.method == protocol.MethodK8sDelete
	diff := DiffObjects(k.ID(), target.String(), beforeMap, afterMap, reveal)
	shown := shownDiff(k.ID(), target.String(), beforeMap, afterMap)
	if !isDelete && exists && sameObject(beforeMap, afterMap) {
		o, err := a.wire(k, before)
		if err != nil {
			return nil, err
		}
		return protocol.WriteResult{Outcome: protocol.OutcomeUnchanged, Object: &o}, nil
	}
	if w.opts.DryRun {
		in.addPreviewDiff(target, shown, w.fingerprint, isDelete)
		res := protocol.WriteResult{Outcome: protocol.OutcomeDryRun, Diff: diff}
		if after != nil {
			o, err := a.wire(k, after)
			if err != nil {
				return nil, err
			}
			res.Object = &o
		}
		return res, nil
	}
	// 6–8. confirmation unless covered, API call, audit: the executor.
	scope := in.shared.scope(w.opts.RunToken, in.name)
	covered := scope != nil && scope.covers(in.name, ctxName, target, isDelete, w.fingerprint)
	by := noValue
	if scope != nil {
		by = scope.by()
	}
	op := opWrite
	if isDelete {
		op = opDelete
	}
	pw := &pendingWrite{
		plugin: in.name, op: op, method: w.method, context: ctxName, kind: k, ref: target,
		reason: w.opts.Reason, by: by, diff: diff, shown: shown, perms: in.perms,
		patchType: pt, subresource: w.subresource, data: data, force: w.force, propagation: w.propagation, rv: w.rv,
	}
	pw.summary = writeSummary(in.name, w.method, target, ctxName, w.opts.Reason)
	res, err := a.execute(ctx, pw, !covered, isDelete)
	if err != nil {
		return nil, err
	}
	return *res.result, nil
}

// execute plans pw through the executor, asks for confirmation when needed
// and executes it (audited by the executor).
func (a *api) execute(ctx context.Context, pw *pendingWrite, confirm, destructive bool) (*pendingWrite, error) {
	s := a.in.shared
	if s.executor == nil || s.actions == nil {
		return nil, protocol.NewError(protocol.CodeBlocked, "plugin writes are not available").
			WithData(protocol.ErrorData{Reason: "no-write-path"})
	}
	h, err := s.putPending(pw)
	if err != nil {
		return nil, protocol.Errorf(protocol.CodeInternalError, "%s", err.Error())
	}
	defer s.dropPending(h)
	params := map[string]string{paramWrite: h, "method": pw.method, "reason": orNoValue(pw.reason), "by": orNoValue(pw.by)}
	t := action.Target{Context: pw.context, Kind: pw.kind, Refs: []resource.Ref{{
		Kind: pw.ref.Kind, Namespace: pw.ref.Namespace, Name: pw.ref.Name, UID: types.UID(pw.ref.UID),
	}}, Params: params}
	plan, err := s.executor.Plan(ctx, InternalActionID(pw.plugin, pw.op), t)
	if err != nil {
		return nil, protocol.Errorf(protocol.CodeInternalError, "plan: %s", protocol.SanitizeLine(err.Error(), maxErrorRunes))
	}
	if plan.Blocked != "" {
		g := s.backend.Guard(pw.context)
		if g.ReadOnly {
			return nil, protocol.NewError(protocol.CodeReadOnly, protocol.SanitizeLine(plan.Blocked, maxErrorRunes))
		}
		return nil, protocol.NewError(protocol.CodeBlocked, protocol.SanitizeLine(plan.Blocked, maxErrorRunes)).
			WithData(protocol.ErrorData{Reason: "guard-rail"})
	}
	if pw.op == opExec && s.backend.Guard(pw.context).Protected {
		plan.Confirm, plan.ConfirmText = action.ConfirmTypeName, pw.ref.Name
	}
	if confirm {
		level := protocol.LevelWarn
		if destructive {
			level = protocol.LevelError
		}
		ok, err := a.in.ask(ctx, Event{
			Kind: EventConfirm, Level: level, Title: firstLine(pw.summary), Message: pw.reason, Plan: &plan,
		})
		if err != nil {
			var perr *protocol.Error
			if errors.As(err, &perr) {
				return nil, perr
			}
			return nil, protocol.Errorf(protocol.CodeCancelled, "%s", protocol.SanitizeLine(err.Error(), maxErrorRunes))
		}
		if !ok {
			return nil, protocol.NewError(protocol.CodeRejected, "the user declined")
		}
	}
	if _, err := s.executor.Execute(ctx, plan); err != nil {
		if errors.Is(err, action.ErrBlocked) || errors.Is(err, action.ErrStalePlan) {
			return nil, protocol.NewError(protocol.CodeBlocked, protocol.SanitizeLine(err.Error(), maxErrorRunes)).
				WithData(protocol.ErrorData{Reason: "guard-rail"})
		}
		return nil, MapAPIError(err)
	}
	if pw.result == nil && pw.execResult == nil {
		return nil, protocol.NewError(protocol.CodeInternalError, "the write produced no result")
	}
	return pw, nil
}

func orNoValue(s string) string {
	if s == "" {
		return noValue
	}
	return s
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	return l
}

func writeSummary(plugin, method string, target protocol.Ref, contextName, reason string) string {
	verb := map[string]string{protocol.MethodK8sPatch: "patch", protocol.MethodK8sApply: "apply", protocol.MethodK8sDelete: "delete"}[method]
	s := fmt.Sprintf("Plugin %s wants to %s %s in context %s", plugin, verb, target, contextName)
	if reason != "" {
		s += "\nReason (from the plugin): " + reason
	}
	return s
}

func subresources(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

func patchType(pt protocol.PatchType, method string) (types.PatchType, error) {
	if method != protocol.MethodK8sPatch {
		return "", nil
	}
	switch pt {
	case protocol.PatchMerge:
		return types.MergePatchType, nil
	case protocol.PatchJSON:
		return types.JSONPatchType, nil
	case protocol.PatchStrategic:
		return types.StrategicMergePatchType, nil
	}
	return "", protocol.Errorf(protocol.CodeInvalidParams, "invalid patchType %q", protocol.SanitizeLine(string(pt), 32))
}

// checkApplied validates a k8s/apply object against its kind and returns
// its JSON, namespace and name.
func checkApplied(k resource.Kind, raw json.RawMessage) ([]byte, string, string, error) {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, "", "", protocol.NewError(protocol.CodeInvalidParams, "object must be a JSON object")
	}
	u := unstructured.Unstructured{Object: obj}
	gvk := u.GroupVersionKind()
	if gvk.Kind == "" || u.GetAPIVersion() == "" || u.GetName() == "" {
		return nil, "", "", protocol.NewError(protocol.CodeInvalidParams, "applied objects need apiVersion, kind and metadata.name")
	}
	if gvk.Group != k.GVR.Group || (k.GVK.Kind != "" && gvk.Kind != k.GVK.Kind) {
		return nil, "", "", protocol.Errorf(protocol.CodeInvalidTarget, "object %s/%s is not a %s", u.GetAPIVersion(), gvk.Kind, k.ID())
	}
	if !k.Namespaced {
		// Let plugins set a default namespace without knowing every scope
		// (a Helm manifest): the API server would refuse it.
		u.SetNamespace("")
	}
	body, err := json.Marshal(obj)
	if err != nil {
		return nil, "", "", protocol.Errorf(protocol.CodeInvalidParams, "%s", err.Error())
	}
	return body, u.GetNamespace(), u.GetName(), nil
}

// withResourceVersion adds metadata.resourceVersion to a merge or
// strategic patch, so the API server enforces the precondition.
func withResourceVersion(patch []byte, rv string) []byte {
	var m map[string]any
	if err := json.Unmarshal(patch, &m); err != nil || m == nil {
		return patch
	}
	md, _ := m["metadata"].(map[string]any)
	if md == nil {
		md = map[string]any{}
		m["metadata"] = md
	}
	md["resourceVersion"] = rv
	out, err := json.Marshal(m)
	if err != nil {
		return patch
	}
	return out
}

// normalized returns the content compared and diffed: Secret values masked
// unless reveal, without managedFields and server-managed bookkeeping.
func normalized(kindID string, obj map[string]any, reveal func(string) bool) map[string]any {
	if obj == nil {
		return nil
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil
	}
	prepared, err := protocol.PrepareObject(raw, kindID, reveal)
	if err != nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(prepared, &out); err != nil {
		return nil
	}
	if md, ok := out["metadata"].(map[string]any); ok {
		delete(md, "resourceVersion")
		delete(md, "generation")
		delete(md, "managedFields")
	}
	return out
}

func sameObject(a, b map[string]any) bool {
	reveal := func(string) bool { return true }
	return reflect.DeepEqual(normalized("", a, reveal), normalized("", b, reveal))
}

// maskedChanged stands in a diff shown to the user for a Secret value that
// changes: masked values all look the same.
const maskedChanged = protocol.MaskedValue + " (changed)"

// shownDiff is the diff shown to the user: whatever the plugin may read,
// Secret values are masked, and the ones that change say so.
func shownDiff(kindID, name string, before, after map[string]any) string {
	reveal := func(string) bool { return true }
	b, a := normalized(kindID, before, reveal), normalized(kindID, after, reveal)
	mb, ma := normalized(kindID, before, nil), normalized(kindID, after, nil)
	for _, field := range [...]string{"data", "stringData"} {
		old, _ := b[field].(map[string]any)
		cur, _ := a[field].(map[string]any)
		masked, _ := ma[field].(map[string]any)
		for k, v := range cur {
			if was, ok := old[k]; ok && masked[k] == protocol.MaskedValue && !reflect.DeepEqual(was, v) {
				masked[k] = maskedChanged
			}
		}
	}
	return diffNormalized(name, mb, ma)
}

// DiffObjects returns Vigie's unified diff of an object before and after a
// write (YAML, Secret values masked unless reveal). before or after may be
// nil (creation, deletion).
func DiffObjects(kindID, name string, before, after map[string]any, reveal func(string) bool) string {
	return diffNormalized(name, normalized(kindID, before, reveal), normalized(kindID, after, reveal))
}

func diffNormalized(name string, before, after map[string]any) string {
	toYAML := func(m map[string]any) string {
		if m == nil {
			return ""
		}
		b, err := yaml.Marshal(m)
		if err != nil {
			return ""
		}
		return string(b)
	}
	from, to := toYAML(before), toYAML(after)
	if from == to {
		return ""
	}
	out, err := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
		A: difflib.SplitLines(from), B: difflib.SplitLines(to),
		FromFile: "a/" + name, ToFile: "b/" + name, Context: 3,
	})
	if err != nil {
		return ""
	}
	return protocol.SanitizeBlock(out, protocol.MaxBlockBytes)
}
