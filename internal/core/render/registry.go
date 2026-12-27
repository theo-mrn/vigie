package render

import (
	"sync"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// registry is the default Registry: a map from kind ID to renderer, with a
// fallback for kinds that have no dedicated renderer.
type registry struct {
	mu        sync.RWMutex
	byKind    map[string]Renderer
	dedicated map[string]bool
	fallback  func(k resource.Kind) Renderer
}

// NewRegistry returns a Registry pre-filled with the built-in renderers.
// Kinds without a renderer (CRDs not registered yet, rare built-ins) get the
// generic NAME/AGE renderer, which also handles unstructured objects. CRD
// renderers built with NewCRDRenderer are added with Register under the
// kind ID ("certificates.cert-manager.io").
func NewRegistry() Registry {
	r := &registry{
		byKind:    map[string]Renderer{},
		dedicated: map[string]bool{},
		fallback:  func(resource.Kind) Renderer { return genericRenderer{} },
	}
	registerBuiltins(r)
	return r
}

// For implements Registry.
func (r *registry) For(k resource.Kind) Renderer {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if rr, ok := r.byKind[k.ID()]; ok {
		return rr
	}
	return r.fallback(k)
}

// Register implements Registry. A nil renderer removes the registration.
func (r *registry) Register(kindID string, rr Renderer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rr == nil {
		delete(r.byKind, kindID)
		return
	}
	r.byKind[kindID] = rr
}

// HasDedicated implements Registry.
func (r *registry) HasDedicated(kindID string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.dedicated[kindID]
}

// registerBuiltins registers the renderer of every well-known kind.
func registerBuiltins(r *registry) {
	for id, rr := range builtinRenderers() {
		r.byKind[id] = rr
		r.dedicated[id] = true
	}
}

// builtinRenderers maps the kind IDs of resource.Builtins to their renderer.
func builtinRenderers() map[string]Renderer {
	return map[string]Renderer{
		resource.Pods.ID():                              podRenderer{},
		resource.Deployments.ID():                       deploymentRenderer{},
		resource.StatefulSets.ID():                      statefulSetRenderer{},
		resource.DaemonSets.ID():                        daemonSetRenderer{},
		resource.ReplicaSets.ID():                       replicaSetRenderer{},
		resource.Jobs.ID():                              jobRenderer{},
		resource.CronJobs.ID():                          cronJobRenderer{},
		resource.HorizontalPodAutoscalers.ID():          hpaRenderer{},
		resource.PodDisruptionBudgets.ID():              pdbRenderer{},
		resource.VPAKindID:                              vpaRenderer{},
		resource.Services.ID():                          serviceRenderer{},
		resource.Ingresses.ID():                         ingressRenderer{},
		resource.Endpoints.ID():                         endpointsRenderer{},
		resource.EndpointSlices.ID():                    endpointSliceRenderer{},
		resource.GatewayKindID:                          gatewayRenderer{},
		resource.HTTPRouteKindID:                        httpRouteRenderer{},
		resource.GRPCRouteKindID:                        grpcRouteRenderer{},
		resource.NetworkPolicies.ID():                   networkPolicyRenderer{},
		resource.ConfigMaps.ID():                        configMapRenderer{},
		resource.Secrets.ID():                           secretRenderer{},
		resource.PersistentVolumeClaims.ID():            pvcRenderer{},
		resource.PersistentVolumes.ID():                 pvRenderer{},
		resource.StorageClasses.ID():                    storageClassRenderer{},
		resource.Nodes.ID():                             nodeRenderer{},
		resource.Namespaces.ID():                        namespaceRenderer{},
		resource.Events.ID():                            eventRenderer{},
		"events.events.k8s.io":                          eventRenderer{},
		resource.ServiceAccounts.ID():                   serviceAccountRenderer{},
		resource.Roles.ID():                             roleRenderer{},
		resource.RoleBindings.ID():                      bindingRenderer{},
		resource.ClusterRoles.ID():                      roleRenderer{cluster: true},
		resource.ClusterRoleBindings.ID():               bindingRenderer{cluster: true},
		resource.ValidatingWebhookConfigurations.ID():   validatingWebhookRenderer{},
		resource.MutatingWebhookConfigurations.ID():     mutatingWebhookRenderer{},
		resource.ValidatingAdmissionPolicies.ID():       validatingAdmissionPolicyRenderer{},
		resource.ValidatingAdmissionPolicyBindings.ID(): validatingAdmissionPolicyBindingRenderer{},
		resource.CRDs.ID():                              crdListRenderer{},
	}
}
