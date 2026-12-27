package rbac

import (
	"cmp"
	"slices"
	"strings"
	"sync/atomic"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

// Attack-path rule IDs. They are stable.
const (
	RulePathWorkloadEscalate = "VIG-PATH-001"
	RulePathSecretTokenTheft = "VIG-PATH-002" //nolint:gosec // rule ID, not a credential
	RulePathExecPivot        = "VIG-PATH-003"
	RulePathRBACEscalate     = "VIG-PATH-004"
	RulePathImpersonate      = "VIG-PATH-005"
)

// PathProviderID is the ID of the RBAC attack-path findings provider.
const PathProviderID = "rbac-paths"

const (
	tierNone = iota
	tierHigh
	tierAdmin
)

// AttackPath represents a concrete multi-hop privilege escalation chain.
type AttackPath struct {
	RuleID     string
	Severity   security.Severity
	Title      string
	Source     Subject
	Target     Subject
	TargetRole resource.Ref
	Binding    resource.Ref
	Hops       []string
	Pods       []resource.Ref
	Detail     string
	Fix        string
}

// privTarget captures the highest privilege grant held by a subject.
type privTarget struct {
	subject   Subject
	tier      int
	fullAdmin bool
	role      resource.Ref
	binding   resource.Ref
}

// AttackPaths detects multi-hop privilege escalation paths over the analyzer's
// resolved grants, optionally enriched with running Pods so chains show
// `Pod -> ServiceAccount -> ... -> Admin`.
func (a *Analyzer) AttackPaths(pods []*corev1.Pod) []AttackPath {
	if a == nil || len(a.grants) == 0 {
		return nil
	}

	// 1. Rank privilege tiers for every subject appearing in eligible grants.
	tiers := map[string]privTarget{}
	updateTier := func(s Subject, tier int, fullAdmin bool, g *Grant) {
		if tier == tierNone {
			return
		}
		k := s.String()
		cur, exists := tiers[k]
		if !exists || tier > cur.tier || (tier == cur.tier && g.Role.String() < cur.role.String()) {
			tiers[k] = privTarget{subject: s, tier: tier, fullAdmin: fullAdmin || cur.fullAdmin, role: g.Role, binding: g.Binding}
		} else if fullAdmin {
			cur.fullAdmin = true
			tiers[k] = cur
		}
	}
	for i := range a.grants {
		g := &a.grants[i]
		if g.MissingRole || len(g.Rules) == 0 {
			continue
		}
		if g.Bootstrap && !a.includeBootstrap {
			continue
		}
		t, fullAdmin := grantTier(g)
		if t == tierNone {
			continue
		}
		for _, s := range g.Subjects {
			updateTier(s.normalize(), t, fullAdmin, g)
		}
	}

	privSAsByNS := map[string][]privTarget{}
	var privSAsAll []privTarget
	for _, pt := range tiers {
		if pt.subject.Kind != rbacv1.ServiceAccountKind {
			continue
		}
		privSAsAll = append(privSAsAll, pt)
		if pt.subject.Namespace != "" {
			privSAsByNS[pt.subject.Namespace] = append(privSAsByNS[pt.subject.Namespace], pt)
		}
	}
	sortPriv := func(x, y privTarget) int {
		return cmp.Or(cmp.Compare(y.tier, x.tier), strings.Compare(x.subject.String(), y.subject.String()))
	}
	slices.SortFunc(privSAsAll, sortPriv)
	for ns := range privSAsByNS {
		slices.SortFunc(privSAsByNS[ns], sortPriv)
	}

	// 2. Index active Pods by ServiceAccount (namespace/name).
	podsBySA := map[string][]resource.Ref{}
	for _, p := range pods {
		if p == nil || p.DeletionTimestamp != nil || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		saName := p.Spec.ServiceAccountName
		if saName == "" {
			saName = "default"
		}
		key := p.Namespace + "/" + saName
		podsBySA[key] = append(podsBySA[key], resource.Ref{Kind: resource.Pods.ID(), Namespace: p.Namespace, Name: p.Name, UID: p.UID})
	}
	for k := range podsBySA {
		slices.SortFunc(podsBySA[k], func(x, y resource.Ref) int { return strings.Compare(x.String(), y.String()) })
	}

	// 3. Detect multi-hop chains; deduplicate by (source, ruleID), keeping best target tier then shortest hop label.
	type pathKey struct{ src, rule string }
	best := map[pathKey]AttackPath{}
	bestTier := map[pathKey]int{}
	record := func(p AttackPath, tgtTier int) {
		pk := pathKey{src: p.Source.String(), rule: p.RuleID}
		if curTier, ok := bestTier[pk]; !ok || tgtTier > curTier || (tgtTier == curTier && p.Detail < best[pk].Detail) {
			best[pk] = p
			bestTier[pk] = tgtTier
		}
	}

	pickTarget := func(g *Grant, src Subject, srcTier int, requirePod bool) (privTarget, []resource.Ref, bool) {
		cands := privSAsAll
		if !g.ClusterWide() {
			cands = privSAsByNS[g.Namespace]
		}
		var fallback privTarget
		hasFallback := false
		for _, cand := range cands {
			if cand.tier < tierHigh || cand.tier <= srcTier || cand.subject == src {
				continue
			}
			tgtPods := podsBySA[cand.subject.Namespace+"/"+cand.subject.Name]
			if len(tgtPods) > 0 {
				return cand, tgtPods, true
			}
			if !hasFallback && !requirePod {
				fallback = cand
				hasFallback = true
			}
		}
		if hasFallback {
			return fallback, nil, true
		}
		return privTarget{}, nil, false
	}

	scopeLabel := func(g *Grant) string {
		if g.ClusterWide() {
			return "cluster-wide"
		}
		return "ns: " + g.Namespace
	}

	buildHops := func(src Subject, srcPods []resource.Ref, edge string, middle []string, end ...string) []string {
		hops := make([]string, 0, len(middle)+len(end)+3)
		if len(srcPods) > 0 {
			hops = append(hops, "Pod "+srcPods[0].Namespace+"/"+srcPods[0].Name)
		}
		hops = append(hops, src.String(), edge)
		hops = append(hops, middle...)
		hops = append(hops, end...)
		return hops
	}

	for i := range a.grants {
		g := &a.grants[i]
		if g.MissingRole || len(g.Rules) == 0 {
			continue
		}
		if g.Bootstrap && !a.includeBootstrap {
			continue
		}
		canWorkload := canCreateOrModifyWorkloads(g.Rules)
		canSecrets := canStealSecretsOrTokens(g.Rules)
		canExec := canExecPods(g.Rules)
		canEscalate := canEscalateRBAC(g)
		canImpersonate := canImpersonateAny(g.Rules)
		if !canWorkload && !canSecrets && !canExec && !canEscalate && !canImpersonate {
			continue
		}
		for _, rawSrc := range g.Subjects {
			src := rawSrc.normalize()
			srcInfo := tiers[src.String()]
			if srcInfo.fullAdmin {
				continue // already full cluster admin (reported by VIG-RBAC-001)
			}
			srcTier := srcInfo.tier
			var srcPods []resource.Ref
			if src.Kind == rbacv1.ServiceAccountKind {
				srcPods = podsBySA[src.Namespace+"/"+src.Name]
			}

			if canWorkload {
				if tgt, _, ok := pickTarget(g, src, srcTier, false); ok {
					hops := buildHops(src, srcPods, "create/patch workloads ("+scopeLabel(g)+")", nil, tgt.subject.String(), refLabel(tgt.role))
					record(AttackPath{
						RuleID:     RulePathWorkloadEscalate,
						Severity:   security.SeverityCritical,
						Title:      "RBAC attack path: workload write to privileged ServiceAccount",
						Source:     src,
						Target:     tgt.subject,
						TargetRole: tgt.role,
						Binding:    g.Binding,
						Hops:       hops,
						Pods:       slices.Clone(srcPods),
						Detail:     strings.Join(hops, " → ") + " (via " + g.Via() + ")",
						Fix:        "Remove create/update/patch on pods and workloads from " + refLabel(g.Role) + ", or move privileged ServiceAccount " + tgt.subject.String() + " to a dedicated namespace.",
					}, tgt.tier)
				}
			}

			if canSecrets {
				if tgt, _, ok := pickTarget(g, src, srcTier, false); ok {
					hops := buildHops(src, srcPods, "read secrets / mint SA token ("+scopeLabel(g)+")", nil, tgt.subject.String(), refLabel(tgt.role))
					record(AttackPath{
						RuleID:     RulePathSecretTokenTheft,
						Severity:   security.SeverityCritical,
						Title:      "RBAC attack path: secret or token access to privileged ServiceAccount",
						Source:     src,
						Target:     tgt.subject,
						TargetRole: tgt.role,
						Binding:    g.Binding,
						Hops:       hops,
						Pods:       slices.Clone(srcPods),
						Detail:     strings.Join(hops, " → ") + " (via " + g.Via() + ")",
						Fix:        "Restrict secrets/token permissions on " + refLabel(g.Role) + " with resourceNames, or isolate privileged ServiceAccount " + tgt.subject.String() + " in its own namespace.",
					}, tgt.tier)
				}
			}

			if canExec {
				// Prefer a privileged SA that actually has running pods; fall back to any privileged SA in scope.
				if tgt, tgtPods, ok := pickTarget(g, src, srcTier, len(pods) > 0); ok {
					var middle []string
					allPods := slices.Clone(srcPods)
					if len(tgtPods) > 0 {
						middle = []string{"Pod " + tgtPods[0].Namespace + "/" + tgtPods[0].Name}
						allPods = append(allPods, tgtPods[0])
					}
					hops := buildHops(src, srcPods, "pods/exec ("+scopeLabel(g)+")", middle, tgt.subject.String(), refLabel(tgt.role))
					record(AttackPath{
						RuleID:     RulePathExecPivot,
						Severity:   security.SeverityCritical,
						Title:      "RBAC attack path: pod exec pivot to privileged ServiceAccount",
						Source:     src,
						Target:     tgt.subject,
						TargetRole: tgt.role,
						Binding:    g.Binding,
						Hops:       hops,
						Pods:       allPods,
						Detail:     strings.Join(hops, " → ") + " (via " + g.Via() + ")",
						Fix:        "Remove pods/exec, pods/attach and pods/ephemeralcontainers from " + refLabel(g.Role) + " or isolate pods using " + tgt.subject.String() + ".",
					}, tgt.tier)
				}
			}

			if canEscalate {
				adminRef := resource.Ref{Kind: resource.ClusterRoles.ID(), Name: "cluster-admin"}
				hops := buildHops(src, srcPods, "escalate/bind RBAC ("+scopeLabel(g)+")", nil, refLabel(adminRef))
				record(AttackPath{
					RuleID:     RulePathRBACEscalate,
					Severity:   security.SeverityCritical,
					Title:      "RBAC attack path: RBAC escalation to cluster-admin",
					Source:     src,
					Target:     Group("system:masters"),
					TargetRole: adminRef,
					Binding:    g.Binding,
					Hops:       hops,
					Pods:       slices.Clone(srcPods),
					Detail:     strings.Join(hops, " → ") + " (via " + g.Via() + ")",
					Fix:        "Remove escalate/bind/RBAC write verbs from " + refLabel(g.Role) + " or strictly limit them with resourceNames.",
				}, tierAdmin)
			}

			if canImpersonate {
				adminRef := resource.Ref{Kind: resource.ClusterRoles.ID(), Name: "cluster-admin"}
				hops := buildHops(src, srcPods, "impersonate identities ("+scopeLabel(g)+")", nil, "Group system:masters", refLabel(adminRef))
				record(AttackPath{
					RuleID:     RulePathImpersonate,
					Severity:   security.SeverityCritical,
					Title:      "RBAC attack path: impersonation to cluster-admin",
					Source:     src,
					Target:     Group("system:masters"),
					TargetRole: adminRef,
					Binding:    g.Binding,
					Hops:       hops,
					Pods:       slices.Clone(srcPods),
					Detail:     strings.Join(hops, " → ") + " (via " + g.Via() + ")",
					Fix:        "Remove impersonate from " + refLabel(g.Role) + " or restrict it with resourceNames to non-privileged accounts.",
				}, tierAdmin)
			}
		}
	}

	out := make([]AttackPath, 0, len(best))
	for _, p := range best {
		out = append(out, p)
	}
	slices.SortFunc(out, func(x, y AttackPath) int {
		return cmp.Or(
			cmp.Compare(y.Severity, x.Severity),
			strings.Compare(x.RuleID, y.RuleID),
			strings.Compare(x.Source.String(), y.Source.String()),
		)
	})
	return out
}

// AttackPathFindings converts detected attack paths into security.Finding entries.
func (a *Analyzer) AttackPathFindings(pods []*corev1.Pod) []security.Finding {
	paths := a.AttackPaths(pods)
	if len(paths) == 0 {
		return nil
	}
	out := make([]security.Finding, len(paths))
	for i := range paths {
		out[i] = paths[i].finding()
	}
	return out
}

func (p *AttackPath) finding() security.Finding {
	target := p.Binding
	if ref, ok := p.Source.Ref(); ok {
		target = ref
	}
	return security.Finding{
		RuleID:   p.RuleID,
		Severity: p.Severity,
		Target:   target,
		Title:    p.Title,
		Detail:   p.Detail,
		Fix:      p.Fix,
		Source:   security.SourceRBACPath,
	}
}

func grantTier(g *Grant) (tier int, fullAdmin bool) {
	if g.Role.Kind == resource.ClusterRoles.ID() && g.Role.Name == "cluster-admin" && g.ClusterWide() {
		return tierAdmin, true
	}
	for i := range g.Rules {
		if isFullWildcard(&g.Rules[i]) {
			if g.ClusterWide() {
				return tierAdmin, true
			}
			return tierHigh, false
		}
	}
	if g.ClusterWide() {
		for _, p := range []perm{
			{groupRBAC, []string{"roles", "clusterroles"}, []string{"escalate", "bind"}},
			{groupCore, []string{"users", "groups", "serviceaccounts"}, []string{"impersonate"}},
			{groupCore, []string{"nodes/proxy"}, []string{"get", "create", "update", "patch", "delete"}},
		} {
			if ok, restricted, _ := coverage(g.Rules, p.group, p.resources, p.verbs); ok && !restricted {
				return tierAdmin, false
			}
		}
		for _, p := range []perm{
			{groupCore, []string{"secrets"}, []string{"get", "list", "watch"}},
			{groupCore, []string{"serviceaccounts/token"}, []string{"create"}},
			{groupCore, []string{"pods/exec", "pods/attach"}, []string{"create", "get"}},
			{groupCore, []string{"pods"}, []string{"create"}},
			{groupApps, []string{"deployments", "daemonsets", "statefulsets"}, []string{"create", "update", "patch"}},
			{groupRBAC, []string{"roles", "rolebindings", "clusterroles", "clusterrolebindings"}, []string{"create", "update", "patch"}},
		} {
			if ok, restricted, _ := coverage(g.Rules, p.group, p.resources, p.verbs); ok && !restricted {
				return tierHigh, false
			}
		}
	}
	return tierNone, false
}

func canCreateOrModifyWorkloads(rules []rbacv1.PolicyRule) bool {
	for _, p := range []perm{
		{groupCore, []string{"pods", "replicationcontrollers"}, []string{"create", "update", "patch"}},
		{groupApps, []string{"deployments", "daemonsets", "statefulsets", "replicasets"}, []string{"create", "update", "patch"}},
		{groupBatch, []string{"jobs", "cronjobs"}, []string{"create", "update", "patch"}},
	} {
		if ok, restricted, _ := coverage(rules, p.group, p.resources, p.verbs); ok && !restricted {
			return true
		}
	}
	return false
}

func canStealSecretsOrTokens(rules []rbacv1.PolicyRule) bool {
	for _, p := range []perm{
		{groupCore, []string{"secrets"}, []string{"get", "list", "watch"}},
		{groupCore, []string{"serviceaccounts/token"}, []string{"create"}},
	} {
		if ok, restricted, _ := coverage(rules, p.group, p.resources, p.verbs); ok && !restricted {
			return true
		}
	}
	return false
}

func canExecPods(rules []rbacv1.PolicyRule) bool {
	for _, p := range []perm{
		{groupCore, []string{"pods/exec", "pods/attach"}, []string{"create", "get"}},
		{groupCore, []string{"pods/ephemeralcontainers"}, []string{"update", "patch"}},
	} {
		if ok, restricted, _ := coverage(rules, p.group, p.resources, p.verbs); ok && !restricted {
			return true
		}
	}
	return false
}

func canEscalateRBAC(g *Grant) bool {
	if ok, restricted, _ := coverage(g.Rules, groupRBAC, []string{"roles", "clusterroles"}, []string{"escalate", "bind"}); ok && !restricted {
		return true
	}
	if ok, restricted, _ := coverage(g.Rules, groupRBAC, []string{"clusterrolebindings", "rolebindings"}, []string{"create", "update", "patch"}); ok && !restricted {
		if bOK, bRestr, _ := coverage(g.Rules, groupRBAC, []string{"roles", "clusterroles"}, []string{"bind"}); bOK && !bRestr {
			return true
		}
	}
	return false
}

func canImpersonateAny(rules []rbacv1.PolicyRule) bool {
	for _, p := range []perm{
		{groupCore, []string{"users", "groups", "serviceaccounts"}, []string{"impersonate"}},
		{groupAuthn, []string{"uids", "userextras"}, []string{"impersonate"}},
	} {
		if ok, restricted, _ := coverage(rules, p.group, p.resources, p.verbs); ok && !restricted {
			return true
		}
	}
	return false
}

// --- PathProvider -------------------------------------------------------------

type pathSnapshot struct {
	findings []security.Finding
	byRef    map[string][]int
}

// PathProvider exposes multi-hop RBAC attack-path findings as a
// security.Provider without modifying rbac.Provider's isolated VIG-RBAC-* output.
type PathProvider struct {
	current atomic.Pointer[pathSnapshot]
}

var (
	_ security.Provider      = (*PathProvider)(nil)
	_ security.FindingLister = (*PathProvider)(nil)
)

// NewPathProvider builds a PathProvider initialized from a and pods.
func NewPathProvider(a *Analyzer, pods []*corev1.Pod) *PathProvider {
	p := &PathProvider{}
	p.Update(a, pods)
	return p
}

// Update recomputes the attack-path findings served by p.
func (p *PathProvider) Update(a *Analyzer, pods []*corev1.Pod) {
	if a == nil {
		p.current.Store(nil)
		return
	}
	paths := a.AttackPaths(pods)
	if len(paths) == 0 {
		p.current.Store(&pathSnapshot{})
		return
	}
	snap := &pathSnapshot{
		findings: make([]security.Finding, len(paths)),
		byRef:    map[string][]int{},
	}
	add := func(ref resource.Ref, idx int) {
		k := refKey(ref)
		if !slices.Contains(snap.byRef[k], idx) {
			snap.byRef[k] = append(snap.byRef[k], idx)
		}
	}
	for i := range paths {
		f := paths[i].finding()
		snap.findings[i] = f
		add(f.Target, i)
		add(paths[i].Binding, i)
		for _, podRef := range paths[i].Pods {
			add(podRef, i)
		}
	}
	p.current.Store(snap)
}

// ID implements security.Provider.
func (p *PathProvider) ID() string { return PathProviderID }

// Source implements security.Provider.
func (p *PathProvider) Source() contrib.Source { return contrib.Builtin }

// Findings implements security.Provider.
func (p *PathProvider) Findings(ref resource.Ref) []security.Finding {
	snap := p.current.Load()
	if snap == nil || len(snap.byRef) == 0 {
		return nil
	}
	idxs := snap.byRef[refKey(ref)]
	if len(idxs) == 0 {
		return nil
	}
	out := make([]security.Finding, len(idxs))
	for i, idx := range idxs {
		out[i] = snap.findings[idx]
	}
	security.SortFindings(out)
	return out
}

// AllFindings implements security.FindingLister.
func (p *PathProvider) AllFindings(namespace string) []security.Finding {
	snap := p.current.Load()
	if snap == nil || len(snap.findings) == 0 {
		return nil
	}
	if namespace == "" {
		out := append([]security.Finding(nil), snap.findings...)
		security.SortFindings(out)
		return out
	}
	var out []security.Finding
	for _, f := range snap.findings {
		if f.Target.Namespace == namespace {
			out = append(out, f)
		}
	}
	security.SortFindings(out)
	return out
}
