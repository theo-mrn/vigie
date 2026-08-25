package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"

	"github.com/theo-mrn/vigie/internal/core/cache"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// maxListLimit caps k8s/list pages (protocol §12.1).
const maxListLimit = 500

// cachePrefix marks continue tokens of lists served from the cache.
const cachePrefix = "cache:"

// target resolves the context and kind of a k8s request: the context must
// be open in Vigie (ADR 0007 #4) and the kind known to it.
func (a *api) target(contextName, kindID string) (*cluster.Session, resource.Kind, string, error) {
	b := a.in.shared.backend
	if b == nil {
		return nil, resource.Kind{}, "", protocol.NewError(protocol.CodeUnavailable, "no cluster session")
	}
	sess, ok := b.Session(contextName)
	if !ok || sess == nil {
		if contextName == "" {
			return nil, resource.Kind{}, "", protocol.NewError(protocol.CodeUnavailable, "no active context")
		}
		return nil, resource.Kind{}, "", protocol.Errorf(protocol.CodeInvalidTarget, "context %q is not open in Vigie", protocol.SanitizeLine(contextName, 128))
	}
	k, ok := KindByID(sess, kindID)
	if !ok {
		return nil, resource.Kind{}, "", protocol.Errorf(protocol.CodeInvalidTarget, "unknown kind %q in context %q", kindID, sess.Context)
	}
	return sess, k, sess.Context, nil
}

// KindByID resolves a kind ID against a session's discovered kinds, then
// the builtin kinds.
func KindByID(sess *cluster.Session, id string) (resource.Kind, bool) {
	if sess != nil && sess.Registry() != nil {
		if k, ok := sess.Registry().ByID(id); ok {
			return k, true
		}
	}
	for _, k := range resource.Builtins() {
		if k.ID() == id {
			return k, true
		}
	}
	return resource.Kind{}, false
}

func resourceClient(dyn dynamic.Interface, k resource.Kind, ns string) dynamic.ResourceInterface {
	if k.Namespaced && ns != "" {
		return dyn.Resource(k.GVR).Namespace(ns)
	}
	return dyn.Resource(k.GVR)
}

// MapAPIError converts an API server error into a protocol error: 403 is
// Forbidden (the user's own RBAC), 404 NotFound, 409 Conflict…
func MapAPIError(err error) error {
	if err == nil {
		return nil
	}
	var perr *protocol.Error
	if errors.As(err, &perr) {
		return perr
	}
	msg := protocol.SanitizeLine(err.Error(), maxErrorRunes)
	switch {
	case apierrors.IsForbidden(err), errors.Is(err, cache.ErrForbidden):
		return protocol.Errorf(protocol.CodeForbidden, "%s", msg)
	case apierrors.IsNotFound(err):
		return protocol.Errorf(protocol.CodeNotFound, "%s", msg)
	case apierrors.IsConflict(err), apierrors.IsAlreadyExists(err):
		return protocol.Errorf(protocol.CodeConflict, "%s", msg)
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err), apierrors.IsUnsupportedMediaType(err):
		return protocol.Errorf(protocol.CodeInvalidParams, "%s", msg)
	case apierrors.IsTimeout(err), apierrors.IsServerTimeout(err), errors.Is(err, context.DeadlineExceeded):
		return protocol.Errorf(protocol.CodeTimeout, "%s", msg)
	case errors.Is(err, context.Canceled):
		return protocol.Errorf(protocol.CodeCancelled, "%s", msg)
	case apierrors.IsServiceUnavailable(err), apierrors.IsTooManyRequests(err), apierrors.IsInternalError(err):
		return protocol.Errorf(protocol.CodeUnavailable, "%s", msg)
	}
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		return protocol.Errorf(protocol.CodeInternalError, "%s", msg)
	}
	return protocol.Errorf(protocol.CodeUnavailable, "%s", msg)
}

// ToUnstructured returns the content of an object as unstructured JSON
// with apiVersion and kind set (typed informer objects have no TypeMeta).
func ToUnstructured(k resource.Kind, obj runtime.Object) (map[string]any, error) {
	var content map[string]any
	if u, ok := obj.(*unstructured.Unstructured); ok {
		content = u.UnstructuredContent()
	} else {
		c, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		if err != nil {
			return nil, fmt.Errorf("convert %s: %w", k.ID(), err)
		}
		content = c
	}
	if s, _ := content["apiVersion"].(string); s == "" && !k.GVK.Empty() {
		content["apiVersion"] = k.GVK.GroupVersion().String()
	}
	if s, _ := content["kind"].(string); s == "" && k.GVK.Kind != "" {
		content["kind"] = k.GVK.Kind
	}
	return content, nil
}

// WireObject converts an object into what a plugin receives (protocol
// §11.1): its reference and resourceVersion and, when perms can read the
// kind, its content — Secret values masked unless k8s:secrets, without
// managedFields (protocol.PrepareObject).
func WireObject(k resource.Kind, obj runtime.Object, perms protocol.PermissionSet) (protocol.Object, error) {
	m, err := meta.Accessor(obj)
	if err != nil {
		return protocol.Object{}, fmt.Errorf("object of kind %s: %w", k.ID(), err)
	}
	o := protocol.Object{
		Ref:             protocol.Ref{Kind: k.ID(), Namespace: m.GetNamespace(), Name: m.GetName(), UID: string(m.GetUID())},
		ResourceVersion: m.GetResourceVersion(),
	}
	if !perms.CanRead(k.ID()) {
		return o, nil
	}
	content, err := ToUnstructured(k, obj)
	if err != nil {
		return protocol.Object{}, err
	}
	raw, err := json.Marshal(content)
	if err != nil {
		return protocol.Object{}, fmt.Errorf("encode %s: %w", k.ID(), err)
	}
	o.Raw, err = protocol.PrepareObject(raw, k.ID(), perms.RevealSecrets())
	if err != nil {
		return protocol.Object{}, fmt.Errorf("prepare %s: %w", k.ID(), err)
	}
	return o, nil
}

func (a *api) wire(k resource.Kind, obj runtime.Object) (protocol.Object, error) {
	o, err := WireObject(k, obj, a.in.perms)
	if err != nil {
		return protocol.Object{}, protocol.Errorf(protocol.CodeInternalError, "%s", err.Error())
	}
	return o, nil
}

// fromCache reports whether reads of (k, ns) may be served by the cache:
// an informer already runs for that scope (plugins never start informers
// by reading), and the cache holds what the plugin may see (the cache
// strips Secret values: plugins granted k8s:secrets read from the API).
func (a *api) fromCache(sess *cluster.Session, k resource.Kind, ns string) bool {
	if k.ID() == protocol.SecretsKind && a.in.perms.RevealSecrets() {
		return false
	}
	c := sess.Cache()
	if c == nil {
		return false
	}
	running := c.IsRunning(k, "") || (ns != "" && c.IsRunning(k, ns))
	return running && c.Status(k, ns).Synced
}

func (a *api) list(ctx context.Context, req *protocol.Request) (any, error) {
	var p protocol.K8sListParams
	if err := req.DecodeParams(&p); err != nil {
		return nil, err
	}
	sess, k, _, err := a.target(p.Context, p.Kind)
	if err != nil {
		return nil, err
	}
	if !k.Namespaced {
		p.Namespace = ""
	}
	limit := p.Limit
	if limit <= 0 || limit > maxListLimit {
		limit = maxListLimit
	}
	sel := labels.Everything()
	if p.LabelSelector != "" {
		if sel, err = labels.Parse(p.LabelSelector); err != nil {
			return nil, protocol.Errorf(protocol.CodeInvalidParams, "invalid label selector: %s", protocol.SanitizeLine(err.Error(), 256))
		}
	}
	cacheToken := p.Continue == "" || strings.HasPrefix(p.Continue, cachePrefix)
	if p.FieldSelector == "" && cacheToken && a.fromCache(sess, k, p.Namespace) {
		return a.listCache(sess, k, p, sel, limit)
	}
	if strings.HasPrefix(p.Continue, cachePrefix) {
		p.Continue = "" // the informer went away: restart from the API
	}
	ctx, cancel := context.WithTimeout(ctx, protocol.DefaultTimeout(protocol.MethodK8sList))
	defer cancel()
	ul, err := resourceClient(sess.Dynamic(), k, p.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: p.LabelSelector, FieldSelector: p.FieldSelector, Limit: int64(limit), Continue: p.Continue,
	})
	if err != nil {
		return nil, MapAPIError(err)
	}
	res := protocol.K8sListResult{Items: make([]protocol.Object, 0, len(ul.Items)), ResourceVersion: ul.GetResourceVersion(), Continue: ul.GetContinue()}
	for i := range ul.Items {
		o, err := a.wire(k, &ul.Items[i])
		if err != nil {
			return nil, err
		}
		res.Items = append(res.Items, o)
	}
	return res, nil
}

func (a *api) listCache(sess *cluster.Session, k resource.Kind, p protocol.K8sListParams, sel labels.Selector, limit int) (any, error) {
	objs, st := sess.Cache().ListWithStatus(k, p.Namespace)
	if st.Forbidden {
		return nil, protocol.Errorf(protocol.CodeForbidden, "listing %s is forbidden", k.ID())
	}
	type item struct {
		key string
		obj runtime.Object
	}
	items := make([]item, 0, len(objs))
	for _, o := range objs {
		m, err := meta.Accessor(o)
		if err != nil || !sel.Matches(labels.Set(m.GetLabels())) {
			continue
		}
		items = append(items, item{key: m.GetNamespace() + "/" + m.GetName(), obj: o})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].key < items[j].key })
	start := 0
	if p.Continue != "" {
		n, err := strconv.Atoi(strings.TrimPrefix(p.Continue, cachePrefix))
		if err != nil || n < 0 {
			return nil, protocol.NewError(protocol.CodeInvalidParams, "invalid continue token")
		}
		start = min(n, len(items))
	}
	end := min(start+limit, len(items))
	res := protocol.K8sListResult{Items: make([]protocol.Object, 0, end-start)}
	for _, it := range items[start:end] {
		o, err := a.wire(k, it.obj)
		if err != nil {
			return nil, err
		}
		res.Items = append(res.Items, o)
	}
	if end < len(items) {
		res.Continue = cachePrefix + strconv.Itoa(end)
	}
	return res, nil
}

func (a *api) get(ctx context.Context, req *protocol.Request) (any, error) {
	var p protocol.K8sGetParams
	if err := req.DecodeParams(&p); err != nil {
		return nil, err
	}
	sess, k, _, err := a.target(p.Context, p.Kind)
	if err != nil {
		return nil, err
	}
	if p.Name == "" {
		return nil, protocol.NewError(protocol.CodeInvalidParams, "name is required")
	}
	if !k.Namespaced {
		p.Namespace = ""
	} else if p.Namespace == "" {
		return nil, protocol.Errorf(protocol.CodeInvalidTarget, "%s is namespaced: namespace is required", k.ID())
	}
	var obj runtime.Object
	if a.fromCache(sess, k, p.Namespace) {
		obj, err = sess.Cache().Get(k, p.Namespace, p.Name)
	} else {
		ctx, cancel := context.WithTimeout(ctx, protocol.DefaultTimeout(protocol.MethodK8sGet))
		defer cancel()
		obj, err = resourceClient(sess.Dynamic(), k, p.Namespace).Get(ctx, p.Name, metav1.GetOptions{})
	}
	if err != nil {
		return nil, MapAPIError(err)
	}
	o, err := a.wire(k, obj)
	if err != nil {
		return nil, err
	}
	return protocol.K8sGetResult{Object: o}, nil
}
