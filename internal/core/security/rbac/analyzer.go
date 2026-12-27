package rbac

import (
	"slices"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

// BootstrapAnnotation marks the default bindings maintained by the API
// server (value "true").
const BootstrapAnnotation = "rbac.authorization.kubernetes.io/autoupdate"

// Options configures an Analyzer. The zero value is valid.
type Options struct {
	// IncludeBootstrap also reports dangerous permissions held through the
	// API server's default bindings (BootstrapAnnotation), e.g. the
	// controllers' own rights. They are left out by default as noise; they
	// are always taken into account by WhoCan and Permissions.
	IncludeBootstrap bool
}

// Grant is one binding resolved to its role: the subjects it lists receive
// the role's rules within its scope. Rules is shared and must not be modified.
type Grant struct {
	// Binding is the RoleBinding or ClusterRoleBinding.
	Binding resource.Ref
	// Role is the Role or ClusterRole referenced by the binding.
	Role resource.Ref
	// Namespace is the scope: the RoleBinding's namespace, "" for a
	// ClusterRoleBinding (cluster-wide and every namespace).
	Namespace string
	// Subjects are the subjects listed in the binding (ServiceAccount
	// namespaces defaulted to the binding's namespace).
	Subjects []Subject
	// Rules are the role's rules, aggregation resolved.
	Rules []rbacv1.PolicyRule
	// Bootstrap is true for the API server's default bindings.
	Bootstrap bool
	// MissingRole is true when the referenced role does not exist: the
	// binding grants nothing until someone creates it.
	MissingRole bool
}

// ClusterWide reports whether the grant comes from a ClusterRoleBinding.
func (g *Grant) ClusterWide() bool { return g.Namespace == "" }

// Via renders the grant's provenance: "ClusterRoleBinding deployer-admin → ClusterRole cluster-admin".
func (g *Grant) Via() string {
	return refLabel(g.Binding) + " → " + refLabel(g.Role)
}

// Analyzer answers RBAC questions over a Snapshot. It is immutable once
// built, hence safe for concurrent use; rebuild it when RBAC objects change.
type Analyzer struct {
	grants           []Grant
	findings         []security.Finding
	grantFindings    [][]int          // grant index → finding indices
	byBinding        map[string][]int // binding ref key → finding indices
	byRole           map[string][]int // role ref key → finding indices
	includeBootstrap bool
}

// NewAnalyzer resolves every binding of snap to its role and computes the
// dangerous-permission findings.
func NewAnalyzer(snap Snapshot, opts Options) *Analyzer {
	a := &Analyzer{byBinding: map[string][]int{}, byRole: map[string][]int{}, includeBootstrap: opts.IncludeBootstrap}
	clusterRules := resolveClusterRoles(snap.ClusterRoles)
	clusterRole := func(name string) ([]rbacv1.PolicyRule, bool) {
		if rules, ok := clusterRules[name]; ok {
			return rules, true
		}
		rules, ok := builtinClusterRoles[name]
		return rules, ok
	}
	roles := map[string]*rbacv1.Role{}
	for _, r := range snap.Roles {
		if r != nil {
			roles[r.Namespace+"/"+r.Name] = r
		}
	}
	for _, b := range snap.ClusterRoleBindings {
		if b == nil {
			continue
		}
		g := Grant{
			Binding:   resource.Ref{Kind: resource.ClusterRoleBindings.ID(), Name: b.Name, UID: b.UID},
			Role:      resource.Ref{Kind: resource.ClusterRoles.ID(), Name: b.RoleRef.Name},
			Bootstrap: b.Annotations[BootstrapAnnotation] == "true",
			Subjects:  subjectsFrom(b.Subjects, ""),
		}
		if b.RoleRef.Kind == "ClusterRole" {
			rules, ok := clusterRole(b.RoleRef.Name)
			g.Rules, g.MissingRole = rules, !ok
		} else {
			g.MissingRole = true
		}
		a.grants = append(a.grants, g)
	}
	for _, b := range snap.RoleBindings {
		if b == nil {
			continue
		}
		g := Grant{
			Binding:   resource.Ref{Kind: resource.RoleBindings.ID(), Namespace: b.Namespace, Name: b.Name, UID: b.UID},
			Namespace: b.Namespace,
			Bootstrap: b.Annotations[BootstrapAnnotation] == "true",
			Subjects:  subjectsFrom(b.Subjects, b.Namespace),
		}
		switch b.RoleRef.Kind {
		case "ClusterRole":
			g.Role = resource.Ref{Kind: resource.ClusterRoles.ID(), Name: b.RoleRef.Name}
			rules, ok := clusterRole(b.RoleRef.Name)
			g.Rules, g.MissingRole = rules, !ok
		default:
			g.Role = resource.Ref{Kind: resource.Roles.ID(), Namespace: b.Namespace, Name: b.RoleRef.Name}
			if r, ok := roles[b.Namespace+"/"+b.RoleRef.Name]; ok {
				g.Role.UID = r.UID
				g.Rules = r.Rules
			} else {
				g.MissingRole = true
			}
		}
		a.grants = append(a.grants, g)
	}
	slices.SortFunc(a.grants, func(x, y Grant) int { return strings.Compare(x.Binding.String(), y.Binding.String()) })
	a.computeFindings(opts)
	return a
}

// Grants returns every resolved binding, sorted by binding. The slice is
// shared and must not be modified.
func (a *Analyzer) Grants() []Grant { return a.grants }

func subjectsFrom(subjects []rbacv1.Subject, ns string) []Subject {
	out := make([]Subject, 0, len(subjects))
	for _, s := range subjects {
		out = append(out, subjectFrom(s, ns))
	}
	return out
}

// resolveClusterRoles returns the effective rules of every ClusterRole: its
// own rules or, when it has an aggregationRule and no rules yet (the
// aggregation controller has not filled them in), the union of the rules of
// the ClusterRoles its selectors match, transitively.
func resolveClusterRoles(crs []*rbacv1.ClusterRole) map[string][]rbacv1.PolicyRule {
	byName := make(map[string]*rbacv1.ClusterRole, len(crs))
	names := make([]string, 0, len(crs))
	for _, cr := range crs {
		if cr != nil {
			byName[cr.Name] = cr
			names = append(names, cr.Name)
		}
	}
	slices.Sort(names)
	out := make(map[string][]rbacv1.PolicyRule, len(byName))
	var resolve func(name string, visiting map[string]bool) []rbacv1.PolicyRule
	resolve = func(name string, visiting map[string]bool) []rbacv1.PolicyRule {
		if rules, ok := out[name]; ok {
			return rules
		}
		cr := byName[name]
		if cr.AggregationRule == nil || len(cr.Rules) > 0 || visiting[name] {
			return cr.Rules
		}
		visiting[name] = true
		defer delete(visiting, name)
		var rules []rbacv1.PolicyRule
		seen := map[string]bool{}
		for _, sel := range cr.AggregationRule.ClusterRoleSelectors {
			selector, err := metav1.LabelSelectorAsSelector(&sel)
			if err != nil || selector.Empty() {
				continue // the aggregation controller ignores invalid or empty selectors too
			}
			for _, other := range names {
				if other == name || !selector.Matches(labels.Set(byName[other].Labels)) {
					continue
				}
				for _, r := range resolve(other, visiting) {
					if k := ruleKey(&r); !seen[k] {
						seen[k] = true
						rules = append(rules, r)
					}
				}
			}
		}
		return rules
	}
	for _, n := range names {
		out[n] = resolve(n, map[string]bool{})
	}
	return out
}

func ruleKey(r *rbacv1.PolicyRule) string {
	return strings.Join(r.Verbs, ",") + "|" + strings.Join(r.APIGroups, ",") + "|" + strings.Join(r.Resources, ",") +
		"|" + strings.Join(r.ResourceNames, ",") + "|" + strings.Join(r.NonResourceURLs, ",")
}

// identity is a normalized subject with the groups it implicitly belongs to.
type identity struct {
	subject Subject
	groups  map[string]bool
}

// newIdentity builds the identity of s. ServiceAccounts are members of
// system:serviceaccounts, system:serviceaccounts:<ns> and
// system:authenticated; users of system:authenticated (system:anonymous of
// system:unauthenticated); extraGroups are added for users and SAs.
func newIdentity(s Subject, extraGroups []string) identity {
	s = s.normalize()
	id := identity{subject: s, groups: map[string]bool{}}
	switch s.Kind {
	case rbacv1.ServiceAccountKind:
		id.groups[GroupServiceAccounts] = true
		id.groups[GroupServiceAccountsPrefix+s.Namespace] = true
		id.groups[GroupAuthenticated] = true
	case rbacv1.UserKind:
		if s.Name == UserAnonymous {
			id.groups[GroupUnauthenticated] = true
		} else {
			id.groups[GroupAuthenticated] = true
		}
	case rbacv1.GroupKind:
		id.groups[s.Name] = true
		return id
	}
	for _, g := range extraGroups {
		id.groups[g] = true
	}
	return id
}

// match returns the binding subject through which the grant applies to the
// identity.
func (id identity) match(g *Grant) (Subject, bool) {
	q := id.subject
	for _, bs := range g.Subjects {
		switch bs.Kind {
		case rbacv1.ServiceAccountKind:
			if q.Kind == rbacv1.ServiceAccountKind && bs.Namespace == q.Namespace && bs.Name == q.Name {
				return bs, true
			}
		case rbacv1.UserKind:
			if q.Kind != rbacv1.GroupKind && bs.Name == q.Username() {
				return bs, true
			}
		case rbacv1.GroupKind:
			if id.groups[bs.Name] {
				return bs, true
			}
		}
	}
	return Subject{}, false
}

func refLabel(r resource.Ref) string {
	kind := r.Kind
	switch r.Kind {
	case resource.RoleBindings.ID():
		kind = "RoleBinding"
	case resource.ClusterRoleBindings.ID():
		kind = "ClusterRoleBinding"
	case resource.Roles.ID():
		kind = "Role"
	case resource.ClusterRoles.ID():
		kind = "ClusterRole"
	}
	if r.Namespace != "" {
		return kind + " " + r.Namespace + "/" + r.Name
	}
	return kind + " " + r.Name
}

func refKey(r resource.Ref) string { return r.Kind + "/" + r.Namespace + "/" + r.Name }
