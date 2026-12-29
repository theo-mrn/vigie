package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// ErrNotServing is returned by host calls made while the plugin is not
// connected to Vigie.
var ErrNotServing = errors.New("sdk: plugin is not serving")

// Host is the API Vigie offers to the plugin. Every method checks the
// permission it needs (see docs/plugin-protocol.md) and fails with a
// [*protocol.Error] carrying [protocol.CodePermissionDenied] otherwise; use
// [protocol.CodeOf] or errors.As to inspect errors. Kubernetes calls also
// run with the user's own RBAC: a plugin never does more than the user.
//
// Calls take the context of the hook being served (or one derived from it)
// so they target the right Kubernetes context; with another context they
// target the active one.
type Host struct {
	p *Plugin
}

func (h *Host) call(ctx context.Context, method string, params, result any) error {
	st := h.p.currentState()
	if st == nil {
		return ErrNotServing
	}
	for {
		err := st.conn.Call(ctx, method, params, result)
		var perr *protocol.Error
		if method == protocol.MethodUINotify || !errors.As(err, &perr) || perr.Code != protocol.CodeRateLimited {
			return err
		}
		// Refused before doing anything: wait and ask again.
		if perr.Data == nil || perr.Data.RetryAfterMs <= 0 {
			return err
		}
		select {
		case <-time.After(time.Duration(perr.Data.RetryAfterMs) * time.Millisecond):
		case <-ctx.Done():
			return err
		}
	}
}

// ListOptions filters a list.
type ListOptions struct {
	// Namespace restricts a namespaced kind; "" means all namespaces.
	Namespace     string
	LabelSelector string
	FieldSelector string
	// Limit caps the number of objects returned; 0 means no cap (Vigie may
	// still cap large lists).
	Limit int
	// MetadataOnly returns objects with their apiVersion, kind and metadata
	// only: much cheaper when labels and names are enough.
	MetadataOnly bool
	// Fields, if any, reduces the objects to these paths, through lists
	// ("spec.containers.resources"), besides the name and namespace. Use it
	// to read a little of many objects.
	Fields []string
}

// listPage is how many objects K8sList asks for at once. A WebAssembly
// plugin has one thread: the other hooks wait while a page is decoded.
const listPage = 200

// K8sList lists objects of a kind (needs k8s:read:<kind>). Pages are
// followed until the end or opts.Limit.
func (h *Host) K8sList(ctx context.Context, kind string, opts ListOptions) ([]Object, error) {
	var (
		out  []Object
		cont string
	)
	for {
		params := protocol.K8sListParams{
			Context: scopeFrom(ctx).kubeContext, Kind: kind, Namespace: opts.Namespace,
			LabelSelector: opts.LabelSelector, FieldSelector: opts.FieldSelector, Continue: cont,
			MetadataOnly: opts.MetadataOnly, Fields: opts.Fields,
		}
		params.Limit = listPage
		if opts.Limit > 0 {
			params.Limit = min(listPage, opts.Limit-len(out))
		}
		var res protocol.K8sListResult
		if err := h.call(ctx, protocol.MethodK8sList, params, &res); err != nil {
			return nil, err
		}
		out = append(out, fromWireList(res.Items)...)
		if res.Continue == "" || (opts.Limit > 0 && len(out) >= opts.Limit) {
			return out, nil
		}
		cont = res.Continue
	}
}

// K8sGet gets one object (needs k8s:read:<kind>). Cluster-scoped objects
// take an empty namespace.
func (h *Host) K8sGet(ctx context.Context, kind, namespace, name string) (Object, error) {
	return h.get(ctx, protocol.K8sGetParams{Kind: kind, Namespace: namespace, Name: name})
}

// K8sGetLive is K8sGet reading the API server even when Vigie has the
// object in its cache: use it to compute a write, or to read the
// last-applied annotation, which the cache leaves out.
func (h *Host) K8sGetLive(ctx context.Context, kind, namespace, name string) (Object, error) {
	return h.get(ctx, protocol.K8sGetParams{Kind: kind, Namespace: namespace, Name: name, Live: true})
}

func (h *Host) get(ctx context.Context, p protocol.K8sGetParams) (Object, error) {
	p.Context = scopeFrom(ctx).kubeContext
	var res protocol.K8sGetResult
	err := h.call(ctx, protocol.MethodK8sGet, p, &res)
	if err != nil {
		return Object{}, err
	}
	return FromWire(res.Object), nil
}

// WriteOptions are common to writes.
type WriteOptions struct {
	// Reason is shown in Vigie's confirmation and recorded in the audit
	// log: say what and why ("Roll back payments to revision 41").
	Reason string
	// DryRun computes the outcome (server-side dry run, with Vigie's diff)
	// without writing, confirming or auditing: use it in action previews.
	DryRun bool
}

func (o WriteOptions) wire(ctx context.Context) protocol.WriteOptions {
	return protocol.WriteOptions{Reason: o.Reason, DryRun: o.DryRun, RunToken: scopeFrom(ctx).runToken}
}

// WriteResult is the outcome of a write.
type WriteResult struct {
	// Outcome is "applied", "unchanged", "deleted" or "dryRun".
	Outcome string
	// Object is the resulting object, if any.
	Object *Object
	// Diff is the diff Vigie computed and showed to the user.
	Diff string
}

func writeResult(r protocol.WriteResult) WriteResult {
	out := WriteResult{Outcome: r.Outcome, Diff: r.Diff}
	if r.Object != nil {
		o := FromWire(*r.Object)
		out.Object = &o
	}
	return out
}

// Patch is a patch and its type.
type Patch struct {
	Type protocol.PatchType
	// Data is the patch document, marshaled to JSON.
	Data any
	// Subresource is "" or protocol.SubresourceStatus (see [Patch.OnStatus]).
	Subresource string
}

// OnStatus returns the patch applied to the status subresource: that is
// where a controller's status changes go. Only status changes are kept.
func (p Patch) OnStatus() Patch {
	p.Subresource = protocol.SubresourceStatus
	return p
}

// MergePatch returns an RFC 7386 JSON merge patch.
func MergePatch(data any) Patch { return Patch{Type: protocol.PatchMerge, Data: data} }

// JSONPatchOp is one RFC 6902 operation.
type JSONPatchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
	From  string `json:"from,omitempty"`
}

// JSONPatch returns an RFC 6902 JSON patch.
func JSONPatch(ops ...JSONPatchOp) Patch { return Patch{Type: protocol.PatchJSON, Data: ops} }

// StrategicPatch returns a Kubernetes strategic merge patch (built-in kinds).
func StrategicPatch(data any) Patch { return Patch{Type: protocol.PatchStrategic, Data: data} }

// K8sPatch patches an object (needs k8s:write:<kind>). Vigie computes the
// diff, asks the user to confirm unless the write is covered by the action
// being run, audits it and refuses it in read-only mode. A declined
// confirmation fails with [protocol.CodeRejected].
func (h *Host) K8sPatch(ctx context.Context, kind, namespace, name string, patch Patch, opts WriteOptions) (WriteResult, error) {
	data, err := json.Marshal(patch.Data)
	if err != nil {
		return WriteResult{}, fmt.Errorf("sdk: marshal patch: %w", err)
	}
	var res protocol.WriteResult
	err = h.call(ctx, protocol.MethodK8sPatch, protocol.K8sPatchParams{
		Context: scopeFrom(ctx).kubeContext, Kind: kind, Namespace: namespace, Name: name,
		PatchType: patch.Type, Patch: data, Subresource: patch.Subresource, WriteOptions: opts.wire(ctx),
	}, &res)
	if err != nil {
		return WriteResult{}, err
	}
	return writeResult(res), nil
}

// ApplyOptions configure a server-side apply.
type ApplyOptions struct {
	WriteOptions
	// Force takes ownership of fields managed by others.
	Force bool
}

// K8sApply server-side applies obj, any value marshaling to a full object
// with apiVersion, kind and metadata (needs k8s:write:<kind>). The field
// manager is "vigie-plugin-<name>". Confirmation and audit as for K8sPatch.
func (h *Host) K8sApply(ctx context.Context, kind string, obj any, opts ApplyOptions) (WriteResult, error) {
	data, err := json.Marshal(obj)
	if err != nil {
		return WriteResult{}, fmt.Errorf("sdk: marshal object: %w", err)
	}
	var res protocol.WriteResult
	err = h.call(ctx, protocol.MethodK8sApply, protocol.K8sApplyParams{
		Context: scopeFrom(ctx).kubeContext, Kind: kind, Object: data, Force: opts.Force, WriteOptions: opts.wire(ctx),
	}, &res)
	if err != nil {
		return WriteResult{}, err
	}
	return writeResult(res), nil
}

// DeleteOptions configure a deletion.
type DeleteOptions struct {
	WriteOptions
	// Propagation is protocol.PropagationBackground (default),
	// PropagationForeground or PropagationOrphan.
	Propagation string
}

// K8sDelete deletes an object (needs k8s:write:<kind>). Confirmation and
// audit as for K8sPatch.
func (h *Host) K8sDelete(ctx context.Context, kind, namespace, name string, opts DeleteOptions) (WriteResult, error) {
	var res protocol.WriteResult
	err := h.call(ctx, protocol.MethodK8sDelete, protocol.K8sDeleteParams{
		Context: scopeFrom(ctx).kubeContext, Kind: kind, Namespace: namespace, Name: name,
		Propagation: opts.Propagation, WriteOptions: opts.wire(ctx),
	}, &res)
	if err != nil {
		return WriteResult{}, err
	}
	return writeResult(res), nil
}

// ExecRequest is a non-interactive command to run in a container.
type ExecRequest struct {
	Namespace string
	Pod       string
	// Container defaults to the pod's default container.
	Container string
	// Command is the argv; it is never interpreted by a shell.
	Command []string
	// Stdin is written to the command's standard input.
	Stdin string
	// TimeoutSeconds bounds the command (default and maximum 60).
	TimeoutSeconds int
	// Reason is shown in confirmations and the audit log.
	Reason string
}

// ExecResult is the outcome of an exec.
type ExecResult = protocol.K8sExecResult

// K8sExec runs a command in a container (needs k8s:exec). It is audited,
// refused in read-only mode and confirmed on protected contexts.
func (h *Host) K8sExec(ctx context.Context, req ExecRequest) (ExecResult, error) {
	var res ExecResult
	err := h.call(ctx, protocol.MethodK8sExec, protocol.K8sExecParams{
		Context: scopeFrom(ctx).kubeContext, Namespace: req.Namespace, Pod: req.Pod, Container: req.Container,
		Command: req.Command, Stdin: req.Stdin, TimeoutSeconds: req.TimeoutSeconds,
		WriteOptions: protocol.WriteOptions{Reason: req.Reason, RunToken: scopeFrom(ctx).runToken},
	}, &res)
	return res, err
}

// LogsRequest asks for the end of the logs of a container.
type LogsRequest struct {
	Namespace string
	Pod       string
	// Container may be left out when the pod has only one.
	Container string
	// TailLines defaults to [protocol.DefaultLogsLines], at most
	// [protocol.MaxLogsLines].
	TailLines int
	// Since leaves out older lines.
	Since time.Time
	// Previous reads the previous run of the container.
	Previous bool
	// Timestamps starts each line with its RFC 3339 time.
	Timestamps bool
}

// LogsResult is the answer to a [LogsRequest].
type LogsResult = protocol.K8sLogsResult

// K8sLogs reads the end of the logs of a container (needs k8s:logs).
func (h *Host) K8sLogs(ctx context.Context, req LogsRequest) (LogsResult, error) {
	var res LogsResult
	err := h.call(ctx, protocol.MethodK8sLogs, protocol.K8sLogsParams{
		Context: scopeFrom(ctx).kubeContext, Namespace: req.Namespace, Pod: req.Pod, Container: req.Container,
		TailLines: req.TailLines, SinceTime: req.Since, Previous: req.Previous, Timestamps: req.Timestamps,
	}, &res)
	return res, err
}

// ProxyRequest is a GET request to a port of a pod or a service.
type ProxyRequest struct {
	// Kind is "pods" or "services".
	Kind      string
	Namespace string
	Name      string
	Port      int
	// HTTPS talks TLS to the port.
	HTTPS bool
	// Path starts with "/"; parameters go in Query.
	Path  string
	Query map[string]string
}

// ProxyResponse is the answer to a [ProxyRequest].
type ProxyResponse = protocol.K8sProxyResult

// K8sProxy makes a GET request to a pod or a service through the API server
// (needs k8s:proxy:<kind>:<port>, and the user's right to proxy). Any HTTP
// status is a response, not an error.
func (h *Host) K8sProxy(ctx context.Context, req ProxyRequest) (ProxyResponse, error) {
	var res ProxyResponse
	err := h.call(ctx, protocol.MethodK8sProxy, protocol.K8sProxyParams{
		Context: scopeFrom(ctx).kubeContext, Kind: req.Kind, Namespace: req.Namespace, Name: req.Name,
		Port: req.Port, HTTPS: req.HTTPS, Path: req.Path, Query: req.Query,
	}, &res)
	return res, err
}

// NotifyLevel is the level of a notification.
type NotifyLevel string

// Notification levels.
const (
	LevelInfo    NotifyLevel = protocol.LevelInfo
	LevelSuccess NotifyLevel = protocol.LevelSuccess
	LevelWarn    NotifyLevel = protocol.LevelWarn
	LevelError   NotifyLevel = protocol.LevelError
)

// Notify shows a toast (needs ui:notify; rate-limited).
func (h *Host) Notify(ctx context.Context, level NotifyLevel, message string) error {
	return h.call(ctx, protocol.MethodUINotify, protocol.UINotifyParams{Level: string(level), Message: message}, nil)
}

// ConfirmRequest is a yes/no question.
type ConfirmRequest struct {
	Title   string
	Message string
	// Destructive styles the prompt as dangerous.
	Destructive bool
}

// Confirm asks the user a yes/no question (needs ui:confirm). Do not use it
// to confirm writes: Vigie confirms them itself.
func (h *Host) Confirm(ctx context.Context, req ConfirmRequest) (bool, error) {
	var res protocol.UIConfirmResult
	err := h.call(ctx, protocol.MethodUIConfirm, protocol.UIConfirmParams{
		Title: req.Title, Message: req.Message, Destructive: req.Destructive,
	}, &res)
	return res.Confirmed, err
}

// OpenURL opens a URL in the user's browser (needs a network:<prefix>
// permission covering it).
func (h *Host) OpenURL(ctx context.Context, url string) error {
	return h.call(ctx, protocol.MethodUIOpenURL, protocol.UIOpenURLParams{URL: url}, nil)
}

// FetchRequest is an HTTP request made by Vigie on behalf of the plugin.
type FetchRequest struct {
	// Method defaults to "GET".
	Method  string
	URL     string
	Headers map[string]string
	// Body is at most [protocol.MaxFetchBodyBytes].
	Body []byte
	// TimeoutSeconds bounds the request (default and maximum 30).
	TimeoutSeconds int
}

// FetchResponse is the answer to a [FetchRequest].
type FetchResponse = protocol.NetFetchResult

// Fetch makes an HTTP request (needs a network:<prefix> permission covering
// the URL and every redirect). It is how WebAssembly plugins reach the
// network: they have no sockets. Any HTTP status is a response, not an
// error. [github.com/theo-mrn/vigie/pkg/sdk/sdkhttp] wraps it in an
// *http.Client.
func (h *Host) Fetch(ctx context.Context, req FetchRequest) (FetchResponse, error) {
	var res FetchResponse
	err := h.call(ctx, protocol.MethodNetFetch, protocol.NetFetchParams{
		Method: req.Method, URL: req.URL, Headers: req.Headers, Body: req.Body, TimeoutSeconds: req.TimeoutSeconds,
	}, &res)
	return res, err
}

// SigstoreVerifyRequest is a Sigstore bundle and what it signs: Artifact,
// or its ArtifactDigest ("sha256:<hex>").
type SigstoreVerifyRequest = protocol.SigstoreVerifyParams

// SigstoreVerifyResult says whether a bundle verifies, and who signed it.
type SigstoreVerifyResult = protocol.SigstoreVerifyResult

// SigstoreVerify verifies a keyless Sigstore signature as cosign does by
// default (a certificate from a trusted Fulcio, logged in a certificate
// transparency log, a signature logged in Rekor while the certificate was
// valid), with Vigie's trusted root of the Sigstore public instance. It
// checks no identity: the result says whose signature it is, the plugin
// decides whether to trust it. No permission is needed. A signature that
// does not verify is a result, not an error.
//
// Vigie runs it natively: a plugin need not embed a Sigstore library,
// which would make its WebAssembly module several times larger.
func (h *Host) SigstoreVerify(ctx context.Context, req SigstoreVerifyRequest) (SigstoreVerifyResult, error) {
	var res SigstoreVerifyResult
	err := h.call(ctx, protocol.MethodSigstoreVerify, req, &res)
	return res, err
}

// ClipboardWrite writes text to the clipboard (needs clipboard).
func (h *Host) ClipboardWrite(ctx context.Context, text string) error {
	return h.call(ctx, protocol.MethodClipboardWrite, protocol.ClipboardWriteParams{Text: text}, nil)
}

// Storage returns the plugin's private key-value storage, persisted by
// Vigie across runs (no permission needed). Keys match
// [protocol.StorageKeyPattern]; values are JSON, at most 64 KiB each.
func (h *Host) Storage() Storage { return Storage{h: h} }

// Storage is the plugin's private key-value storage.
type Storage struct {
	h *Host
}

// Get decodes the value of key into v and reports whether it exists.
func (s Storage) Get(ctx context.Context, key string, v any) (bool, error) {
	var res protocol.StorageGetResult
	if err := s.h.call(ctx, protocol.MethodStorageGet, protocol.StorageGetParams{Key: key}, &res); err != nil {
		return false, err
	}
	if !res.Found {
		return false, nil
	}
	if err := json.Unmarshal(res.Value, v); err != nil {
		return true, fmt.Errorf("sdk: storage %q: %w", key, err)
	}
	return true, nil
}

// Set stores v (marshaled to JSON) under key.
func (s Storage) Set(ctx context.Context, key string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("sdk: storage %q: %w", key, err)
	}
	return s.h.call(ctx, protocol.MethodStorageSet, protocol.StorageSetParams{Key: key, Value: data}, nil)
}

// Delete removes key; deleting a missing key is not an error.
func (s Storage) Delete(ctx context.Context, key string) error {
	return s.h.call(ctx, protocol.MethodStorageDelete, protocol.StorageDeleteParams{Key: key}, nil)
}
