package builtin

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Parameter resolvers (action.ParamResolver): defaults and choices computed
// from the target, read from the session cache when it holds the object and
// from the API otherwise. They never write. The sentinels "current" and
// "auto" stay accepted by the actions, so a UI that ignores the resolvers
// keeps working.

var (
	_ action.ParamResolver = (*scaleAction)(nil)
	_ action.ParamResolver = (*copySecretAction)(nil)
	_ action.ParamResolver = (*shellAction)(nil)
	_ action.ParamResolver = (*portForwardAction)(nil)
	_ action.ParamResolver = (*drainAction)(nil)
)

// errNoTarget is returned by resolvers called without a target object.
func errNoTarget(id string) error { return userErrorf("%s: no target object", id) }

// typedAs converts a cached or fetched object to its typed form.
func typedAs[T any, PT interface {
	*T
	runtime.Object
}](obj runtime.Object) (PT, error) {
	switch o := obj.(type) {
	case PT:
		return o, nil
	case *unstructured.Unstructured:
		out := PT(new(T))
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(o.Object, out); err != nil {
			return nil, fmt.Errorf("convert %s: %w", o.GetKind(), err)
		}
		return out, nil
	}
	return nil, fmt.Errorf("unexpected object type %T", obj)
}

// --- workload.scale ---------------------------------------------------------

// ResolveParams implements action.ParamResolver: the default replica count
// is the current one (spec.replicas from the cache, else the scale
// subresource).
func (a *scaleAction) ResolveParams(ctx context.Context, t action.Target) ([]action.Param, error) {
	params := a.Descriptor().Params
	if len(t.Refs) == 0 {
		return params, errNoTarget(IDScale)
	}
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return params, err
	}
	n, err := currentReplicas(ctx, sess, t.Kind, t.Refs[0])
	if err != nil {
		return params, err
	}
	params[0].Default = strconv.Itoa(int(n))
	params[0].Prompt = fmt.Sprintf("Replicas (number, +N, -N; currently %d)", n)
	return params, nil
}

// currentReplicas reads spec.replicas of a Deployment, StatefulSet or
// ReplicaSet from the cache, falling back to the scale subresource.
func currentReplicas(ctx context.Context, sess *cluster.Session, k resource.Kind, r resource.Ref) (int32, error) {
	if c := sess.Cache(); c != nil && c.HasSynced(k, cacheScope(k, r)) {
		if obj, err := c.Get(k, r.Namespace, r.Name); err == nil {
			if n, ok := specReplicas(obj); ok {
				return n, nil
			}
		}
	}
	rctx, cancel := withTimeout(ctx)
	defer cancel()
	sc, err := getScale(rctx, sess, k, r)
	if err != nil {
		return 0, friendly(err, op{verb: "get the scale of", resource: k.GVR.Resource, namespace: r.Namespace, name: r.Name})
	}
	return sc.Spec.Replicas, nil
}

// specReplicas returns spec.replicas (1 when unset, the API default).
func specReplicas(obj runtime.Object) (int32, bool) {
	var p *int32
	switch o := obj.(type) {
	case *appsv1.Deployment:
		p = o.Spec.Replicas
	case *appsv1.StatefulSet:
		p = o.Spec.Replicas
	case *appsv1.ReplicaSet:
		p = o.Spec.Replicas
	case *unstructured.Unstructured:
		n, found, err := unstructured.NestedInt64(o.Object, "spec", "replicas")
		if err != nil {
			return 0, false
		}
		if !found {
			return 1, true
		}
		return int32(min(max(n, 0), 1<<30)), true
	default:
		return 0, false
	}
	if p == nil {
		return 1, true
	}
	return *p, true
}

// --- secret.copy-value --------------------------------------------------------

// ResolveParams implements action.ParamResolver: the choices are the
// Secret's keys (never its values), the default the key passed in
// Target.Params["key"] when valid, else the first key.
func (a *copySecretAction) ResolveParams(ctx context.Context, t action.Target) ([]action.Param, error) {
	params := a.Descriptor().Params
	if len(t.Refs) == 0 {
		return params, errNoTarget(IDCopySecret)
	}
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return params, err
	}
	keys, err := secretKeys(ctx, sess, t.Kind, t.Refs[0])
	if err != nil {
		return params, err
	}
	if len(keys) == 0 {
		return params, nil
	}
	params[0].Choices = keys
	params[0].Default = keys[0]
	if k := t.Params["key"]; k != "" && slices.Contains(keys, k) {
		params[0].Default = k
	}
	params[0].Prompt = "Key"
	return params, nil
}

// secretKeys lists the keys of a Secret, sorted: from the cache (which only
// holds keys), else from the API. Only the keys are read; the fetched object
// is dropped right away and never stored.
func secretKeys(ctx context.Context, sess *cluster.Session, k resource.Kind, r resource.Ref) ([]string, error) {
	obj, err := cachedOrLive(ctx, sess, k, r)
	if err != nil {
		return nil, err
	}
	switch s := obj.(type) {
	case *corev1.Secret:
		return secretKeyList(s), nil
	case *unstructured.Unstructured:
		data, _ := s.Object["data"].(map[string]any) // keys only: no deep copy of the values
		strData, _ := s.Object["stringData"].(map[string]any)
		keys := make([]string, 0, len(data)+len(strData))
		for key := range data {
			keys = append(keys, key)
		}
		for key := range strData {
			if _, dup := data[key]; !dup {
				keys = append(keys, key)
			}
		}
		slices.Sort(keys)
		return keys, nil
	}
	return nil, fmt.Errorf("unexpected secret type %T", obj)
}

// secretKeyList lists data and stringData keys, sorted and deduplicated.
func secretKeyList(s *corev1.Secret) []string {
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
	return keys
}

// --- pod.shell ---------------------------------------------------------------------

// ResolveParams implements action.ParamResolver: the choices are the pod's
// containers, the default the container row's, else the
// kubectl.kubernetes.io/default-container annotation, else the first one.
func (a *shellAction) ResolveParams(ctx context.Context, t action.Target) ([]action.Param, error) {
	params := a.Descriptor().Params
	if len(t.Refs) == 0 {
		return params, errNoTarget(IDShell)
	}
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return params, err
	}
	pod, rowContainer, err := cachedPod(ctx, sess, t)
	if err != nil {
		return params, err
	}
	names := containerNames(pod)
	if len(names) == 0 {
		return params, nil
	}
	params[0].Choices = names
	params[0].Prompt = "Container"
	params[0].Default = defaultContainer(pod, names, rowContainer, t.Params["container"])
	return params, nil
}

// defaultContainer picks the container an action on a pod uses by default.
func defaultContainer(pod *corev1.Pod, names []string, row, param string) string {
	switch ann := pod.Annotations[DefaultContainerAnnotation]; {
	case row != "" && slices.Contains(names, row):
		return row
	case param != "" && param != Auto && slices.Contains(names, param):
		return param
	case ann != "" && slices.Contains(names, ann):
		return ann
	case len(pod.Spec.Containers) > 0:
		return pod.Spec.Containers[0].Name
	}
	return names[0]
}

// cachedPod returns the pod of a pod or container row (cache, else API) and
// the container of a container row.
func cachedPod(ctx context.Context, sess *cluster.Session, t action.Target) (*corev1.Pod, string, error) {
	ref, container := t.Refs[0], ""
	if t.Kind.ID() == resource.Containers.ID() {
		pr, c, ok := resource.ParseContainerRef(ref)
		if !ok {
			return nil, "", userErrorf("%q is not a container reference", ref.Name)
		}
		ref, container = pr, c
	}
	k := resource.Pods
	if rk, ok := sess.Registry().ByID(k.ID()); ok {
		k = rk
	}
	obj, err := cachedOrLive(ctx, sess, k, ref)
	if err != nil {
		return nil, "", err
	}
	pod, err := typedAs[corev1.Pod](obj)
	if err != nil {
		return nil, "", err
	}
	return pod, container, nil
}

// --- pod.port-forward ------------------------------------------------------------

// portChoice matches the port choices offered by the resolver
// ("8080/TCP (http)"): the leading number is the port.
var portChoice = regexp.MustCompile(`^(\d+)/[A-Za-z]+(\s.*)?$`)

// normalizePort turns a port choice ("8080/TCP (http)") into its number;
// anything else is returned trimmed.
func normalizePort(v string) string {
	v = strings.TrimSpace(v)
	if m := portChoice.FindStringSubmatch(v); m != nil {
		return m[1]
	}
	return v
}

// portLabel renders a port choice: "8080/TCP (http)" or "8080/TCP".
func portLabel(port int32, proto corev1.Protocol, name string) string {
	if proto == "" {
		proto = corev1.ProtocolTCP
	}
	s := strconv.Itoa(int(port)) + "/" + string(proto)
	if name != "" {
		s += " (" + name + ")"
	}
	return s
}

// ResolveParams implements action.ParamResolver: the remote port choices
// are the TCP ports declared by the pod's containers (only the row's
// container for a container row) or by the service, the first one by
// default; the local port defaults to the same number (the service port
// for services).
func (a *portForwardAction) ResolveParams(ctx context.Context, t action.Target) ([]action.Param, error) {
	params := a.Descriptor().Params
	if len(t.Refs) == 0 {
		return params, errNoTarget(IDPortForward)
	}
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return params, err
	}
	var choices []string
	var numbers []int32
	if is(t.Kind, resource.Services) {
		obj, err := cachedOrLive(ctx, sess, t.Kind, t.Refs[0])
		if err != nil {
			return params, err
		}
		svc, err := typedAs[corev1.Service](obj)
		if err != nil {
			return params, err
		}
		for _, p := range svc.Spec.Ports {
			if p.Protocol == "" || p.Protocol == corev1.ProtocolTCP {
				choices = append(choices, portLabel(p.Port, p.Protocol, p.Name))
				numbers = append(numbers, p.Port)
			}
		}
	} else {
		pod, row, err := cachedPod(ctx, sess, t)
		if err != nil {
			return params, err
		}
		for _, c := range pod.Spec.Containers {
			if row != "" && c.Name != row {
				continue
			}
			for _, p := range c.Ports {
				if p.Protocol == "" || p.Protocol == corev1.ProtocolTCP {
					choices = append(choices, portLabel(p.ContainerPort, p.Protocol, p.Name))
					numbers = append(numbers, p.ContainerPort)
				}
			}
		}
	}
	if len(choices) == 0 {
		params[0].Prompt = "Remote port number (none declared)"
		params[0].Default = ""
		return params, nil
	}
	params[0].Choices = choices
	params[0].Default = choices[0]
	params[0].Prompt = "Remote port"
	if want := normalizePort(t.Params["remotePort"]); want != "" && want != Auto {
		for i, c := range choices {
			if normalizePort(c) == want {
				params[0].Default, numbers[0] = c, numbers[i]
				break
			}
		}
	}
	params[1].Default = strconv.Itoa(int(numbers[0]))
	params[1].Prompt = "Local port on 127.0.0.1 (0 = any free port)"
	return params, nil
}

// --- node.drain ----------------------------------------------------------------------

// yesNo are the choices of boolean parameters.
var yesNo = []string{"false", "true"}

// ResolveParams implements action.ParamResolver: yes/no choices for the
// boolean parameters, safe defaults (false), and prompts that tell how many
// pods of the node each option concerns.
func (a *drainAction) ResolveParams(ctx context.Context, t action.Target) ([]action.Param, error) {
	params := a.Descriptor().Params
	for i := range params {
		if params[i].Name == "deleteEmptyDirData" || params[i].Name == "force" {
			params[i].Choices = slices.Clone(yesNo)
			params[i].Default = "false"
		}
	}
	if len(t.Refs) == 0 {
		return params, errNoTarget(IDDrain)
	}
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return params, err
	}
	pods, err := nodePods(ctx, sess, t.Refs[0].Name)
	if err != nil {
		return params, err
	}
	emptyDir, unmanaged := 0, 0
	for _, v := range classify(pods, drainOptions{}) {
		if !v.block {
			continue
		}
		if hasLocalStorage(&v.pod) {
			emptyDir++
		}
		if metav1.GetControllerOf(&v.pod) == nil {
			unmanaged++
		}
	}
	for i := range params {
		switch params[i].Name {
		case "deleteEmptyDirData":
			params[i].Prompt = fmt.Sprintf("Evict pods using emptyDir volumes (their data is lost; %s)?", plural(emptyDir, "pod"))
		case "force":
			params[i].Prompt = fmt.Sprintf("Delete pods not managed by a controller (never recreated; %s)?", plural(unmanaged, "pod"))
		}
	}
	return params, nil
}
