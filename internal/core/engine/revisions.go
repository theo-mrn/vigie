package engine

import (
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Revisions returns the rollout revision history of a Deployment,
// StatefulSet, or DaemonSet from the session cache. Informers for
// ReplicaSets or ControllerRevisions are started on demand.
func (e *engine) Revisions(ref resource.Ref) RevisionHistory {
	st, _ := e.current()
	if st == nil {
		return RevisionHistory{Err: ErrNoSession}
	}
	_, obj, err := e.object(st, ref)
	if err != nil {
		return RevisionHistory{Err: err}
	}
	switch ref.Kind {
	case resource.Deployments.ID():
		d, err := asTypedObj[appsv1.Deployment](obj)
		if err != nil {
			return RevisionHistory{Err: err}
		}
		objs, cst := st.sess.Cache().ListWithStatus(st.kind(resource.ReplicaSets), ref.Namespace)
		if cst.Forbidden || cst.Err != nil || !cst.Synced {
			return RevisionHistory{Synced: cst.Synced, Forbidden: cst.Forbidden, Err: cst.Err}
		}
		rss, err := convertObjs[appsv1.ReplicaSet](objs)
		if err != nil {
			return RevisionHistory{Synced: true, Err: err}
		}
		return RevisionHistory{Synced: true, Items: render.DeploymentRevisions(d, rss)}
	case resource.StatefulSets.ID():
		s, err := asTypedObj[appsv1.StatefulSet](obj)
		if err != nil {
			return RevisionHistory{Err: err}
		}
		return controllerRevisionHistory(st, ref.Namespace, s.UID, s.Status.CurrentRevision)
	case resource.DaemonSets.ID():
		ds, err := asTypedObj[appsv1.DaemonSet](obj)
		if err != nil {
			return RevisionHistory{Err: err}
		}
		return controllerRevisionHistory(st, ref.Namespace, ds.UID, "")
	default:
		return RevisionHistory{Synced: true, Err: fmt.Errorf("revisions: unsupported kind %q", ref.Kind)}
	}
}

func controllerRevisionHistory(st *state, ns string, ownerUID types.UID, currentRevName string) RevisionHistory {
	objs, cst := st.sess.Cache().ListWithStatus(resource.ControllerRevisions, ns)
	if cst.Forbidden || cst.Err != nil || !cst.Synced {
		return RevisionHistory{Synced: cst.Synced, Forbidden: cst.Forbidden, Err: cst.Err}
	}
	crs, err := convertObjs[appsv1.ControllerRevision](objs)
	if err != nil {
		return RevisionHistory{Synced: true, Err: err}
	}
	return RevisionHistory{Synced: true, Items: render.ControllerRevisions(ownerUID, currentRevName, crs)}
}

func asTypedObj[T any, PT interface {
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
	default:
		return nil, fmt.Errorf("unexpected object type %T", obj)
	}
}

func convertObjs[T any, PT interface {
	*T
	runtime.Object
}](objs []runtime.Object) ([]PT, error) {
	out := make([]PT, 0, len(objs))
	for _, o := range objs {
		item, err := asTypedObj[T, PT](o)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}
