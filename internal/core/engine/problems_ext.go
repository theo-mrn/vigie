package engine

import (
	"slices"
	"sync"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// problemsTTL bounds how often a report is rebuilt: the UI asks for it
// several times per frame (table, status bar, selection) and once per tick.
const problemsTTL = 900 * time.Millisecond

// problemsStale is how long the detection is reused while no cached object
// changes. Only time (a pod pending for too long, an old event) and node
// metrics change it then, and both are coarse.
const problemsStale = 15 * time.Second

// problemsChanged is the shortest interval between two detections while
// objects change: a crash shows up at most this late.
const problemsChanged = 2 * time.Second

// problemsRest scales the shortest interval between two detections with
// the time one takes: on a large busy cluster, objects change all the time
// and detecting without a pause would keep the UI loop busy.
const problemsRest = 10

// problemsMemo caches the last report per namespace of a session.
type problemsMemo struct {
	mu      sync.Mutex
	reports map[string]memoReport
}

type memoReport struct {
	at       time.Time // of rep
	rep      ProblemReport
	base     ProblemReport      // rep before plugin problems
	detected time.Time          // of base
	took     time.Duration      // to detect base
	rev      uint64             // cache revision base was detected at
	extra    []problems.Problem // plugin problems merged in rep
	merged   time.Time          // detected when rep was merged
}

// Problems implements Engine. The built-in detection runs again only when
// cached objects changed (or after problemsStale); plugin problems, served
// from their own cache, are merged at each refresh.
func (e *engine) Problems(namespace string) ProblemReport {
	st, id := e.current()
	if st == nil {
		return ProblemReport{SessionID: id, Namespace: namespace}
	}
	now := time.Now()
	m := &st.problems
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.reports[namespace]
	if ok && now.Sub(r.at) < problemsTTL {
		return r.rep
	}
	rev := st.sess.Cache().Revision()
	age := now.Sub(r.detected)
	if !ok || age >= problemsStale || (rev != r.rev && age >= max(problemsChanged, problemsRest*r.took)) {
		r.base = e.detectProblems(st, id, namespace, now)
		r.detected, r.rev, r.took = now, rev, time.Since(now)
	}
	extra := e.pluginProblems(st, namespace)
	if r.merged != r.detected || !sameProblems(extra, r.extra) {
		r.rep, r.extra, r.merged = withProblems(r.base, extra), extra, r.detected
	}
	if r.rep.Synced {
		st.apps.history.Observe(now, namespace, r.rep.Problems)
	}
	r.at = now
	if m.reports == nil {
		m.reports = map[string]memoReport{}
	}
	m.reports[namespace] = r
	return r.rep
}

// detectProblems runs the built-in detection.
func (e *engine) detectProblems(st *state, id uint64, namespace string, now time.Time) ProblemReport {
	rep := ProblemReport{SessionID: id, Namespace: namespace, Synced: true}
	c := st.sess.Cache()
	unlisted := map[string]bool{}
	list := func(k0 resource.Kind, ns string) []runtime.Object {
		k := st.kind(k0)
		objs, cst := c.ListWithStatus(k, ns)
		switch {
		case cst.Forbidden:
			rep.Unreadable = append(rep.Unreadable, k.Title())
			unlisted[k.ID()] = true
		case !cst.Synced && cst.Err == nil:
			rep.Synced = false
		}
		return objs
	}
	in := problems.Input{
		Now:          now,
		Pods:         typedList[corev1.Pod](list(resource.Pods, namespace)),
		ReplicaSets:  typedList[appsv1.ReplicaSet](list(resource.ReplicaSets, namespace)),
		Deployments:  typedList[appsv1.Deployment](list(resource.Deployments, namespace)),
		StatefulSets: typedList[appsv1.StatefulSet](list(resource.StatefulSets, namespace)),
		DaemonSets:   typedList[appsv1.DaemonSet](list(resource.DaemonSets, namespace)),
		Jobs:         typedList[batchv1.Job](list(resource.Jobs, namespace)),
		HPAs:         typedList[autoscalingv2.HorizontalPodAutoscaler](list(resource.HorizontalPodAutoscalers, namespace)),
		PDBs:         typedList[policyv1.PodDisruptionBudget](list(resource.PodDisruptionBudgets, namespace)),
		// A NotReady node explains failures in every namespace.
		Nodes:  typedList[corev1.Node](list(resource.Nodes, AllNamespaces)),
		PVCs:   typedList[corev1.PersistentVolumeClaim](list(resource.PersistentVolumeClaims, namespace)),
		Events: typedList[corev1.Event](list(resource.Events, namespace)),
	}
	for _, id := range problems.CustomKinds {
		k, ok := st.sess.Registry().ByID(id)
		if !ok || !k.Can("list") || !k.Can("watch") {
			continue // not installed in this cluster
		}
		ns := namespace
		if !k.Namespaced {
			ns = AllNamespaces
		}
		var items []*unstructured.Unstructured
		for _, o := range list(k, ns) {
			if u, ok := o.(*unstructured.Unstructured); ok {
				items = append(items, u)
			}
		}
		in.Custom = append(in.Custom, problems.Custom{Kind: k, Items: items})
	}
	in.Unlisted = unlisted
	e.fillWebhookProblems(st, &in, unlisted, &rep)
	in.NodeUsage, in.Volumes = e.saturationInput(st, in.Nodes, namespace)
	rep.Problems = problems.Detect(in, problems.Options{})
	slices.Sort(rep.Unreadable)
	rep.Unreadable = slices.Compact(rep.Unreadable)
	return rep
}

// pluginProblems returns the problems plugins found on objects of the
// cluster.
func (e *engine) pluginProblems(st *state, namespace string) []problems.Problem {
	if e.plug.mgr == nil {
		return nil
	}
	return slices.DeleteFunc(e.plug.mgr.Problems(st.name, namespace), func(p problems.Problem) bool {
		k, ok := st.sess.Registry().ByID(p.Ref.Kind)
		return !ok || k.Namespaced != (p.Ref.Namespace != "") // not an object of this cluster
	})
}

// withPluginProblems returns base with the problems plugins found.
func (e *engine) withPluginProblems(st *state, base ProblemReport) ProblemReport {
	return withProblems(base, e.pluginProblems(st, base.Namespace))
}

// withProblems returns base with extra problems, and its summary (base is
// not modified).
func withProblems(base ProblemReport, extra []problems.Problem) ProblemReport {
	rep := base
	rep.Problems = problems.Merge(base.Problems, extra) // a copy when extra is not empty
	rep.Summary = problems.Summarize(rep.Problems)
	return rep
}

func sameProblems(a, b []problems.Problem) bool {
	return slices.EqualFunc(a, b, func(p, q problems.Problem) bool {
		return p.Ref == q.Ref && p.Severity == q.Severity && p.Status == q.Status && p.Message == q.Message &&
			p.Since.Equal(q.Since) && p.Owner == q.Owner && p.Restarts == q.Restarts &&
			p.ResourceVersion == q.ResourceVersion && p.Source == q.Source
	})
}

// fillWebhookProblems attaches admission webhooks and, only when at least one
// webhook uses failurePolicy: Fail with a Service backend, fetches Services and
// Endpoints once both informers are synced.
func (e *engine) fillWebhookProblems(st *state, in *problems.Input, unlisted map[string]bool, rep *ProblemReport) {
	c := st.sess.Cache()
	reg := st.sess.Registry()
	listCluster := func(k0 resource.Kind) []runtime.Object {
		k, ok := reg.ByID(k0.ID())
		if !ok || !k.Can("list") || !k.Can("watch") {
			return nil
		}
		objs, cst := c.ListWithStatus(k, AllNamespaces)
		switch {
		case cst.Forbidden:
			rep.Unreadable = append(rep.Unreadable, k.Title())
			unlisted[k.ID()] = true
		case !cst.Synced && cst.Err == nil:
			rep.Synced = false
		}
		return objs
	}
	in.ValidatingWebhooks = typedList[admissionv1.ValidatingWebhookConfiguration](listCluster(resource.ValidatingWebhookConfigurations))
	in.MutatingWebhooks = typedList[admissionv1.MutatingWebhookConfiguration](listCluster(resource.MutatingWebhookConfigurations))

	needBackends := false
	for _, cfg := range in.ValidatingWebhooks {
		for i := range cfg.Webhooks {
			wh := &cfg.Webhooks[i]
			if wh.ClientConfig.Service != nil && (wh.FailurePolicy == nil || *wh.FailurePolicy == admissionv1.Fail) {
				needBackends = true
				break
			}
		}
	}
	for _, cfg := range in.MutatingWebhooks {
		if needBackends {
			break
		}
		for i := range cfg.Webhooks {
			wh := &cfg.Webhooks[i]
			if wh.ClientConfig.Service != nil && (wh.FailurePolicy == nil || *wh.FailurePolicy == admissionv1.Fail) {
				needBackends = true
				break
			}
		}
	}
	if !needBackends {
		return
	}
	svcObjs, svcSt := c.ListWithStatus(st.kind(resource.Services), AllNamespaces)
	epObjs, epSt := c.ListWithStatus(st.kind(resource.Endpoints), AllNamespaces)
	switch {
	case svcSt.Forbidden:
		unlisted[resource.Services.ID()] = true
	case !svcSt.Synced && svcSt.Err == nil:
		rep.Synced = false
	}
	switch {
	case epSt.Forbidden:
		unlisted[resource.Endpoints.ID()] = true
	case !epSt.Synced && epSt.Err == nil:
		rep.Synced = false
	}
	if svcSt.Synced && !svcSt.Forbidden && epSt.Synced && !epSt.Forbidden {
		in.Services = typedList[corev1.Service](svcObjs)
		in.Endpoints = typedList[corev1.Endpoints](epObjs) //nolint:staticcheck // still written by every supported cluster
	}
}

// typedList converts cached objects to their typed form. Built-in kinds
// are cached typed; an unstructured object (served by a dynamic informer)
// is converted, and anything else is skipped.
func typedList[T any, PT interface {
	*T
	runtime.Object
}](objs []runtime.Object) []PT {
	out := make([]PT, 0, len(objs))
	for _, o := range objs {
		switch v := o.(type) {
		case PT:
			out = append(out, v)
		case *unstructured.Unstructured:
			var t T
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(v.Object, &t); err == nil {
				out = append(out, PT(&t))
			}
		}
	}
	return out
}

// CountByNamespace implements Engine.
func (e *engine) CountByNamespace(k resource.Kind) (map[string]int, bool) {
	st, _ := e.current()
	if st == nil || k.GVR.Resource == "" {
		return nil, false
	}
	objs, ok := st.sess.Cache().PeekList(st.kind(k), AllNamespaces)
	if !ok {
		return nil, false
	}
	counts := map[string]int{}
	for _, o := range objs {
		if m, err := meta.Accessor(o); err == nil {
			counts[m.GetNamespace()]++
		}
	}
	return counts, true
}
