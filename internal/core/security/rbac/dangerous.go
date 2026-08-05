package rbac

import (
	"strconv"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

// Dangerous-permission rule IDs. They are stable.
const (
	RuleWildcard           = "VIG-RBAC-001"
	RuleEscalate           = "VIG-RBAC-002"
	RuleBind               = "VIG-RBAC-003"
	RuleImpersonate        = "VIG-RBAC-004"
	RuleExec               = "VIG-RBAC-005"
	RuleCreateWorkloads    = "VIG-RBAC-006"
	RuleReadSecrets        = "VIG-RBAC-007" //nolint:gosec // rule ID, not a credential
	RuleNodesProxy         = "VIG-RBAC-008"
	RuleTokenCreate        = "VIG-RBAC-009" //nolint:gosec // rule ID, not a credential
	RuleRBACWrite          = "VIG-RBAC-010"
	RuleAdmissionWrite     = "VIG-RBAC-011"
	RulePersistentVolumes  = "VIG-RBAC-012"
	RuleCSRApproval        = "VIG-RBAC-013"
	RuleMissingRole        = "VIG-RBAC-014"
	RuleAnonymousOrAllAuth = "VIG-RBAC-015"
)

const (
	groupCore        = ""
	groupRBAC        = rbacv1.GroupName
	groupApps        = "apps"
	groupBatch       = "batch"
	groupAdmission   = "admissionregistration.k8s.io"
	groupCerts       = "certificates.k8s.io"
	groupAuthn       = "authentication.k8s.io"
	maxSubjectsShown = 5
)

// perm is one (group, resources, verbs) triple a check looks for.
type perm struct {
	group     string
	resources []string
	verbs     []string
}

// dangerCheck is a dangerous-permission rule.
type dangerCheck struct {
	id, title string
	// cluster is the severity of a ClusterRoleBinding grant; namespaced of a
	// RoleBinding grant.
	cluster, namespaced security.Severity
	// clusterOnly checks only cluster-scoped resources: RoleBindings cannot grant them.
	clusterOnly bool
	perms       []perm
	what        string // "every verb on every resource"
	fix         string // remediation; "%role" is replaced by the role label
}

var dangerChecks = []dangerCheck{
	{
		id: RuleEscalate, title: "Can escalate RBAC privileges (escalate)",
		cluster: security.SeverityCritical, namespaced: security.SeverityHigh,
		perms: []perm{{groupRBAC, []string{"roles", "clusterroles"}, []string{"escalate"}}},
		what:  "escalate on roles: can grant itself any permission",
		fix:   "Remove the escalate verb (and wildcard verbs) on roles/clusterroles from %role; only RBAC administrators need it.",
	},
	{
		id: RuleBind, title: "Can bind any role (bind)",
		cluster: security.SeverityCritical, namespaced: security.SeverityHigh,
		perms: []perm{{groupRBAC, []string{"roles", "clusterroles"}, []string{"bind"}}},
		what:  "bind on roles: can bind any role, cluster-admin included, to any subject",
		fix:   "Remove the bind verb from %role, or restrict it with resourceNames to the roles this subject may hand out.",
	},
	{
		id: RuleImpersonate, title: "Can impersonate users, groups or service accounts",
		cluster: security.SeverityCritical, namespaced: security.SeverityHigh,
		perms: []perm{
			{groupCore, []string{"users", "groups", "serviceaccounts"}, []string{"impersonate"}},
			{groupAuthn, []string{"uids", "userextras"}, []string{"impersonate"}},
		},
		what: "impersonate: can act as any other identity (system:masters included)",
		fix:  "Remove impersonate from %role, or restrict it with resourceNames to specific identities.",
	},
	{
		id: RuleExec, title: "Can exec or attach into pods",
		cluster: security.SeverityCritical, namespaced: security.SeverityHigh,
		perms: []perm{
			{groupCore, []string{"pods/exec", "pods/attach"}, []string{"create", "get"}},
			{groupCore, []string{"pods/ephemeralcontainers"}, []string{"update", "patch"}},
		},
		what: "exec/attach (or debug containers) in pods: runs commands with the pods' identities and secrets",
		fix:  "Remove pods/exec, pods/attach and pods/ephemeralcontainers from %role; grant them temporarily to humans only.",
	},
	{
		id: RuleCreateWorkloads, title: "Can create workloads",
		cluster: security.SeverityHigh, namespaced: security.SeverityMedium,
		perms: []perm{
			{groupCore, []string{"pods", "replicationcontrollers"}, []string{"create"}},
			{groupApps, []string{"deployments", "daemonsets", "statefulsets", "replicasets"}, []string{"create"}},
			{groupBatch, []string{"jobs", "cronjobs"}, []string{"create"}},
		},
		what: "create pods or workloads: can run any image as any ServiceAccount of the scope and mount its secrets",
		fix:  "Limit workload creation to deployment pipelines, scope it to one namespace, and enforce Pod Security admission there.",
	},
	{
		id: RuleReadSecrets, title: "Can read secrets",
		cluster: security.SeverityHigh, namespaced: security.SeverityMedium,
		perms: []perm{{groupCore, []string{"secrets"}, []string{"get", "list", "watch"}}},
		what:  "get/list/watch secrets: reads credentials and ServiceAccount tokens",
		fix:   "Remove secrets from %role, or restrict it to get with resourceNames on the secrets the workload needs.",
	},
	{
		id: RuleNodesProxy, title: "Can proxy to kubelets (nodes/proxy)",
		cluster: security.SeverityCritical, clusterOnly: true,
		perms: []perm{{groupCore, []string{"nodes/proxy"}, []string{"get", "create", "update", "patch", "delete"}}},
		what:  "nodes/proxy: direct kubelet API access, i.e. exec in any pod of any node, bypassing audit",
		fix:   "Remove nodes/proxy from %role; monitoring agents need nodes/metrics or nodes/stats instead.",
	},
	{
		id: RuleTokenCreate, title: "Can mint service account tokens",
		cluster: security.SeverityHigh, namespaced: security.SeverityMedium,
		perms: []perm{{groupCore, []string{"serviceaccounts/token"}, []string{"create"}}},
		what:  "create serviceaccounts/token: obtains a token for any ServiceAccount in scope",
		fix:   "Remove serviceaccounts/token from %role, or restrict it with resourceNames.",
	},
	{
		id: RuleRBACWrite, title: "Can modify RBAC roles or bindings",
		cluster: security.SeverityHigh, namespaced: security.SeverityMedium,
		perms: []perm{{groupRBAC, []string{"roles", "rolebindings", "clusterroles", "clusterrolebindings"},
			[]string{"create", "update", "patch"}}},
		what: "write access to roles or bindings: can redistribute every permission it holds",
		fix:  "Reserve RBAC write access to administrators and GitOps controllers; remove it from %role.",
	},
	{
		id: RuleAdmissionWrite, title: "Can modify admission webhooks or policies",
		cluster: security.SeverityHigh, clusterOnly: true,
		perms: []perm{{groupAdmission, []string{
			"mutatingwebhookconfigurations", "validatingwebhookconfigurations",
			"validatingadmissionpolicies", "validatingadmissionpolicybindings",
			"mutatingadmissionpolicies", "mutatingadmissionpolicybindings",
		}, []string{"create", "update", "patch", "delete"}}},
		what: "write access to admission configuration: can disable policies or inject code into every new pod",
		fix:  "Remove admissionregistration.k8s.io write access from %role; only cluster administrators need it.",
	},
	{
		id: RulePersistentVolumes, title: "Can create PersistentVolumes",
		cluster: security.SeverityHigh, clusterOnly: true,
		perms: []perm{{groupCore, []string{"persistentvolumes"}, []string{"create"}}},
		what:  "create persistentvolumes: a hostPath PV gives pods access to any node directory",
		fix:   "Remove persistentvolumes create from %role; use dynamic provisioning through StorageClasses.",
	},
	{
		id: RuleCSRApproval, title: "Can approve certificate signing requests",
		cluster: security.SeverityHigh, clusterOnly: true,
		perms: []perm{{groupCerts, []string{"certificatesigningrequests/approval"}, []string{"update", "patch"}}},
		what:  "approve CSRs: with approve on signers, can issue client certificates for any identity (system:masters included)",
		fix:   "Remove certificatesigningrequests/approval and signers approve from %role; leave approval to the controller manager.",
	},
}

// builtinClusterRoles are always present in a cluster; they back a binding
// when the snapshot lacks them (ClusterRoles not listable…).
var builtinClusterRoles = map[string][]rbacv1.PolicyRule{
	"cluster-admin": {
		{Verbs: []string{"*"}, APIGroups: []string{"*"}, Resources: []string{"*"}},
		{Verbs: []string{"*"}, NonResourceURLs: []string{"*"}},
	},
}

func (a *Analyzer) computeFindings(opts Options) {
	a.grantFindings = make([][]int, len(a.grants))
	for i := range a.grants {
		g := &a.grants[i]
		if g.Bootstrap && !opts.IncludeBootstrap {
			continue
		}
		for _, f := range grantFindings(g) {
			idx := len(a.findings)
			a.findings = append(a.findings, f)
			a.grantFindings[i] = append(a.grantFindings[i], idx)
			a.byBinding[refKey(g.Binding)] = append(a.byBinding[refKey(g.Binding)], idx)
			a.byRole[refKey(g.Role)] = append(a.byRole[refKey(g.Role)], idx)
		}
	}
}

func grantFindings(g *Grant) []security.Finding {
	if g.MissingRole {
		return []security.Finding{newFinding(g, RuleMissingRole, "Binding references a missing role", security.SeverityLow,
			refLabel(g.Binding)+" references "+refLabel(g.Role)+", which does not exist: whoever creates it later grants "+
				"its rules to "+subjectList(g.Subjects)+".",
			"Delete the binding if it is obsolete:\nkubectl delete "+bindingResource(g.Binding)+" "+g.Binding.Name+nsFlag(g.Binding))}
	}
	if len(g.Rules) == 0 {
		return nil
	}
	out := permissionFindings(g)
	if f, ok := anonymousFinding(g, len(out) > 0); ok {
		out = append(out, f)
	}
	return out
}

// permissionFindings runs the dangerous-permission checks on one grant.
func permissionFindings(g *Grant) []security.Finding {
	for i := range g.Rules {
		if isFullWildcard(&g.Rules[i]) {
			sev := security.SeverityHigh
			if g.ClusterWide() {
				sev = security.SeverityCritical
			}
			// Every other check is implied: report this one only.
			return []security.Finding{newFinding(g, RuleWildcard, "Full admin rights (* on *)", sev,
				grantSentence(g)+"every verb on every resource"+scopeSuffix(g)+".", wildcardFix(g))}
		}
	}
	var out []security.Finding
	for _, c := range dangerChecks {
		if c.clusterOnly && !g.ClusterWide() {
			continue
		}
		granted, restricted, names := false, true, []string(nil)
		for _, p := range c.perms {
			ok, r, n := coverage(g.Rules, p.group, p.resources, p.verbs)
			if ok {
				granted = true
				restricted = restricted && r
				names = append(names, n...)
			}
		}
		if !granted {
			continue
		}
		sev := c.namespaced
		if g.ClusterWide() {
			sev = c.cluster
		}
		what := c.what
		if restricted {
			sev = max(sev-1, security.SeverityInfo)
			what += " (limited to " + strings.Join(names, ", ") + ")"
		}
		out = append(out, newFinding(g, c.id, c.title, sev, grantSentence(g)+what+scopeSuffix(g)+".",
			strings.ReplaceAll(c.fix, "%role", refLabel(g.Role))))
	}
	return out
}

// anonymousFinding flags grants to catch-all identities: Critical for
// anonymous requests; for every authenticated identity (or every
// ServiceAccount) Medium, High when the grant is itself dangerous.
func anonymousFinding(g *Grant, dangerous bool) (security.Finding, bool) {
	broad := security.SeverityMedium
	if dangerous {
		broad = security.SeverityHigh
	}
	sev, who := security.SeverityInfo, ""
	for _, s := range g.Subjects {
		switch {
		case (s.Kind == rbacv1.GroupKind && s.Name == GroupUnauthenticated) ||
			(s.Kind == rbacv1.UserKind && s.Name == UserAnonymous):
			sev, who = security.SeverityCritical, "anonymous requests"
		case s.Kind == rbacv1.GroupKind && (s.Name == GroupAuthenticated || s.Name == GroupServiceAccounts):
			if sev < broad {
				sev, who = broad, s.Description()
			}
		}
	}
	if who == "" {
		return security.Finding{}, false
	}
	return newFinding(g, RuleAnonymousOrAllAuth, "Permissions granted to anonymous or all authenticated users", sev,
		refLabel(g.Binding)+" grants "+refLabel(g.Role)+" to "+who+scopeSuffix(g)+".",
		"Bind the role to the specific users, groups or ServiceAccounts that need it instead of a catch-all group."), true
}

func newFinding(g *Grant, id, title string, sev security.Severity, detail, fix string) security.Finding {
	return security.Finding{
		RuleID: id, Severity: sev, Target: g.Binding, Title: title, Detail: detail, Fix: fix, Source: security.SourceRBAC,
	}
}

func grantSentence(g *Grant) string {
	return refLabel(g.Binding) + " gives " + subjectList(g.Subjects) + " (via " + refLabel(g.Role) + ") "
}

func scopeSuffix(g *Grant) string {
	if g.ClusterWide() {
		return ", cluster-wide"
	}
	return ", in namespace " + g.Namespace
}

func subjectList(ss []Subject) string {
	if len(ss) == 0 {
		return "no subject"
	}
	var parts []string
	for i, s := range ss {
		if i == maxSubjectsShown {
			parts = append(parts, "and "+strconv.Itoa(len(ss)-maxSubjectsShown)+" more")
			break
		}
		p := s.String()
		if d := s.Description(); d != "" {
			p += " (" + d + ")"
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, ", ")
}

func bindingResource(r resource.Ref) string {
	if r.Kind == resource.ClusterRoleBindings.ID() {
		return "clusterrolebinding"
	}
	return "rolebinding"
}

func nsFlag(r resource.Ref) string {
	if r.Namespace == "" {
		return ""
	}
	return " -n " + r.Namespace
}

// wildcardFix proposes a namespaced RoleBinding to the "edit" ClusterRole.
func wildcardFix(g *Grant) string {
	ns := g.Namespace
	var subj Subject
	if len(g.Subjects) > 0 {
		subj = g.Subjects[0]
	}
	if ns == "" {
		ns = subj.Namespace
	}
	if ns == "" {
		ns = "<namespace>"
	}
	var b strings.Builder
	b.WriteString("# Replace " + refLabel(g.Binding) + " with a namespaced binding to a narrower role, e.g.:\n")
	b.WriteString("apiVersion: rbac.authorization.k8s.io/v1\nkind: RoleBinding\nmetadata:\n")
	b.WriteString("  name: " + g.Binding.Name + "-edit\n  namespace: " + ns + "\nsubjects:\n")
	if subj.Name != "" {
		b.WriteString("  - kind: " + subj.Kind + "\n    name: " + subj.Name + "\n")
		if subj.Kind == rbacv1.ServiceAccountKind {
			b.WriteString("    namespace: " + subj.Namespace + "\n")
		} else {
			b.WriteString("    apiGroup: rbac.authorization.k8s.io\n")
		}
	}
	b.WriteString("roleRef:\n  apiGroup: rbac.authorization.k8s.io\n  kind: ClusterRole\n  name: edit")
	return b.String()
}

// Findings returns every dangerous-permission finding, sorted.
func (a *Analyzer) Findings() []security.Finding {
	out := append([]security.Finding(nil), a.findings...)
	security.SortFindings(out)
	return out
}

// AllFindings returns the findings whose target is in namespace (RoleBinding
// findings), or every finding when namespace is "". It implements
// security.FindingLister.
func (a *Analyzer) AllFindings(namespace string) []security.Finding {
	if namespace == "" {
		return a.Findings()
	}
	var out []security.Finding
	for _, f := range a.findings {
		if f.Target.Namespace == namespace {
			out = append(out, f)
		}
	}
	security.SortFindings(out)
	return out
}

// FindingsFor returns the findings of every binding applying to subject,
// directly or through its groups (see Can for extraGroups). The findings
// target the bindings.
func (a *Analyzer) FindingsFor(subject Subject, extraGroups ...string) []security.Finding {
	id := newIdentity(subject, extraGroups)
	var out []security.Finding
	for i := range a.grants {
		if len(a.grantFindings[i]) == 0 {
			continue
		}
		if _, ok := id.match(&a.grants[i]); !ok {
			continue
		}
		for _, idx := range a.grantFindings[i] {
			out = append(out, a.findings[idx])
		}
	}
	security.SortFindings(out)
	return out
}

// FindingsForRef returns the findings relevant to an object: a
// ServiceAccount (through FindingsFor), a RoleBinding or ClusterRoleBinding
// (its own findings), or a Role or ClusterRole (findings of the bindings
// granting it).
func (a *Analyzer) FindingsForRef(ref resource.Ref) []security.Finding {
	var idxs []int
	switch ref.Kind {
	case resource.ServiceAccounts.ID():
		return a.FindingsFor(ServiceAccount(ref.Namespace, ref.Name))
	case resource.RoleBindings.ID(), resource.ClusterRoleBindings.ID():
		idxs = a.byBinding[refKey(ref)]
	case resource.Roles.ID(), resource.ClusterRoles.ID():
		idxs = a.byRole[refKey(ref)]
	default:
		return nil
	}
	out := make([]security.Finding, 0, len(idxs))
	for _, i := range idxs {
		out = append(out, a.findings[i])
	}
	security.SortFindings(out)
	return out
}
