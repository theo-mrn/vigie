package rbac

import (
	"fmt"
	"slices"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Via explains how a subject obtains an access.
type Via struct {
	Binding resource.Ref
	Role    resource.Ref
	// Namespace is the binding scope; "" for a ClusterRoleBinding.
	Namespace string
	// Rule is the first rule of the role that allows the request.
	Rule rbacv1.PolicyRule
	// MatchedAs is the binding subject that matched: the subject itself or
	// a group it belongs to (system:serviceaccounts:<ns>…). Set by Can only.
	MatchedAs Subject
}

// String renders "ClusterRoleBinding deployer-admin → ClusterRole cluster-admin".
func (v Via) String() string {
	s := refLabel(v.Binding) + " → " + refLabel(v.Role)
	if v.MatchedAs.Kind == rbacv1.GroupKind {
		s += " (as member of group " + v.MatchedAs.Name + ")"
	}
	return s
}

// SubjectAccess is one subject allowed to perform a request, with every
// binding that grants it.
type SubjectAccess struct {
	Subject Subject
	Via     []Via
}

// WhoCan returns the subjects allowed to perform req, as listed in the
// bindings (groups are not expanded: Subject.Description explains the
// well-known ones), sorted ServiceAccounts, Users, then Groups. Bindings
// referencing a missing role grant nothing.
func (a *Analyzer) WhoCan(req Request) ([]SubjectAccess, error) {
	req, err := req.normalize()
	if err != nil {
		return nil, fmt.Errorf("who can: %w", err)
	}
	idx := map[Subject]int{}
	var out []SubjectAccess
	for i := range a.grants {
		g := &a.grants[i]
		rule, ok := g.allows(req)
		if !ok {
			continue
		}
		via := Via{Binding: g.Binding, Role: g.Role, Namespace: g.Namespace, Rule: rule}
		for _, s := range g.Subjects {
			j, seen := idx[s]
			if !seen {
				j = len(out)
				idx[s] = j
				out = append(out, SubjectAccess{Subject: s})
			}
			out[j].Via = append(out[j].Via, via)
		}
	}
	slices.SortFunc(out, func(x, y SubjectAccess) int { return compareSubjects(x.Subject, y.Subject) })
	return out, nil
}

// Can reports whether subject may perform req, and through which bindings.
// extraGroups are groups the subject is known to belong to (for users,
// from the identity provider); implicit groups are always added.
func (a *Analyzer) Can(subject Subject, req Request, extraGroups ...string) (bool, []Via, error) {
	req, err := req.normalize()
	if err != nil {
		return false, nil, fmt.Errorf("can %s: %w", subject, err)
	}
	id := newIdentity(subject, extraGroups)
	var vias []Via
	for i := range a.grants {
		g := &a.grants[i]
		as, ok := id.match(g)
		if !ok {
			continue
		}
		if rule, ok := g.allows(req); ok {
			vias = append(vias, Via{Binding: g.Binding, Role: g.Role, Namespace: g.Namespace, Rule: rule, MatchedAs: as})
		}
	}
	return len(vias) > 0, vias, nil
}

// allows returns the first rule of the grant allowing a normalized request
// within the grant's scope.
func (g *Grant) allows(req Request) (rbacv1.PolicyRule, bool) {
	if g.MissingRole || !g.inScope(req.Namespace) {
		return rbacv1.PolicyRule{}, false
	}
	if req.NonResourceURL != "" && !g.ClusterWide() {
		return rbacv1.PolicyRule{}, false // non-resource URLs are only granted cluster-wide
	}
	for i := range g.Rules {
		if RuleAllows(&g.Rules[i], req) {
			return g.Rules[i], true
		}
	}
	return rbacv1.PolicyRule{}, false
}

// inScope reports whether the grant applies to a request in namespace ns.
func (g *Grant) inScope(ns string) bool {
	return g.ClusterWide() || (ns != "" && g.Namespace == ns)
}

// Permissions is everything a subject can do.
type Permissions struct {
	Subject Subject
	// Grants are the bindings that apply to the subject, directly or through
	// a group, sorted by binding.
	Grants []SubjectGrant
}

// SubjectGrant is a Grant applying to a subject, with how it matched.
type SubjectGrant struct {
	Grant
	// MatchedAs is the binding subject that matched (the subject or a group).
	MatchedAs Subject
}

// Permissions collects every grant applying to subject (see Can for
// extraGroups).
func (a *Analyzer) Permissions(subject Subject, extraGroups ...string) Permissions {
	id := newIdentity(subject, extraGroups)
	p := Permissions{Subject: id.subject}
	for i := range a.grants {
		g := &a.grants[i]
		if g.MissingRole {
			continue
		}
		if as, ok := id.match(g); ok {
			p.Grants = append(p.Grants, SubjectGrant{Grant: *g, MatchedAs: as})
		}
	}
	return p
}

// Namespaces returns the namespaces where the subject has RoleBinding
// grants, sorted.
func (p Permissions) Namespaces() []string {
	var out []string
	for _, g := range p.Grants {
		if g.Namespace != "" && !slices.Contains(out, g.Namespace) {
			out = append(out, g.Namespace)
		}
	}
	slices.Sort(out)
	return out
}

// ClusterWide is the matrix of ClusterRoleBinding grants: cluster-scoped
// resources, non-resource URLs, and namespaced resources in every namespace.
func (p Permissions) ClusterWide() Matrix {
	return p.matrix(func(g *SubjectGrant) bool { return g.ClusterWide() })
}

// Namespaced is the matrix of the RoleBinding grants of one namespace only.
func (p Permissions) Namespaced(namespace string) Matrix {
	return p.matrix(func(g *SubjectGrant) bool { return g.Namespace != "" && g.Namespace == namespace })
}

// In is the effective matrix in a namespace: cluster-wide grants plus that
// namespace's RoleBindings.
func (p Permissions) In(namespace string) Matrix {
	return p.matrix(func(g *SubjectGrant) bool { return g.inScope(namespace) })
}

func (p Permissions) matrix(keep func(*SubjectGrant) bool) Matrix {
	var b matrixBuilder
	for i := range p.Grants {
		g := &p.Grants[i]
		if !keep(g) {
			continue
		}
		via := g.Via()
		if g.MatchedAs.Kind == rbacv1.GroupKind && !strings.EqualFold(g.MatchedAs.Name, p.Subject.Name) {
			via += " (group " + g.MatchedAs.Name + ")"
		}
		for j := range g.Rules {
			r := &g.Rules[j]
			if !g.ClusterWide() && len(r.NonResourceURLs) > 0 && len(r.Resources) == 0 {
				continue // non-resource rules are meaningless in a RoleBinding
			}
			b.addRule(r.Verbs, r.APIGroups, r.Resources, r.ResourceNames, r.NonResourceURLs, via)
		}
	}
	return b.build()
}
