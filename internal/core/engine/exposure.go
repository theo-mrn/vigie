package engine

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/cache"
	"github.com/theo-mrn/vigie/internal/core/graph"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// ExposureResult is the engine's exposure evaluation for one resource.
type ExposureResult struct {
	SessionID uint64
	Report    graph.ExposureReport
	Synced    bool
	Err       error
}

// Exposure evaluates how ref (Pod, Deployment or Service) is exposed to
// external traffic and which NetworkPolicies apply to it.
func (e *engine) Exposure(ref resource.Ref) ExposureResult {
	st, id := e.current()
	if st == nil {
		return ExposureResult{SessionID: id, Err: ErrNoSession}
	}
	snap, synced := e.exposureSnapshot(st, ref.Namespace, false)
	return ExposureResult{
		SessionID: id,
		Report:    graph.ComputeExposure(ref, snap),
		Synced:    synced,
	}
}

// exposureSnapshot collects exposure inputs from cache. When peekOnly is true,
// it never starts new informers (used by SecurityOverview).
func (e *engine) exposureSnapshot(st *state, namespace string, peekOnly bool) (graph.ExposureSnapshot, bool) {
	c := st.sess.Cache()
	reg := st.sess.Registry()
	synced := true

	fetch := func(k0 resource.Kind, ns string) []runtime.Object {
		k, ok := reg.ByID(k0.ID())
		if !ok {
			k = st.kind(k0)
		}
		if peekOnly {
			objs, ok := c.PeekList(k, ns)
			if !ok {
				return nil
			}
			return objs
		}
		if !k.Can("list") || !k.Can("watch") {
			return nil
		}
		objs, cst := c.ListWithStatus(k, ns)
		if !cst.Synced && !cst.Forbidden && cst.Err == nil {
			synced = false
		}
		return objs
	}

	fetchCRD := func(id string, ns string) []*unstructured.Unstructured {
		k, ok := reg.ByID(id)
		if !ok || !k.Can("list") || !k.Can("watch") {
			return nil
		}
		var objs []runtime.Object
		if peekOnly {
			var ok bool
			objs, ok = c.PeekList(k, ns)
			if !ok {
				return nil
			}
		} else {
			var cst cache.Status
			objs, cst = c.ListWithStatus(k, ns)
			if !cst.Synced && !cst.Forbidden && cst.Err == nil {
				synced = false
			}
		}
		out := make([]*unstructured.Unstructured, 0, len(objs))
		for _, o := range objs {
			if u, ok := o.(*unstructured.Unstructured); ok {
				out = append(out, u)
			}
		}
		return out
	}

	snap := graph.ExposureSnapshot{
		Pods:            typedList[corev1.Pod](fetch(resource.Pods, namespace)),
		Deployments:     typedList[appsv1.Deployment](fetch(resource.Deployments, namespace)),
		Services:        typedList[corev1.Service](fetch(resource.Services, namespace)),
		Endpoints:       typedList[corev1.Endpoints](fetch(resource.Endpoints, namespace)), //nolint:staticcheck // fallback without EndpointSlices
		Ingresses:       typedList[networkingv1.Ingress](fetch(resource.Ingresses, namespace)),
		NetworkPolicies: typedList[networkingv1.NetworkPolicy](fetch(resource.NetworkPolicies, namespace)),
	}
	if _, ok := reg.ByID(resource.EndpointSlices.ID()); ok {
		snap.EndpointSlices = typedList[discoveryv1.EndpointSlice](fetch(resource.EndpointSlices, namespace))
	}
	// Gateway objects may live in a separate namespace (e.g. infra), so read AllNamespaces.
	snap.Gateways = fetchCRD(resource.GatewayKindID, AllNamespaces)
	snap.HTTPRoutes = fetchCRD(resource.HTTPRouteKindID, AllNamespaces)
	snap.GRPCRoutes = fetchCRD(resource.GRPCRouteKindID, AllNamespaces)
	return snap, synced
}
