package engine

import (
	"context"
	"errors"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"

	"github.com/theo-mrn/vigie/internal/core/cache"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/logs"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// ErrNoLogTarget is returned (wrapped) by Logs for targets that have no logs.
var ErrNoLogTarget = errors.New("no logs for this object")

// Logs starts streaming logs from the active session. Targets are pods,
// containers ("<pod>/<container>"), or deployments, statefulsets,
// daemonsets, replicasets, jobs and services, resolved to their pods with
// the same selectors as Drill; new matching pods are followed.
//
// It never waits on the network except to resolve a workload missing from
// the cache. ctx bounds the stream's lifetime (it is not a start timeout):
// cancelling it, closing the engine or calling Close stops the stream.
func (e *engine) Logs(ctx context.Context, req logs.Request) (logs.Stream, error) {
	st, _ := e.current()
	if st == nil {
		return nil, ErrNoSession
	}
	if len(req.Targets) == 0 {
		return nil, errors.New("logs: no target")
	}
	targets := make([]logs.Target, 0, len(req.Targets))
	for _, ref := range req.Targets {
		t, err := e.logTarget(ctx, st, ref, req.Container)
		if err != nil {
			return nil, fmt.Errorf("logs: %w", err)
		}
		targets = append(targets, t)
	}
	bufferLines := req.BufferLines
	if bufferLines <= 0 {
		bufferLines = e.opts.LogBufferLines
	}
	kube := st.sess.Clientset()
	opener := logs.ClientsetOpener(kube)
	if e.opts.LogOpener != nil {
		opener = e.opts.LogOpener(kube)
	}

	// The stream also stops with the engine.
	sctx, cancel := context.WithCancel(ctx)
	stopWithEngine := context.AfterFunc(e.ctx, cancel)
	s, err := logs.Start(sctx, logs.Options{
		Targets:     targets,
		Previous:    req.Previous,
		TailLines:   req.TailLines,
		Since:       req.Since,
		BufferLines: bufferLines,
		Pods:        cachePods{cache: st.sess.Cache(), kind: st.kind(resource.Pods)},
		Opener:      opener,
		Now:         e.now,
		OnClose:     func() { stopWithEngine(); cancel() },
	})
	if err != nil {
		stopWithEngine()
		cancel()
		return nil, fmt.Errorf("logs: %w", err)
	}
	return s, nil
}

// logTarget resolves one request target.
func (e *engine) logTarget(ctx context.Context, st *state, ref resource.Ref, container string) (logs.Target, error) {
	switch ref.Kind {
	case resource.Pods.ID():
		if ref.Name == "" || ref.Namespace == "" {
			return logs.Target{}, fmt.Errorf("invalid pod reference %s", ref)
		}
		return logs.Target{Namespace: ref.Namespace, Pod: ref.Name, Container: container, Name: "pod/" + ref.Name}, nil
	case resource.Containers.ID():
		pod, c, ok := resource.ParseContainerRef(ref)
		if !ok || pod.Namespace == "" {
			return logs.Target{}, fmt.Errorf("invalid container reference %s", ref)
		}
		return logs.Target{Namespace: pod.Namespace, Pod: pod.Name, Container: c, Name: "container/" + ref.Name}, nil
	case resource.Deployments.ID(), resource.StatefulSets.ID(), resource.DaemonSets.ID(),
		resource.ReplicaSets.ID(), resource.Jobs.ID(), resource.Services.ID():
	default:
		return logs.Target{}, fmt.Errorf("%s: %w (pods, containers, deployments, statefulsets, daemonsets, replicasets, jobs and services have logs)", ref, ErrNoLogTarget)
	}

	obj, err := e.workload(ctx, st, ref)
	if err != nil {
		return logs.Target{}, err
	}
	q, ok := podQuery(obj)
	if !ok {
		return logs.Target{}, fmt.Errorf("%s: %w (it selects no pods)", ref, ErrNoLogTarget)
	}
	f, err := newFilter(&q)
	if err != nil {
		return logs.Target{}, fmt.Errorf("%s: %w", ref, err)
	}
	name := ref.Name
	if k, ok := st.kindByID(ref.Kind); ok {
		name = shortName(k) + "/" + ref.Name
	}
	return logs.Target{
		Namespace: ref.Namespace, Container: container, Name: name,
		Match: func(p *corev1.Pod) bool { return f.match(p) },
	}, nil
}

// workload returns a workload from the cache, or from the API server when
// the cache does not have it (yet).
func (e *engine) workload(ctx context.Context, st *state, ref resource.Ref) (runtime.Object, error) {
	if _, obj, err := e.object(st, ref); err == nil {
		return obj, nil
	}
	ctx, cancel := context.WithTimeout(ctx, cluster.RequestTimeout)
	defer cancel()
	obj, err := getWorkload(ctx, st.sess.Clientset(), ref)
	if err != nil {
		return nil, fmt.Errorf("get %s: %w", ref, err)
	}
	return obj, nil
}

func getWorkload(ctx context.Context, kube kubernetes.Interface, ref resource.Ref) (runtime.Object, error) {
	opts := metav1.GetOptions{}
	switch ref.Kind {
	case resource.Deployments.ID():
		return kube.AppsV1().Deployments(ref.Namespace).Get(ctx, ref.Name, opts)
	case resource.StatefulSets.ID():
		return kube.AppsV1().StatefulSets(ref.Namespace).Get(ctx, ref.Name, opts)
	case resource.DaemonSets.ID():
		return kube.AppsV1().DaemonSets(ref.Namespace).Get(ctx, ref.Name, opts)
	case resource.ReplicaSets.ID():
		return kube.AppsV1().ReplicaSets(ref.Namespace).Get(ctx, ref.Name, opts)
	case resource.Jobs.ID():
		return kube.BatchV1().Jobs(ref.Namespace).Get(ctx, ref.Name, opts)
	case resource.Services.ID():
		return kube.CoreV1().Services(ref.Namespace).Get(ctx, ref.Name, opts)
	default:
		return nil, ErrNoLogTarget
	}
}

// podQuery is the pod filter of a workload, as in Drill: its selector, or
// its owner UID when the selector is missing or matches everything.
func podQuery(obj runtime.Object) (Query, bool) {
	var q Query
	switch o := obj.(type) {
	case *appsv1.Deployment:
		return withSelector(q, o.Spec.Selector, "")
	case *appsv1.StatefulSet:
		return withSelector(q, o.Spec.Selector, o.UID)
	case *appsv1.DaemonSet:
		return withSelector(q, o.Spec.Selector, o.UID)
	case *appsv1.ReplicaSet:
		return withSelector(q, o.Spec.Selector, o.UID)
	case *batchv1.Job:
		return withSelector(q, o.Spec.Selector, o.UID)
	case *corev1.Service:
		if len(o.Spec.Selector) == 0 {
			return Query{}, false
		}
		q.LabelSelector = labels.SelectorFromSet(o.Spec.Selector).String()
		return q, true
	default:
		return Query{}, false
	}
}

// cachePods serves the log streamer from the session's pod informer.
type cachePods struct {
	cache *cache.Cache
	kind  resource.Kind
}

// Pods implements logs.PodLister.
func (c cachePods) Pods(namespace string) ([]*corev1.Pod, bool, error) {
	objs, cst := c.cache.ListWithStatus(c.kind, namespace)
	if cst.Forbidden {
		return nil, false, fmt.Errorf("list pods: %w", cache.ErrForbidden)
	}
	pods := make([]*corev1.Pod, 0, len(objs))
	for _, o := range objs {
		if p, ok := o.(*corev1.Pod); ok {
			pods = append(pods, p)
		}
	}
	if !cst.Synced && cst.Err != nil {
		return pods, false, cst.Err
	}
	return pods, cst.Synced, nil
}

// Watch implements logs.PodLister.
func (c cachePods) Watch(namespace string) (<-chan struct{}, func()) {
	return c.cache.Subscribe(c.kind, namespace)
}
