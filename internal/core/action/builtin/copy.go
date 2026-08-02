package builtin

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// copyNameAction copies the selected names to the clipboard.
type copyNameAction struct{}

func (a *copyNameAction) Descriptor() action.Descriptor {
	return descriptor(action.Descriptor{ID: IDCopyName, Title: "Copy name", Multi: true})
}

func (a *copyNameAction) Applies(k resource.Kind) bool { return k.GVR.Resource != "" }

func names(t action.Target) []string {
	out := make([]string, 0, len(t.Refs))
	for _, r := range t.Refs {
		if _, c, ok := resource.ParseContainerRef(r); ok {
			out = append(out, c)
			continue
		}
		out = append(out, r.Name)
	}
	return out
}

func (a *copyNameAction) Preview(_ context.Context, t action.Target) (action.Preview, error) {
	n := names(t)
	if len(n) == 1 {
		return action.Preview{Summary: fmt.Sprintf("Copy %q to the clipboard.", n[0])}, nil
	}
	return action.Preview{Summary: fmt.Sprintf("Copy %d names to the clipboard, one per line.", len(n))}, nil
}

func (a *copyNameAction) Run(_ context.Context, t action.Target) (action.Result, error) {
	n := names(t)
	msg := "Copied " + n[0]
	if len(n) > 1 {
		msg = fmt.Sprintf("Copied %d names", len(n))
	}
	return action.Result{Copy: strings.Join(n, "\n"), Message: msg}, nil
}

// copyYAMLAction copies the YAML of objects, Secret values masked
// (render.ToYAML), from the cache when it holds them.
type copyYAMLAction struct{ env *env }

func (a *copyYAMLAction) Descriptor() action.Descriptor {
	return descriptor(action.Descriptor{ID: IDCopyYAML, Title: "Copy YAML", Key: "Y", Multi: true})
}

func (a *copyYAMLAction) Applies(k resource.Kind) bool { return isAPIKind(k) && k.Can("get") }

func (a *copyYAMLAction) Preview(_ context.Context, t action.Target) (action.Preview, error) {
	s := fmt.Sprintf("Copy the YAML of %s %s to the clipboard.", kindLabel(t.Kind), refLabel(t.Refs[0]))
	if len(t.Refs) > 1 {
		s = fmt.Sprintf("Copy the YAML of %d %s to the clipboard (multi-document).", len(t.Refs), t.Kind.GVR.Resource)
	}
	if is(t.Kind, resource.Secrets) {
		s += "\nSecret values are masked."
	}
	return action.Preview{Summary: s}, nil
}

func (a *copyYAMLAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return action.Result{}, err
	}
	docs := make([]string, 0, len(t.Refs))
	for _, r := range t.Refs {
		obj, err := cachedOrLive(ctx, sess, t.Kind, r)
		if err != nil {
			return action.Result{}, err
		}
		y, err := render.ToYAML(obj, t.Kind.GVK)
		if err != nil {
			return action.Result{}, fmt.Errorf("render %s: %w", refLabel(r), err)
		}
		docs = append(docs, y)
	}
	msg := fmt.Sprintf("Copied the YAML of %s", refLabel(t.Refs[0]))
	if len(docs) > 1 {
		msg = fmt.Sprintf("Copied the YAML of %d %s", len(docs), t.Kind.GVR.Resource)
	}
	return action.Result{Copy: strings.Join(docs, "---\n"), Message: msg}, nil
}

// cachedOrLive returns an object from the informer cache, or from the API
// when the cache does not hold it (informer not started or not synced).
func cachedOrLive(ctx context.Context, sess *cluster.Session, k resource.Kind, r resource.Ref) (runtime.Object, error) {
	if c := sess.Cache(); c != nil && c.HasSynced(k, cacheScope(k, r)) {
		if obj, err := c.Get(k, r.Namespace, r.Name); err == nil {
			return obj, nil
		}
	}
	dyn := sess.Dynamic()
	if dyn == nil {
		return nil, fmt.Errorf("get %s: no dynamic client", refLabel(r))
	}
	rctx, cancel := withTimeout(ctx)
	defer cancel()
	u, err := resourceClient(dyn, k, r.Namespace).Get(rctx, r.Name, metav1.GetOptions{})
	if err != nil {
		return nil, friendly(err, op{verb: "get", resource: k.GVR.Resource, namespace: r.Namespace, name: r.Name})
	}
	return u, nil
}

// cacheScope is the informer scope that holds r: Vigie runs namespaced
// informers per namespace, cluster-scoped ones with "".
func cacheScope(k resource.Kind, r resource.Ref) string {
	if k.Namespaced {
		return r.Namespace
	}
	return ""
}

// copySecretAction copies one decoded Secret value, fetched from the API
// (the cache never holds values). Audited; the value is never logged.
type copySecretAction struct{ env *env }

func (a *copySecretAction) Descriptor() action.Descriptor {
	return descriptor(action.Descriptor{
		ID: IDCopySecret, Title: "Copy secret value", Audit: true,
		Params: []action.Param{{Name: "key", Prompt: "Key (auto = the only key)", Default: Auto}},
	})
}

func (a *copySecretAction) Applies(k resource.Kind) bool {
	return is(k, resource.Secrets) && k.Can("get")
}

func (a *copySecretAction) secret(ctx context.Context, t action.Target) (*corev1.Secret, string, error) {
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return nil, "", err
	}
	r := t.Refs[0]
	rctx, cancel := withTimeout(ctx)
	defer cancel()
	s, err := sess.Clientset().CoreV1().Secrets(r.Namespace).Get(rctx, r.Name, metav1.GetOptions{})
	if err != nil {
		return nil, "", friendly(err, op{verb: "get", resource: "secrets", namespace: r.Namespace, name: r.Name})
	}
	key, err := SecretKey(s, t.Params["key"])
	if err != nil {
		return nil, "", err
	}
	return s, key, nil
}

// SecretKey resolves a key of a Secret: the given one, or the only one
// when key is "" or "auto".
func SecretKey(s *corev1.Secret, key string) (string, error) {
	keys := make([]string, 0, len(s.Data)+len(s.StringData))
	for k := range s.Data {
		keys = append(keys, k)
	}
	for k := range s.StringData {
		if _, dup := s.Data[k]; !dup {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	if key == "" || key == Auto {
		switch len(keys) {
		case 0:
			return "", userErrorf("secret %s/%s has no keys", s.Namespace, s.Name)
		case 1:
			return keys[0], nil
		}
		return "", userErrorf("secret %s/%s has several keys (%s): choose one", s.Namespace, s.Name, strings.Join(keys, ", "))
	}
	if !slices.Contains(keys, key) {
		return "", userErrorf("secret %s/%s has no key %q (keys: %s)", s.Namespace, s.Name, key, strings.Join(keys, ", "))
	}
	return key, nil
}

// SecretValueOf returns the decoded value of a key.
func SecretValueOf(s *corev1.Secret, key string) []byte {
	if v, ok := s.Data[key]; ok {
		return v
	}
	return []byte(s.StringData[key])
}

func (a *copySecretAction) Preview(ctx context.Context, t action.Target) (action.Preview, error) {
	s, key, err := a.secret(ctx, t)
	if err != nil {
		return action.Preview{}, err
	}
	return action.Preview{Summary: fmt.Sprintf(
		"Copy the value of key %q of secret %s/%s (context %s) to the clipboard.\n"+
			"The copy is recorded in the audit log (never the value). Clear your clipboard after use.",
		key, s.Namespace, s.Name, t.Context)}, nil
}

func (a *copySecretAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	s, key, err := a.secret(ctx, t)
	if err != nil {
		return action.Result{}, err
	}
	v := SecretValueOf(s, key)
	if !utf8.Valid(v) {
		return action.Result{}, userErrorf("the value of %q is binary (%d bytes): not copied", key, len(v))
	}
	return action.Result{
		Copy:    string(v),
		Message: fmt.Sprintf("Copied %s/%s[%s] (%d bytes)", s.Namespace, s.Name, key, len(v)),
	}, nil
}
