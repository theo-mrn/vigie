package engine

import (
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/graph"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// UsedBy returns the resources in the session cache that reference ref.
// Informers for the relevant consumer kinds are started on demand.
func (e *engine) UsedBy(ref resource.Ref) UsedByResult {
	st, _ := e.current()
	if st == nil {
		return UsedByResult{Err: ErrNoSession}
	}
	var snap graph.Snapshot
	synced := true
	forbidden := false
	var firstErr error
	load := func(k resource.Kind, ns string) []runtime.Object {
		objs, cst := st.sess.Cache().ListWithStatus(st.kind(k), ns)
		if cst.Forbidden {
			forbidden = true
			return nil
		}
		if cst.Err != nil {
			if firstErr == nil {
				firstErr = cst.Err
			}
			return nil
		}
		if !cst.Synced {
			synced = false
			return nil
		}
		return objs
	}

	needWorkloads := ref.Kind == resource.Secrets.ID() || ref.Kind == resource.ConfigMaps.ID() ||
		ref.Kind == resource.ServiceAccounts.ID() || ref.Kind == resource.PersistentVolumeClaims.ID()
	if needWorkloads {
		snap.Pods = convertLoose[corev1.Pod](load(resource.Pods, ref.Namespace))
		snap.Deployments = convertLoose[appsv1.Deployment](load(resource.Deployments, ref.Namespace))
		snap.StatefulSets = convertLoose[appsv1.StatefulSet](load(resource.StatefulSets, ref.Namespace))
		snap.DaemonSets = convertLoose[appsv1.DaemonSet](load(resource.DaemonSets, ref.Namespace))
		snap.Jobs = convertLoose[batchv1.Job](load(resource.Jobs, ref.Namespace))
		snap.CronJobs = convertLoose[batchv1.CronJob](load(resource.CronJobs, ref.Namespace))
	}
	if ref.Kind == resource.Secrets.ID() || ref.Kind == resource.Services.ID() {
		snap.Ingresses = convertLoose[networkingv1.Ingress](load(resource.Ingresses, ref.Namespace))
	}
	if ref.Kind == resource.Services.ID() {
		snap.Services = convertLoose[corev1.Service](load(resource.Services, ref.Namespace))
		snap.Pods = convertLoose[corev1.Pod](load(resource.Pods, ref.Namespace))
	}
	if ref.Kind == resource.ServiceAccounts.ID() || ref.Kind == resource.Roles.ID() || ref.Kind == resource.ClusterRoles.ID() {
		rbNS := ref.Namespace
		if ref.Kind == resource.ClusterRoles.ID() {
			rbNS = AllNamespaces
		}
		snap.RoleBindings = convertLoose[rbacv1.RoleBinding](load(resource.RoleBindings, rbNS))
	}
	if ref.Kind == resource.ServiceAccounts.ID() || ref.Kind == resource.ClusterRoles.ID() {
		snap.ClusterRoleBindings = convertLoose[rbacv1.ClusterRoleBinding](load(resource.ClusterRoleBindings, AllNamespaces))
	}
	refs := graph.UsedBy(ref, snap)
	return UsedByResult{
		Synced:     synced,
		Forbidden:  forbidden,
		Err:        firstErr,
		References: refs,
	}
}

func convertLoose[T any, PT interface {
	*T
	runtime.Object
}](objs []runtime.Object) []PT {
	if len(objs) == 0 {
		return nil
	}
	out := make([]PT, 0, len(objs))
	for _, o := range objs {
		if v, err := asTypedObj[T, PT](o); err == nil && v != nil {
			out = append(out, v)
		}
	}
	return out
}
