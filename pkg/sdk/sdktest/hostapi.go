package sdktest

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"

	"github.com/theo-mrn/vigie/pkg/sdk"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

var storageKeyRE = regexp.MustCompile(protocol.StorageKeyPattern)

// AddObject stores an object in the fake cluster (creating or replacing
// it) and notifies matching watches. The object's kind ID is o.Kind.
func (h *Host) AddObject(o sdk.Object) {
	h.t.Helper()
	content, err := decodeContent(o.Raw())
	if err != nil {
		h.t.Fatalf("sdktest: AddObject %s: %v", o.Ref(), err)
	}
	h.mu.Lock()
	_, existed := h.store.get(o.Kind, o.Namespace, o.Name)
	s, err := h.store.put(o.Kind, content)
	h.mu.Unlock()
	if err != nil {
		h.t.Fatalf("sdktest: AddObject: %v", err)
	}
	evType := protocol.EventAdded
	if existed {
		evType = protocol.EventModified
	}
	h.emit(evType, s)
}

// AddObjectJSON is AddObject from JSON content.
func (h *Host) AddObjectJSON(kind, content string) sdk.Object {
	h.t.Helper()
	o := MustObject(h.t, kind, content)
	h.AddObject(o)
	got, _ := h.Object(kind, o.Namespace, o.Name)
	return got
}

// RemoveObject deletes an object from the fake cluster and notifies
// matching watches.
func (h *Host) RemoveObject(kind, namespace, name string) {
	h.mu.Lock()
	s, ok := h.store.get(kind, namespace, name)
	if ok {
		h.store.remove(kind, namespace, name)
	}
	h.mu.Unlock()
	if ok {
		h.emit(protocol.EventDeleted, s)
	}
}

// Object returns the current state of an object in the fake cluster
// (unmasked), after the plugin's writes.
func (h *Host) Object(kind, namespace, name string) (sdk.Object, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.store.get(kind, namespace, name)
	if !ok {
		return sdk.Object{}, false
	}
	return s.object(), true
}

// handle serves the plugin's host API calls.
func (h *Host) handle(ctx context.Context, req *protocol.Request) (any, error) {
	if req.Method == protocol.MethodCancelRequest || req.IsNotification() {
		return nil, nil
	}
	res, err := h.serve(ctx, req)
	h.mu.Lock()
	h.calls = append(h.calls, Call{Method: req.Method, Params: req.Params, Err: err})
	h.mu.Unlock()
	return res, err
}

func (h *Host) serve(ctx context.Context, req *protocol.Request) (any, error) {
	h.mu.Lock()
	ready := h.ready
	h.mu.Unlock()
	if !ready {
		return nil, protocol.NewError(protocol.CodeNotInitialized, "host API used before initialized")
	}
	info, ok := protocol.Lookup(req.Method)
	if !ok || info.Direction != protocol.PluginToHost {
		return nil, protocol.Errorf(protocol.CodeMethodNotFound, "method %q not found", req.Method)
	}
	resource, err := resourceOf(req)
	if err != nil {
		return nil, err
	}
	if err := h.perms.Check(req.Method, resource); err != nil {
		return nil, err
	}
	h.mu.Lock()
	override := h.handlers[req.Method]
	h.mu.Unlock()
	if override != nil {
		return override(req.Params)
	}
	switch req.Method {
	case protocol.MethodK8sList:
		return h.list(req)
	case protocol.MethodK8sGet:
		return h.get(req)
	case protocol.MethodK8sWatch:
		return h.watch(ctx, req)
	case protocol.MethodK8sUnwatch:
		var p protocol.K8sUnwatchParams
		if err := req.DecodeParams(&p); err != nil {
			return nil, err
		}
		h.mu.Lock()
		_, ok := h.watches[p.WatchID]
		delete(h.watches, p.WatchID)
		h.mu.Unlock()
		if !ok {
			return nil, protocol.Errorf(protocol.CodeNotFound, "no watch %q", p.WatchID)
		}
		return nil, nil
	case protocol.MethodK8sPatch, protocol.MethodK8sApply, protocol.MethodK8sDelete:
		return h.write(req)
	case protocol.MethodK8sExec:
		return h.exec(req)
	case protocol.MethodK8sLogs, protocol.MethodK8sProxy:
		return nil, protocol.Errorf(protocol.CodeUnavailable, "sdktest: %s is not scripted: use Handle", req.Method)
	case protocol.MethodUINotify:
		var p protocol.UINotifyParams
		if err := req.DecodeParams(&p); err != nil {
			return nil, err
		}
		if err := protocol.ValidateText(p.Message, false); err != nil {
			return nil, protocol.NewError(protocol.CodeInvalidParams, err.Error())
		}
		if p.Level == "" {
			p.Level = protocol.LevelInfo
		}
		if !slices.Contains([]string{protocol.LevelInfo, protocol.LevelSuccess, protocol.LevelWarn, protocol.LevelError}, p.Level) {
			return nil, protocol.Errorf(protocol.CodeInvalidParams, "invalid level %q", p.Level)
		}
		h.mu.Lock()
		h.notifications = append(h.notifications, Notification{Level: p.Level, Message: p.Message})
		h.mu.Unlock()
		return nil, nil
	case protocol.MethodUIConfirm:
		var p protocol.UIConfirmParams
		if err := req.DecodeParams(&p); err != nil {
			return nil, err
		}
		ok := h.ask(Prompt{Kind: PromptConfirm, Title: p.Title, Message: p.Message, Destructive: p.Destructive})
		return protocol.UIConfirmResult{Confirmed: ok}, nil
	case protocol.MethodUIOpenURL:
		h.mu.Lock()
		h.urls = append(h.urls, resource)
		h.mu.Unlock()
		return nil, nil
	case protocol.MethodNetFetch:
		return h.fetch(ctx, req)
	case protocol.MethodSigstoreVerify:
		return h.sigstoreVerify(ctx, req)
	case protocol.MethodClipboardWrite:
		var p protocol.ClipboardWriteParams
		if err := req.DecodeParams(&p); err != nil {
			return nil, err
		}
		h.mu.Lock()
		h.clipboard = append(h.clipboard, p.Text)
		h.mu.Unlock()
		return nil, nil
	case protocol.MethodStorageGet, protocol.MethodStorageSet, protocol.MethodStorageDelete:
		return h.storageCall(req)
	}
	return nil, protocol.Errorf(protocol.CodeMethodNotFound, "method %q not implemented by sdktest", req.Method)
}

// resourceOf extracts what the permission check applies to.
func resourceOf(req *protocol.Request) (string, error) {
	switch req.Method {
	case protocol.MethodK8sList, protocol.MethodK8sGet, protocol.MethodK8sWatch,
		protocol.MethodK8sPatch, protocol.MethodK8sApply, protocol.MethodK8sDelete:
		var p struct {
			Kind string `json:"kind"`
		}
		if err := req.DecodeParams(&p); err != nil {
			return "", err
		}
		if !protocol.ValidKindID(p.Kind) {
			return "", protocol.Errorf(protocol.CodeInvalidTarget, "invalid kind ID %q", p.Kind)
		}
		return p.Kind, nil
	case protocol.MethodK8sProxy:
		var p protocol.K8sProxyParams
		if err := req.DecodeParams(&p); err != nil {
			return "", err
		}
		return fmt.Sprintf("%s:%d", p.Kind, p.Port), nil
	case protocol.MethodUIOpenURL, protocol.MethodNetFetch:
		var p struct {
			URL string `json:"url"`
		}
		if err := req.DecodeParams(&p); err != nil {
			return "", err
		}
		return p.URL, nil
	default:
		return "", nil
	}
}

func (h *Host) checkContext(c string) error {
	if c != "" && c != h.Session().Context {
		return protocol.Errorf(protocol.CodeInvalidTarget, "unknown context %q", c)
	}
	return nil
}

func (h *Host) prepared(s stored) (protocol.Object, error) {
	raw, err := protocol.PrepareObject(s.raw(), s.ref.Kind, h.perms.RevealSecret)
	if err != nil {
		return protocol.Object{}, err
	}
	return protocol.Object{Ref: s.ref, ResourceVersion: s.rv, Raw: raw}, nil
}

func (h *Host) list(req *protocol.Request) (any, error) {
	var p protocol.K8sListParams
	if err := req.DecodeParams(&p); err != nil {
		return nil, err
	}
	if err := h.checkContext(p.Context); err != nil {
		return nil, err
	}
	if p.FieldSelector != "" {
		return nil, protocol.NewError(protocol.CodeInvalidParams, "sdktest does not support field selectors: use Handle")
	}
	h.mu.Lock()
	all := h.store.list(p.Kind, p.Namespace)
	rv := strconv.Itoa(h.store.rv)
	h.mu.Unlock()
	start := 0
	if p.Continue != "" {
		n, err := strconv.Atoi(p.Continue)
		if err != nil {
			return nil, protocol.NewError(protocol.CodeInvalidParams, "invalid continue token")
		}
		start = n
	}
	res := protocol.K8sListResult{Items: []protocol.Object{}, ResourceVersion: rv}
	for i := start; i < len(all); i++ {
		ok, err := matchLabels(p.LabelSelector, labelsOf(all[i].content))
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if p.Limit > 0 && len(res.Items) == p.Limit {
			res.Continue = strconv.Itoa(i)
			break
		}
		o, err := h.prepared(all[i])
		if err != nil {
			return nil, err
		}
		if p.MetadataOnly && len(o.Raw) > 0 {
			if o.Raw, err = protocol.MetadataOnly(o.Raw); err != nil {
				return nil, err
			}
		}
		if len(p.Fields) > 0 && len(o.Raw) > 0 {
			content, err := decodeContent(o.Raw)
			if err != nil {
				return nil, err
			}
			if o.Raw, err = json.Marshal(protocol.SelectFields(content, p.Fields)); err != nil {
				return nil, err
			}
		}
		res.Items = append(res.Items, o)
	}
	return res, nil
}

func (h *Host) get(req *protocol.Request) (any, error) {
	var p protocol.K8sGetParams
	if err := req.DecodeParams(&p); err != nil {
		return nil, err
	}
	if err := h.checkContext(p.Context); err != nil {
		return nil, err
	}
	h.mu.Lock()
	s, ok := h.store.get(p.Kind, p.Namespace, p.Name)
	h.mu.Unlock()
	if !ok {
		return nil, protocol.Errorf(protocol.CodeNotFound, "%s not found", protocol.Ref{Kind: p.Kind, Namespace: p.Namespace, Name: p.Name})
	}
	o, err := h.prepared(s)
	if err != nil {
		return nil, err
	}
	return protocol.K8sGetResult{Object: o}, nil
}

type watchSub struct {
	id        string
	kind      string
	namespace string
	selector  string
}

func (h *Host) watch(ctx context.Context, req *protocol.Request) (any, error) {
	var p protocol.K8sWatchParams
	if err := req.DecodeParams(&p); err != nil {
		return nil, err
	}
	if err := h.checkContext(p.Context); err != nil {
		return nil, err
	}
	if _, err := matchLabels(p.LabelSelector, nil); err != nil {
		return nil, err
	}
	h.mu.Lock()
	if len(h.watches) >= h.limits.MaxWatches {
		h.mu.Unlock()
		return nil, protocol.Errorf(protocol.CodeLimitExceeded, "at most %d watches", h.limits.MaxWatches).
			WithData(protocol.ErrorData{Reason: "watch-limit", Limit: int64(h.limits.MaxWatches)})
	}
	h.nextWatch++
	sub := &watchSub{id: fmt.Sprintf("w%d", h.nextWatch), kind: p.Kind, namespace: p.Namespace, selector: p.LabelSelector}
	h.watches[sub.id] = sub
	var initial []stored
	if !p.SkipInitial {
		initial = h.store.list(p.Kind, p.Namespace)
	}
	h.mu.Unlock()

	var events []protocol.WatchEvent
	for _, s := range initial {
		if ok, _ := matchLabels(sub.selector, labelsOf(s.content)); !ok {
			continue
		}
		o, err := h.prepared(s)
		if err != nil {
			return nil, err
		}
		events = append(events, protocol.WatchEvent{Type: protocol.EventAdded, Object: o})
	}
	if len(events) > 0 {
		// Sent before the response: the SDK buffers events of watches it
		// has not registered yet, as it must with a real host.
		if err := h.conn.Notify(ctx, protocol.MethodK8sChanged, protocol.K8sChangedParams{WatchID: sub.id, Events: events}); err != nil {
			return nil, err
		}
	}
	return protocol.K8sWatchResult{WatchID: sub.id}, nil
}

// CloseWatches ends every watch with closed: true (as Vigie does on a
// context switch), with an optional error.
func (h *Host) CloseWatches(e *protocol.Error) {
	h.mu.Lock()
	subs := make([]*watchSub, 0, len(h.watches))
	for _, s := range h.watches {
		subs = append(subs, s)
	}
	h.watches = map[string]*watchSub{}
	h.mu.Unlock()
	for _, s := range subs {
		_ = h.conn.Notify(h.ctx, protocol.MethodK8sChanged, protocol.K8sChangedParams{WatchID: s.id, Closed: true, Error: e})
	}
}

// emit sends an event to the matching watches.
func (h *Host) emit(evType string, s stored) {
	h.mu.Lock()
	var subs []*watchSub
	for _, w := range h.watches {
		if w.kind != s.ref.Kind || (w.namespace != "" && w.namespace != s.ref.Namespace) {
			continue
		}
		if ok, _ := matchLabels(w.selector, labelsOf(s.content)); !ok {
			continue
		}
		subs = append(subs, w)
	}
	h.mu.Unlock()
	if len(subs) == 0 {
		return
	}
	o, err := h.prepared(s)
	if err != nil {
		return
	}
	for _, w := range subs {
		_ = h.conn.Notify(h.ctx, protocol.MethodK8sChanged, protocol.K8sChangedParams{
			WatchID: w.id, Events: []protocol.WatchEvent{{Type: evType, Object: o}},
		})
	}
}

// write implements Vigie's write path for k8s/patch, k8s/apply and
// k8s/delete: guard rails, host-computed diff, confirmation unless covered
// by the run token, audit.
func (h *Host) write(req *protocol.Request) (any, error) {
	var (
		kind, ns, name, rvPrecondition string
		opts                           protocol.WriteOptions
		after                          map[string]any
		isDelete                       = req.Method == protocol.MethodK8sDelete
		kubeCtx                        string
	)
	h.mu.Lock()
	defer h.mu.Unlock()
	switch req.Method {
	case protocol.MethodK8sPatch:
		var p protocol.K8sPatchParams
		if err := req.DecodeParams(&p); err != nil {
			return nil, err
		}
		kind, ns, name, rvPrecondition, opts, kubeCtx = p.Kind, p.Namespace, p.Name, p.ResourceVersion, p.WriteOptions, p.Context
		if protocol.HasMaskedValue(p.Patch) {
			return nil, maskedWrite()
		}
		before, ok := h.store.get(kind, ns, name)
		if !ok {
			return nil, protocol.Errorf(protocol.CodeNotFound, "%s/%s/%s not found", kind, ns, name)
		}
		var patch any
		if err := json.Unmarshal(p.Patch, &patch); err != nil {
			return nil, protocol.NewError(protocol.CodeInvalidParams, "patch is not JSON")
		}
		switch p.PatchType {
		case protocol.PatchMerge, protocol.PatchStrategic:
			m, ok := mergePatch(deepCopy(before.content), patch).(map[string]any)
			if !ok {
				return nil, protocol.NewError(protocol.CodeInvalidParams, "merge patch must be an object")
			}
			after = m
			if p.Subresource == protocol.SubresourceStatus { // like the API server: the rest is ignored
				after = deepCopy(before.content)
				after["status"] = m["status"]
			}
		case protocol.PatchJSON:
			return nil, protocol.NewError(protocol.CodeInvalidParams, "sdktest does not apply JSON patches: use a merge patch or Handle")
		default:
			return nil, protocol.Errorf(protocol.CodeInvalidParams, "invalid patchType %q", p.PatchType)
		}
	case protocol.MethodK8sApply:
		var p protocol.K8sApplyParams
		if err := req.DecodeParams(&p); err != nil {
			return nil, err
		}
		kind, opts, kubeCtx = p.Kind, p.WriteOptions, p.Context
		if protocol.HasMaskedValue(p.Object) {
			return nil, maskedWrite()
		}
		obj, err := decodeContent(p.Object)
		if err != nil {
			return nil, err
		}
		if obj["apiVersion"] == nil || obj["kind"] == nil {
			return nil, protocol.NewError(protocol.CodeInvalidParams, "applied objects need apiVersion and kind")
		}
		md, _ := obj["metadata"].(map[string]any)
		name, _ = md["name"].(string)
		ns, _ = md["namespace"].(string)
		if name == "" {
			return nil, protocol.NewError(protocol.CodeInvalidParams, "applied objects need metadata.name")
		}
		base := map[string]any{}
		if before, ok := h.store.get(kind, ns, name); ok {
			base = deepCopy(before.content)
		}
		after, _ = mergePatch(base, obj).(map[string]any)
	case protocol.MethodK8sDelete:
		var p protocol.K8sDeleteParams
		if err := req.DecodeParams(&p); err != nil {
			return nil, err
		}
		kind, ns, name, rvPrecondition, opts, kubeCtx = p.Kind, p.Namespace, p.Name, p.ResourceVersion, p.WriteOptions, p.Context
	}
	if kubeCtx != "" && kubeCtx != h.session.Context {
		return nil, protocol.Errorf(protocol.CodeInvalidTarget, "unknown context %q", kubeCtx)
	}
	if h.session.ReadOnly && !opts.DryRun {
		return nil, protocol.NewError(protocol.CodeReadOnly, "read-only session")
	}
	target := protocol.Ref{Kind: kind, Namespace: ns, Name: name}
	before, existed := h.store.get(kind, ns, name)
	if isDelete && !existed {
		return nil, protocol.Errorf(protocol.CodeNotFound, "%s not found", target)
	}
	if rvPrecondition != "" && existed && before.rv != rvPrecondition {
		return nil, protocol.Errorf(protocol.CodeConflict, "%s changed (resourceVersion %s, expected %s)", target, before.rv, rvPrecondition)
	}
	var beforeContent map[string]any
	if existed {
		beforeContent = before.content
		target.UID = before.ref.UID
	}
	reveal := h.perms.RevealSecret
	d := diff(kind, beforeContent, after, reveal)

	if !isDelete && existed && sameContent(beforeContent, after) {
		o, err := h.prepared(before)
		if err != nil {
			return nil, err
		}
		return protocol.WriteResult{Outcome: protocol.OutcomeUnchanged, Object: &o}, nil
	}
	fingerprint, err := protocol.WriteFingerprint(req.Method, req.Params)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeInvalidParams, err.Error())
	}
	if opts.DryRun {
		if h.previewing != nil {
			h.previewing.fingerprints = append(h.previewing.fingerprints, fingerprint)
			h.previewing.diffs = append(h.previewing.diffs, "# "+target.String()+"\n"+d)
		}
		res := protocol.WriteResult{Outcome: protocol.OutcomeDryRun, Diff: d}
		if after != nil {
			raw, _ := json.Marshal(after)
			prepared, err := protocol.PrepareObject(raw, kind, reveal)
			if err != nil {
				return nil, err
			}
			res.Object = &protocol.Object{Ref: target, Raw: prepared}
		}
		return res, nil
	}

	covered := false
	if scope, ok := h.runs[opts.RunToken]; ok && opts.RunToken != "" && scope.writes && (!isDelete || scope.destructive) {
		covered = slices.Contains(scope.previewed, fingerprint) || slices.ContainsFunc(scope.targets, func(r protocol.Ref) bool {
			return r.Kind == kind && r.Namespace == ns && r.Name == name
		})
	}
	if !covered {
		h.mu.Unlock()
		ok := h.ask(Prompt{Kind: PromptWrite, Title: opts.Reason, Method: req.Method, Target: &target, Diff: d, Destructive: isDelete})
		h.mu.Lock()
		if !ok {
			return nil, protocol.NewError(protocol.CodeRejected, "the user declined the write")
		}
	}

	var (
		res     protocol.WriteResult
		evType  string
		emitted stored
	)
	if isDelete {
		h.store.remove(kind, ns, name)
		res = protocol.WriteResult{Outcome: protocol.OutcomeDeleted, Diff: d}
		evType, emitted = protocol.EventDeleted, before
	} else {
		s, err := h.store.put(kind, after)
		if err != nil {
			return nil, err
		}
		o, err := h.prepared(s)
		if err != nil {
			return nil, err
		}
		res = protocol.WriteResult{Outcome: protocol.OutcomeApplied, Object: &o, Diff: d}
		evType, emitted = protocol.EventModified, s
		if !existed {
			evType = protocol.EventAdded
		}
	}
	h.writes = append(h.writes, Write{Method: req.Method, Target: target, Reason: opts.Reason, Diff: d, Prompted: !covered, Outcome: res.Outcome})
	h.mu.Unlock()
	h.emit(evType, emitted)
	h.mu.Lock()
	return res, nil
}

func maskedWrite() error {
	return protocol.NewError(protocol.CodeBlocked, "the write contains a masked Secret value").
		WithData(protocol.ErrorData{Reason: "masked-secret-value"})
}

func sameContent(a, b map[string]any) bool {
	strip := func(m map[string]any) map[string]any {
		c := deepCopy(m)
		if md, ok := c["metadata"].(map[string]any); ok {
			delete(md, "resourceVersion")
		}
		return c
	}
	return reflect.DeepEqual(strip(a), strip(b))
}

func (h *Host) exec(req *protocol.Request) (any, error) {
	var p protocol.K8sExecParams
	if err := req.DecodeParams(&p); err != nil {
		return nil, err
	}
	if err := h.checkContext(p.Context); err != nil {
		return nil, err
	}
	s := h.Session()
	if s.ReadOnly {
		return nil, protocol.NewError(protocol.CodeReadOnly, "read-only session")
	}
	if len(p.Command) == 0 {
		return nil, protocol.NewError(protocol.CodeInvalidParams, "empty command")
	}
	if s.Protected {
		target := protocol.Ref{Kind: "pods", Namespace: p.Namespace, Name: p.Pod}
		if !h.ask(Prompt{Kind: PromptExec, Title: p.Reason, Method: req.Method, Target: &target, Message: fmt.Sprint(p.Command)}) {
			return nil, protocol.NewError(protocol.CodeRejected, "the user declined the exec")
		}
	}
	return nil, protocol.NewError(protocol.CodeUnavailable, "sdktest: k8s/exec is not scripted: use Handle(protocol.MethodK8sExec, …)")
}

func (h *Host) storageCall(req *protocol.Request) (any, error) {
	var p protocol.StorageSetParams // superset of get/delete params
	if err := req.DecodeParams(&p); err != nil {
		return nil, err
	}
	if !storageKeyRE.MatchString(p.Key) {
		return nil, protocol.Errorf(protocol.CodeInvalidParams, "invalid storage key %q", p.Key)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	switch req.Method {
	case protocol.MethodStorageGet:
		v, ok := h.storage[p.Key]
		return protocol.StorageGetResult{Found: ok, Value: v}, nil
	case protocol.MethodStorageDelete:
		delete(h.storage, p.Key)
		return nil, nil
	default:
		if len(p.Value) == 0 || !json.Valid(p.Value) {
			return nil, protocol.NewError(protocol.CodeInvalidParams, "value must be JSON")
		}
		if len(p.Value) > h.limits.StorageMaxValueBytes {
			return nil, protocol.Errorf(protocol.CodeLimitExceeded, "value larger than %d bytes", h.limits.StorageMaxValueBytes).
				WithData(protocol.ErrorData{Limit: int64(h.limits.StorageMaxValueBytes)})
		}
		total := len(p.Value)
		for k, v := range h.storage {
			if k != p.Key {
				total += len(v)
			}
		}
		if total > h.limits.StorageMaxTotalBytes {
			return nil, protocol.Errorf(protocol.CodeLimitExceeded, "storage larger than %d bytes", h.limits.StorageMaxTotalBytes).
				WithData(protocol.ErrorData{Limit: int64(h.limits.StorageMaxTotalBytes)})
		}
		h.storage[p.Key] = append(json.RawMessage(nil), p.Value...)
		return nil, nil
	}
}

// sigstoreVerify serves "sigstore/verify" with the function of SetSigstore,
// after the checks of Vigie.
func (h *Host) sigstoreVerify(ctx context.Context, req *protocol.Request) (any, error) {
	var p protocol.SigstoreVerifyParams
	if err := req.DecodeParams(&p); err != nil {
		return nil, err
	}
	if err := protocol.CheckSigstoreVerify(p); err != nil {
		return nil, err
	}
	h.mu.Lock()
	verify := h.sigstore
	h.mu.Unlock()
	if verify == nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "no Sigstore verifier in this test (sdktest.Host.SetSigstore)")
	}
	return verify(ctx, p)
}
