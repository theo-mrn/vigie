package engine

import (
	"slices"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/apps"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// AppsReport is the result of Engine.Apps.
type AppsReport struct {
	SessionID uint64
	Namespace string
	apps.Report
	// Synced is false while the lists are still loading.
	Synced bool
	// Unreadable are the kinds RBAC does not let us list in this scope:
	// links through them are unknown, not absent.
	Unreadable []string
}

// appsMemo caches the last report per namespace of a session, and records
// the history of the applications.
type appsMemo struct {
	mu      sync.Mutex
	reports map[string]appsEntry
	history apps.History
}

type appsEntry struct {
	at, built time.Time
	rev       uint64
	took      time.Duration
	rep       AppsReport
}

// Apps implements Engine. It is rebuilt at the pace of the problem
// detection: at most every problemsChanged, less often when it takes long.
func (e *engine) Apps(namespace string) AppsReport {
	st, id := e.current()
	if st == nil {
		return AppsReport{SessionID: id, Namespace: namespace}
	}
	pr := e.Problems(namespace) // before the lock: it records the history
	now := time.Now()
	m := &st.apps
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.reports[namespace]
	if ok && now.Sub(r.at) < problemsTTL {
		return r.rep
	}
	rev := st.sess.Cache().Revision()
	age := now.Sub(r.built)
	if !ok || age >= problemsStale || (rev != r.rev && age >= max(problemsChanged, problemsRest*r.took)) {
		r.rep = e.buildApps(st, id, namespace, pr)
		r.built, r.rev, r.took = now, rev, time.Since(now)
	} else {
		r.rep.Apps = slices.Clone(r.rep.Apps) // the caller may hold the last one
	}
	r.at = now
	m.history.Fill(&r.rep.Report, namespace)
	if m.reports == nil {
		m.reports = map[string]appsEntry{}
	}
	m.reports[namespace] = r
	return r.rep
}

// buildApps groups the objects of the cache.
func (e *engine) buildApps(st *state, id uint64, namespace string, pr ProblemReport) AppsReport {
	rep := AppsReport{SessionID: id, Namespace: namespace, Synced: pr.Synced}
	c := st.sess.Cache()
	list := func(k resource.Kind) []runtime.Object {
		if !k.Can("list") || !k.Can("watch") {
			return nil
		}
		objs, cst := c.ListWithStatus(k, namespace)
		switch {
		case cst.Forbidden:
			rep.Unreadable = append(rep.Unreadable, k.Title())
		case !cst.Synced && cst.Err == nil:
			rep.Synced = false
		}
		return objs
	}
	in := apps.Input{
		Pods:         typedList[corev1.Pod](list(st.kind(resource.Pods))),
		ReplicaSets:  typedList[appsv1.ReplicaSet](list(st.kind(resource.ReplicaSets))),
		Deployments:  typedList[appsv1.Deployment](list(st.kind(resource.Deployments))),
		StatefulSets: typedList[appsv1.StatefulSet](list(st.kind(resource.StatefulSets))),
		DaemonSets:   typedList[appsv1.DaemonSet](list(st.kind(resource.DaemonSets))),
		Services:     typedList[corev1.Service](list(st.kind(resource.Services))),
		Ingresses:    typedList[networkingv1.Ingress](list(st.kind(resource.Ingresses))),
		Events:       typedList[corev1.Event](list(st.kind(resource.Events))),
		Problems:     pr.Problems,
	}
	if k, ok := st.sess.Registry().ByID(resource.HTTPRouteKindID); ok {
		for _, o := range list(k) {
			if u, ok := o.(*unstructured.Unstructured); ok {
				in.HTTPRoutes = append(in.HTTPRoutes, u)
			}
		}
	}
	rep.Report = apps.Build(in)
	slices.Sort(rep.Unreadable)
	return rep
}
