package engine

import (
	"context"
	"fmt"
	"slices"

	authv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/cache"
	"github.com/theo-mrn/vigie/internal/core/graph"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/core/security/posture"
	"github.com/theo-mrn/vigie/internal/core/security/rbac"
	"github.com/theo-mrn/vigie/internal/core/security/toxic"
)

// Findings returns the security findings of one object: posture rules
// (cached by UID and resourceVersion), the RBAC analysis (ServiceAccounts,
// bindings, roles) and image reports. The first call on an RBAC kind starts
// the RBAC informers; their findings appear once synced.
func (e *engine) Findings(ref resource.Ref) []security.Finding {
	st, _ := e.current()
	if st == nil {
		return nil
	}
	ss := e.sec(st)
	if isRBACFindingKind(ref.Kind) {
		ss.ensureRBAC()
	}
	ss.ensurePolicies()
	var out []security.Finding
	if k, obj, err := e.object(st, ref); err == nil {
		if posture.IsWorkloadKind(k) {
			ss.ensureOperator()
		}
		if ent, changed := ss.entry(k, obj); ent != nil {
			out = append(out, ent.posture...)
			if changed {
				ss.flushTouched(false)
			}
		}
		ref = security.TargetOf(k, obj)
	}
	out = append(out, ss.providers.Findings(ref)...)
	security.SortFindings(out)
	return out
}

// overviewKinds are the kinds whose objects the overview evaluates, parents
// before children.
var overviewKinds = []resource.Kind{
	resource.Namespaces, resource.CronJobs, resource.Deployments, resource.StatefulSets, resource.DaemonSets,
	resource.ReplicaSets, resource.Jobs, resource.Pods, resource.Services, resource.Ingresses,
}

// overviewClusterKinds are cluster-scoped kinds evaluated when viewing all
// namespaces (skipped when not discovered or unreadable on older clusters).
var overviewClusterKinds = []resource.Kind{
	resource.ValidatingWebhookConfigurations,
	resource.MutatingWebhookConfigurations,
	resource.ValidatingAdmissionPolicies,
	resource.ValidatingAdmissionPolicyBindings,
}

// overviewDeps are the kinds volatile posture rules look up while
// evaluating the overview's objects.
var overviewDeps = []resource.Kind{resource.NetworkPolicies, resource.ServiceAccounts}

// overviewItem is one evaluated object of the overview.
type overviewItem struct {
	m   metav1.Object
	ent *secEntry
}

// SecurityOverview returns every finding of a namespace (AllNamespaces =
// whole cluster), from cache: posture findings of pods, workloads,
// services, ingresses and namespaces, RBAC findings and image findings.
// Pod (and ReplicaSet, Job) findings already reported on their controlling
// workload are reported on the controller only; standalone pods keep
// theirs. Per-object results are cached by (UID, resourceVersion), so a
// warm overview costs a few map lookups per object. Synced is false while
// the informers or the RBAC analysis are loading.
func (e *engine) SecurityOverview(namespace string) SecurityReport {
	st, id := e.current()
	rep := SecurityReport{SessionID: id, Namespace: namespace}
	if st == nil {
		return rep
	}
	ss := e.sec(st)
	ss.ensureRBAC()
	operator := ss.ensureOperator()
	policiesSynced := ss.ensurePolicies()
	rep.Synced = true
	c := st.sess.Cache()

	var items []overviewItem
	byUID := map[types.UID]int{}
	for _, k0 := range overviewKinds {
		k := st.kind(k0)
		var objs []runtime.Object
		var cst cache.Status
		if k.ID() == resource.Namespaces.ID() && namespace != AllNamespaces {
			cst = c.Status(k, "")
			if obj, err := c.Get(k, "", namespace); err == nil {
				objs = []runtime.Object{obj}
			}
		} else {
			objs, cst = c.ListWithStatus(k, namespace)
		}
		if !cst.Synced && !cst.Forbidden {
			rep.Synced = false
		}
		ents := ss.entriesFor(k, objs)
		for i, o := range objs {
			m, err := meta.Accessor(o)
			if err != nil || ents[i] == nil {
				continue
			}
			byUID[m.GetUID()] = len(items)
			items = append(items, overviewItem{m: m, ent: ents[i]})
		}
	}
	if namespace == AllNamespaces {
		for _, k0 := range overviewClusterKinds {
			k, ok := st.sess.Registry().ByID(k0.ID())
			if !ok || !k.Can("list") || !k.Can("watch") {
				continue
			}
			objs, cst := c.ListWithStatus(k, AllNamespaces)
			if !cst.Synced && !cst.Forbidden {
				rep.Synced = false
			}
			ents := ss.entriesFor(k, objs)
			for i, o := range objs {
				m, err := meta.Accessor(o)
				if err != nil || ents[i] == nil {
					continue
				}
				byUID[m.GetUID()] = len(items)
				items = append(items, overviewItem{m: m, ent: ents[i]})
			}
		}
	}
	for _, k := range ss.extraOverviewKinds(st, namespace) {
		ns := namespace
		if !k.Namespaced {
			ns = AllNamespaces
		}
		objs, cst := c.ListWithStatus(k, ns)
		if !cst.Synced && !cst.Forbidden {
			rep.Synced = false
		}
		ents := ss.entriesFor(k, objs)
		for i, o := range objs {
			m, err := meta.Accessor(o)
			if err != nil || ents[i] == nil {
				continue
			}
			byUID[m.GetUID()] = len(items)
			items = append(items, overviewItem{m: m, ent: ents[i]})
		}
	}
	ss.flushTouched(true)
	// Volatile rules read these kinds (no NetworkPolicy, default
	// ServiceAccount…): until they are synced, those findings are unknown.
	for _, k0 := range overviewDeps {
		if _, cst := c.ListWithStatus(st.kind(k0), namespace); !cst.Synced && !cst.Forbidden {
			rep.Synced = false
		}
	}

	for _, id := range exposureRouteKinds {
		k, ok := st.sess.Registry().ByID(id)
		if !ok || !k.Can("list") || !k.Can("watch") {
			continue
		}
		if cst := c.Status(k, AllNamespaces); !cst.Synced && !cst.Forbidden && cst.Err == nil {
			rep.Synced = false
		}
	}

	if a := ss.rbacProv.Analyzer(); a != nil {
		if podObjs, ok := c.PeekList(st.kind(resource.Pods), AllNamespaces); ok {
			ss.pathProv.Update(a, typedList[corev1.Pod](podObjs))
		}
	}

	provided := ss.providers.AllFindings(namespace)
	n := len(provided)
	for i := range items {
		n += len(items[i].ent.posture)
	}
	out := make([]security.Finding, 0, n)
	ancestorRules := map[types.UID]map[string]bool{}
	for i := range items {
		it := &items[i]
		if len(it.ent.posture) == 0 {
			continue
		}
		rules := ss.ancestorRules(it, items, byUID, ancestorRules)
		for _, f := range it.ent.posture {
			if !rules[f.RuleID] {
				out = append(out, f)
			}
		}
	}

	if ss.rbacProv.Analyzer() == nil && !ss.rbacState().forbidden {
		rep.Synced = false
	}
	if operator && !ss.opSync.Load() {
		rep.Synced = false
	}
	if !policiesSynced {
		rep.Synced = false
	}
	out = append(out, provided...)
	out = append(out, ss.detectToxicCombinations(namespace, out)...)
	// CompareFindings is a total order on what is displayed: an unstable
	// sort is enough and much cheaper than SortFindings on 50k findings.
	slices.SortFunc(out, security.CompareFindings)
	rep.Findings = out
	rep.Summary = security.Summarize(out)
	return rep
}

// ancestorRules returns the rule IDs reported on the controllers above an
// object (its controller, the controller's controller…), memoized by UID.
func (ss *secState) ancestorRules(it *overviewItem, items []overviewItem, byUID map[types.UID]int,
	memo map[types.UID]map[string]bool) map[string]bool {
	or := controllerOf(it.m)
	if or == nil {
		return nil
	}
	parent, ok := byUID[or.UID]
	if !ok {
		return nil
	}
	if r, ok := memo[or.UID]; ok {
		return r
	}
	rules := map[string]bool{}
	seen := map[types.UID]bool{it.m.GetUID(): true}
	for cur := parent; ; {
		p := &items[cur]
		if seen[p.m.GetUID()] {
			break // ownership cycle
		}
		seen[p.m.GetUID()] = true
		for _, f := range p.ent.posture {
			rules[f.RuleID] = true
		}
		next := controllerOf(p.m)
		if next == nil {
			break
		}
		n, ok := byUID[next.UID]
		if !ok {
			break
		}
		cur = n
	}
	memo[or.UID] = rules
	return rules
}

// extraOverviewKinds returns registry kinds matched by custom CEL rules that
// are not already covered by overviewKinds or overviewClusterKinds.
func (ss *secState) extraOverviewKinds(st *state, namespace string) []resource.Kind {
	var hasCustom bool
	for _, r := range ss.rules.All() {
		if string(r.Source()) == security.SourceCustom {
			hasCustom = true
			break
		}
	}
	if !hasCustom {
		return nil
	}
	covered := make(map[string]bool, len(overviewKinds)+len(overviewClusterKinds))
	for _, k := range overviewKinds {
		covered[k.ID()] = true
	}
	for _, k := range overviewClusterKinds {
		covered[k.ID()] = true
	}
	var out []resource.Kind
	for _, k := range st.sess.Registry().All() {
		if covered[k.ID()] || !k.Can("list") || !k.Can("watch") {
			continue
		}
		if !k.Namespaced && namespace != AllNamespaces {
			continue
		}
		for _, r := range ss.rules.For(k) {
			if string(r.Source()) == security.SourceCustom {
				out = append(out, k)
				break
			}
		}
	}
	return out
}

// exposureRouteKinds are the Gateway API kinds leading traffic to Services.
// The overview starts them when the cluster serves them: an exposure through
// a gateway nobody has looked at yet must still count.
var exposureRouteKinds = []string{resource.GatewayKindID, resource.HTTPRouteKindID, resource.GRPCRouteKindID}

// detectToxicCombinations flags the workloads that are externally exposed and
// also carry a critical CVE, a privileged/host-escape finding, or a dangerous
// ServiceAccount. Pods are grouped under their StatefulSet, DaemonSet or Job;
// the pods of a Deployment are covered by the Deployment itself.
func (ss *secState) detectToxicCombinations(namespace string, current []security.Finding) []security.Finding {
	snap, _ := ss.e.exposureSnapshot(ss.st, namespace, true)
	if len(snap.Pods) == 0 && len(snap.Deployments) == 0 {
		return nil
	}
	key := func(r resource.Ref) string { return r.Kind + "\x00" + r.Namespace + "\x00" + r.Name }
	byTarget := map[string][]security.Finding{}
	for _, f := range current {
		k := key(f.Target)
		byTarget[k] = append(byTarget[k], f)
	}
	add := func(inputs []toxic.Input, ref, exposed resource.Ref, findings []security.Finding, sa string) []toxic.Input {
		if sa == "" {
			sa = "default"
		}
		return append(inputs, toxic.Input{
			Ref:      ref,
			Exposure: func() graph.ExposureReport { return graph.ComputeExposure(exposed, snap) },
			Findings: findings,
			SAFindings: ss.providers.Findings(resource.Ref{
				Kind: resource.ServiceAccounts.ID(), Namespace: ref.Namespace, Name: sa,
			}),
		})
	}
	var inputs []toxic.Input
	for _, d := range snap.Deployments {
		ref := resource.Ref{Kind: resource.Deployments.ID(), Namespace: d.Namespace, Name: d.Name, UID: d.UID}
		inputs = add(inputs, ref, ref, byTarget[key(ref)], d.Spec.Template.Spec.ServiceAccountName)
	}
	seen := map[string]bool{}
	for _, p := range snap.Pods {
		pod := resource.Ref{Kind: resource.Pods.ID(), Namespace: p.Namespace, Name: p.Name, UID: p.UID}
		ref, findings := pod, byTarget[key(pod)]
		if o := controllerOf(&p.ObjectMeta); o != nil {
			kindID, ok := podOwnerKinds[o.Kind]
			if !ok {
				continue // a ReplicaSet: covered by its Deployment
			}
			ref = resource.Ref{Kind: kindID, Namespace: p.Namespace, Name: o.Name, UID: o.UID}
			if seen[key(ref)] {
				continue
			}
			seen[key(ref)] = true
			findings = append(slices.Clone(byTarget[key(ref)]), findings...)
		}
		inputs = add(inputs, ref, pod, findings, p.Spec.ServiceAccountName)
	}
	return toxic.Detect(inputs)
}

// podOwnerKinds maps the controllers whose pods toxic detection groups.
var podOwnerKinds = map[string]string{
	"StatefulSet": resource.StatefulSets.ID(),
	"DaemonSet":   resource.DaemonSets.ID(),
	"Job":         resource.Jobs.ID(),
}

// entriesFor returns the up-to-date cached state of objs (same order; nil for
// objects without metadata), computing the missing ones synchronously.
func (ss *secState) entriesFor(k resource.Kind, objs []runtime.Object) []*secEntry {
	out := make([]*secEntry, len(objs))
	epoch, gen := ss.epoch.Load(), ss.rules.Generation()
	var missing []int
	ss.mu.Lock()
	for i, o := range objs {
		m, err := meta.Accessor(o)
		if err != nil {
			continue
		}
		if ent := ss.entries[m.GetUID()]; m.GetUID() != "" && ss.fresh(ent, m.GetResourceVersion(), epoch, gen) {
			out[i] = ent
			continue
		}
		missing = append(missing, i)
	}
	ss.mu.Unlock()
	for _, i := range missing {
		out[i], _ = ss.entry(k, objs[i])
	}
	return out
}

// MyPermissions returns what the current user may do in a namespace, from a
// SelfSubjectRulesReview (network). AllNamespaces means the session's
// default namespace: the review is always namespaced (cluster-wide rules
// are included in its answer).
func (e *engine) MyPermissions(ctx context.Context, namespace string) (rbac.Matrix, error) {
	st, _ := e.current()
	if st == nil {
		return rbac.Matrix{}, ErrNoSession
	}
	if namespace == AllNamespaces {
		namespace = st.sess.Namespace
	}
	review := &authv1.SelfSubjectRulesReview{Spec: authv1.SelfSubjectRulesReviewSpec{Namespace: namespace}}
	res, err := st.sess.Clientset().AuthorizationV1().SelfSubjectRulesReviews().Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		return rbac.Matrix{}, fmt.Errorf("self subject rules review in %s: %w", namespace, err)
	}
	return rbac.FromSubjectRulesReview(res.Status), nil
}

// WhoCan answers "who can <verb> <resource> in <namespace>?" from the cached
// RBAC objects. It returns ErrRBACNotSynced while they are loading and an
// error wrapping ErrRBACForbidden when they cannot be read.
func (e *engine) WhoCan(req rbac.Request) ([]rbac.SubjectAccess, error) {
	st, _ := e.current()
	if st == nil {
		return nil, ErrNoSession
	}
	a, err := e.sec(st).analyzer()
	if err != nil {
		return nil, fmt.Errorf("who can %s: %w", req, err)
	}
	out, err := a.WhoCan(req)
	if err != nil {
		return nil, fmt.Errorf("who can: %w", err)
	}
	return out, nil
}

// SubjectPermissions lists everything a ServiceAccount, User or Group may
// do, from the cached RBAC objects (same errors as WhoCan).
func (e *engine) SubjectPermissions(s rbac.Subject) (rbac.Permissions, error) {
	st, _ := e.current()
	if st == nil {
		return rbac.Permissions{}, ErrNoSession
	}
	a, err := e.sec(st).analyzer()
	if err != nil {
		return rbac.Permissions{}, fmt.Errorf("permissions of %s: %w", s, err)
	}
	return a.Permissions(s), nil
}
