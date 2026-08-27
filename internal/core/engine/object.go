package engine

import (
	"context"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/kubectl/pkg/describe"

	"github.com/theo-mrn/vigie/internal/core/cache"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Details returns the structured details of one object, from cache.
func (e *engine) Details(ref resource.Ref) (render.Details, error) {
	st, _ := e.current()
	if st == nil {
		return render.Details{}, ErrNoSession
	}
	k, obj, err := e.object(st, ref)
	if err != nil {
		return render.Details{}, err
	}
	rr, _ := e.renderer(st, k)
	return safeDetails(rr, obj)
}

func safeDetails(rr render.Renderer, obj runtime.Object) (d render.Details, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("render details: %v", r)
		}
	}()
	return rr.Details(obj), nil
}

// YAML returns the object as YAML with Secret values masked, from cache.
func (e *engine) YAML(ref resource.Ref) (string, error) {
	st, _ := e.current()
	if st == nil {
		return "", ErrNoSession
	}
	k, obj, err := e.object(st, ref)
	if err != nil {
		return "", err
	}
	out, err := render.ToYAML(obj, k.GVK)
	if err != nil {
		return "", fmt.Errorf("yaml of %s: %w", ref, err)
	}
	return out, nil
}

// Describe returns kubectl-describe output. Secrets are described locally
// from the cache, which never holds values: nothing can leak, not even sizes.
func (e *engine) Describe(ctx context.Context, ref resource.Ref) (string, error) {
	st, _ := e.current()
	if st == nil {
		return "", ErrNoSession
	}
	k, ok := st.kindByID(ref.Kind)
	if !ok {
		return "", fmt.Errorf("describe: unknown kind %q", ref.Kind)
	}
	if k.ID() == resource.Secrets.ID() {
		_, obj, err := e.object(st, ref)
		if err != nil {
			return "", err
		}
		sec, ok := obj.(*corev1.Secret)
		if !ok {
			return "", fmt.Errorf("describe %s: unexpected object %T", ref, obj)
		}
		return DescribeSecret(sec), nil
	}
	cfg := st.sess.RESTConfig()
	if cfg == nil {
		return "", fmt.Errorf("describe %s: no live connection", ref)
	}
	cfg.Timeout = cluster.RequestTimeout
	var d describe.ResourceDescriber
	if !k.CRD {
		d, _ = describe.DescriberFor(k.GVK.GroupKind(), cfg)
	}
	if d == nil {
		scope := meta.RESTScopeRoot
		if k.Namespaced {
			scope = meta.RESTScopeNamespace
		}
		mapping := &meta.RESTMapping{Resource: k.GVR, GroupVersionKind: k.GVK, Scope: scope}
		d, _ = describe.GenericDescriberFor(mapping, cfg)
	}
	if d == nil {
		return "", fmt.Errorf("describe %s: no describer", ref)
	}
	type result struct {
		out string
		err error
	}
	// kubectl describers take no context: run them aside, bounded by the
	// request timeout, and give up as soon as ctx is cancelled.
	resc := make(chan result, 1)
	go func() {
		out, err := d.Describe(ref.Namespace, ref.Name, describe.DescriberSettings{ShowEvents: true, ChunkSize: 500})
		resc <- result{out, err}
	}()
	select {
	case r := <-resc:
		if r.err != nil {
			return "", fmt.Errorf("describe %s: %w", ref, r.err)
		}
		return r.out, nil
	case <-ctx.Done():
		return "", fmt.Errorf("describe %s: %w", ref, ctx.Err())
	}
}

// DescribeSecret describes a Secret without any value or size. It strips
// the values itself, so it is safe even on an object straight from the API.
func DescribeSecret(sec *corev1.Secret) string {
	s := sec.DeepCopy()
	cache.StripSecret(s)
	delete(s.Annotations, cache.LastAppliedAnnotation)
	var b strings.Builder
	fmt.Fprintf(&b, "Name:         %s\n", s.Name)
	fmt.Fprintf(&b, "Namespace:    %s\n", s.Namespace)
	writeMap(&b, "Labels:       ", s.Labels)
	writeMap(&b, "Annotations:  ", s.Annotations)
	fmt.Fprintf(&b, "\nType:  %s\n\nData\n====\n", s.Type)
	keys := make([]string, 0, len(s.Data))
	for k := range s.Data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "%s:  %s\n", k, render.MaskedValue)
	}
	return b.String()
}

func writeMap(b *strings.Builder, prefix string, m map[string]string) {
	if len(m) == 0 {
		b.WriteString(prefix + "<none>\n")
		return
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pad := strings.Repeat(" ", len(prefix))
	for i, k := range keys {
		p := pad
		if i == 0 {
			p = prefix
		}
		fmt.Fprintf(b, "%s%s=%s\n", p, k, m[k])
	}
}
