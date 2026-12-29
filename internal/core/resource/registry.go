package resource

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
)

// builtinGroups are the API groups served by Kubernetes itself. A discovered
// kind outside these groups is a custom resource (or an aggregated API): it is
// marked CRD, cached as unstructured and rendered from its printer columns.
var builtinGroups = map[string]bool{
	"": true, "apps": true, "batch": true, "autoscaling": true, "policy": true,
	"admissionregistration.k8s.io": true, "apiextensions.k8s.io": true, "apiregistration.k8s.io": true,
	"authentication.k8s.io": true, "authorization.k8s.io": true, "certificates.k8s.io": true,
	"coordination.k8s.io": true, "discovery.k8s.io": true, "events.k8s.io": true,
	"flowcontrol.apiserver.k8s.io": true, "internal.apiserver.k8s.io": true, "networking.k8s.io": true,
	"node.k8s.io": true, "rbac.authorization.k8s.io": true, "resource.k8s.io": true,
	"scheduling.k8s.io": true, "storage.k8s.io": true, "storagemigration.k8s.io": true,
}

// duplicateIDs are discovered kinds that serve the same objects as a builtin
// one under another group; they are left out so the palette has a single entry.
var duplicateIDs = map[string]bool{
	"events.events.k8s.io": true, // same objects as core "events"
}

// IsBuiltinGroup reports whether the API group is served by Kubernetes itself.
func IsBuiltinGroup(group string) bool { return builtinGroups[group] }

// DiscoveryRegistry is the Registry fed by the discovery API, merged with
// Builtins(). It starts with the builtins only, so it is usable before the
// first Refresh (offline startup, tests).
type DiscoveryRegistry struct {
	disc discovery.DiscoveryInterface

	mu     sync.RWMutex
	sorted []Kind          // by Title, then ID
	lookup []Kind          // builtins first (in Builtins() order), then the rest sorted
	byID   map[string]Kind // by Kind.ID()
	listed map[string]Kind // kinds that can be listed but not watched, by ID
}

// NewDiscoveryRegistry returns a registry that discovers kinds through disc.
// disc may be nil: the registry then only knows the builtins.
func NewDiscoveryRegistry(disc discovery.DiscoveryInterface) *DiscoveryRegistry {
	r := &DiscoveryRegistry{disc: disc}
	r.set(mergeKinds(nil))
	return r
}

// All returns every known kind, sorted by Title.
func (r *DiscoveryRegistry) All() []Kind {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.sorted)
}

// Lookup resolves an alias, resource name, kind name or ID. Exact IDs win,
// then builtin kinds (their aliases take precedence over discovered short
// names), then discovered kinds.
func (r *DiscoveryRegistry) Lookup(aliasOrName string) (Kind, bool) {
	s := strings.ToLower(strings.TrimSpace(aliasOrName))
	if s == "" {
		return Kind{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if k, ok := r.byID[s]; ok {
		return k, true
	}
	for _, k := range r.lookup {
		if k.Matches(s) {
			return k, true
		}
	}
	return Kind{}, false
}

// ByID returns the kind with this exact ID.
func (r *DiscoveryRegistry) ByID(id string) (Kind, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	k, ok := r.byID[id]
	return k, ok
}

// ListOnly returns a kind the API server lists but cannot watch, by exact ID:
// "pods.metrics.k8s.io". Such kinds cannot be served from an informer cache,
// so no other method returns them; plugins read them directly from the API.
func (r *DiscoveryRegistry) ListOnly(id string) (Kind, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	k, ok := r.listed[id]
	return k, ok
}

// Refresh re-runs discovery. Partial failures (a broken aggregated API) are
// tolerated: the groups that answered are used and the failure is logged.
// On a complete failure the previous content is kept and an error returned.
func (r *DiscoveryRegistry) Refresh(ctx context.Context) error {
	if r.disc == nil {
		return nil
	}
	d := discovery.ToDiscoveryInterfaceWithContext(r.disc)
	if c, ok := r.disc.(discovery.CachedDiscoveryInterface); ok {
		discovery.ToCachedDiscoveryInterfaceWithContext(c).InvalidateWithContext(ctx)
	}
	lists, err := discovery.ServerPreferredResourcesWithContext(ctx, d)
	if err != nil {
		if !discovery.IsGroupDiscoveryFailedError(err) || len(lists) == 0 {
			return fmt.Errorf("discover API resources: %w", err)
		}
		slog.Warn("partial API discovery: some groups are unavailable", "err", err)
	}
	r.set(mergeKinds(lists))
	listed := listOnlyKinds(lists)
	r.mu.Lock()
	r.listed = listed
	r.mu.Unlock()
	return nil
}

func (r *DiscoveryRegistry) set(kinds []Kind) {
	byID := make(map[string]Kind, len(kinds))
	for _, k := range kinds {
		byID[k.ID()] = k
	}
	sorted := slices.Clone(kinds)
	sort.SliceStable(sorted, func(i, j int) bool {
		ti, tj := sorted[i].Title(), sorted[j].Title()
		if ti != tj {
			return ti < tj
		}
		return sorted[i].ID() < sorted[j].ID()
	})
	lookup := make([]Kind, 0, len(kinds))
	for _, b := range Builtins() {
		if k, ok := byID[b.ID()]; ok {
			lookup = append(lookup, k)
		}
	}
	for _, k := range sorted {
		if !isBuiltinID(k.ID()) {
			lookup = append(lookup, k)
		}
	}
	r.mu.Lock()
	r.sorted, r.lookup, r.byID = sorted, lookup, byID
	r.mu.Unlock()
}

func isBuiltinID(id string) bool {
	for _, b := range Builtins() {
		if b.ID() == id {
			return true
		}
	}
	return false
}

// mergeKinds merges discovery results into the builtins. Builtin IDs,
// versions (typed informers depend on them) and aliases win; discovery adds
// its verbs, scope and short names. Subresources and kinds that cannot be
// listed and watched (everything is served from an informer cache) are skipped.
func mergeKinds(lists []*metav1.APIResourceList) []Kind {
	out := map[string]Kind{}
	var order []string
	for _, b := range Builtins() {
		b.Aliases = slices.Clone(b.Aliases)
		b.Verbs = slices.Clone(b.Verbs)
		out[b.ID()] = b
		order = append(order, b.ID())
	}
	for _, list := range lists {
		if list == nil {
			continue
		}
		gv, err := schema.ParseGroupVersion(list.GroupVersion)
		if err != nil {
			continue
		}
		for i := range list.APIResources {
			k, ok := kindFromDiscovery(gv, &list.APIResources[i])
			if !ok {
				continue
			}
			id := k.ID()
			if duplicateIDs[id] {
				continue
			}
			if b, isBuiltin := out[id]; isBuiltin && isBuiltinID(id) {
				b.Verbs = k.Verbs
				b.Namespaced = k.Namespaced
				b.Aliases = mergeAliases(b.Aliases, k.Aliases)
				out[id] = b
				continue
			}
			if _, seen := out[id]; !seen {
				order = append(order, id)
			}
			out[id] = k
		}
	}
	kinds := make([]Kind, 0, len(order))
	for _, id := range order {
		kinds = append(kinds, out[id])
	}
	return kinds
}

// listOnlyKinds are the discovered kinds with the verb list but not watch.
func listOnlyKinds(lists []*metav1.APIResourceList) map[string]Kind {
	out := map[string]Kind{}
	for _, list := range lists {
		if list == nil {
			continue
		}
		gv, err := schema.ParseGroupVersion(list.GroupVersion)
		if err != nil {
			continue
		}
		for i := range list.APIResources {
			k, ok := toKind(gv, &list.APIResources[i])
			if ok && slices.Contains(k.Verbs, "list") && !slices.Contains(k.Verbs, "watch") {
				out[k.ID()] = k
			}
		}
	}
	return out
}

func kindFromDiscovery(gv schema.GroupVersion, ar *metav1.APIResource) (Kind, bool) {
	k, ok := toKind(gv, ar)
	if !ok || !slices.Contains(k.Verbs, "list") || !slices.Contains(k.Verbs, "watch") {
		return Kind{}, false
	}
	return k, true
}

func toKind(gv schema.GroupVersion, ar *metav1.APIResource) (Kind, bool) {
	if strings.Contains(ar.Name, "/") || ar.Kind == "" {
		return Kind{}, false // subresource (pods/log, deployments/scale…)
	}
	verbs := []string(ar.Verbs)
	if ar.Group != "" {
		gv.Group = ar.Group
	}
	if ar.Version != "" {
		gv.Version = ar.Version
	}
	singular := ar.SingularName
	if singular == "" {
		singular = lower(ar.Kind)
	}
	return Kind{
		GVR:        gv.WithResource(ar.Name),
		GVK:        gv.WithKind(ar.Kind),
		Namespaced: ar.Namespaced,
		Aliases:    slices.Clone(ar.ShortNames),
		Verbs:      slices.Clone(verbs),
		Singular:   singular,
		CRD:        !builtinGroups[gv.Group],
	}, true
}

func mergeAliases(a, b []string) []string {
	out := slices.Clone(a)
	for _, s := range b {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}
