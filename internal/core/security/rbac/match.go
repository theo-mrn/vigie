package rbac

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
)

// ErrInvalidRequest is returned for an incomplete Request.
var ErrInvalidRequest = errors.New("invalid access request")

// Request is an access question: "verb resource[/subresource] [name] in namespace".
type Request struct {
	Verb string
	// Group is the API group ("" for the core group, "apps"…).
	Group string
	// Resource is the plural resource name; "pods/exec" is accepted and split
	// into Resource and Subresource when Subresource is empty.
	Resource    string
	Subresource string
	// Name is the object name (resourceNames); "" for list/create/watch-all.
	Name string
	// Namespace is the namespace of the request; "" means a cluster-scoped
	// resource or "in every namespace": only ClusterRoleBindings grant those.
	Namespace string
	// NonResourceURL ("/metrics", "/healthz") replaces Group/Resource when set.
	NonResourceURL string
}

// normalize splits "pods/exec" and validates the request.
func (r Request) normalize() (Request, error) {
	r.Verb = strings.TrimSpace(r.Verb)
	if r.Verb == "" {
		return r, fmt.Errorf("verb is required: %w", ErrInvalidRequest)
	}
	if r.NonResourceURL != "" {
		return r, nil
	}
	if r.Subresource == "" {
		if res, sub, ok := strings.Cut(r.Resource, "/"); ok {
			r.Resource, r.Subresource = res, sub
		}
	}
	if r.Resource == "" {
		return r, fmt.Errorf("resource or non-resource URL is required: %w", ErrInvalidRequest)
	}
	return r, nil
}

// String renders "get secrets in payments", "create pods/exec", "get /metrics".
func (r Request) String() string {
	var b strings.Builder
	b.WriteString(r.Verb)
	b.WriteByte(' ')
	if r.NonResourceURL != "" {
		b.WriteString(r.NonResourceURL)
		return b.String()
	}
	b.WriteString(r.combined())
	if r.Group != "" {
		b.WriteString("." + r.Group)
	}
	if r.Name != "" {
		b.WriteString(" " + r.Name)
	}
	if r.Namespace != "" {
		b.WriteString(" in " + r.Namespace)
	} else {
		b.WriteString(" cluster-wide")
	}
	return b.String()
}

func (r Request) combined() string {
	if r.Subresource == "" {
		return r.Resource
	}
	return r.Resource + "/" + r.Subresource
}

// RuleAllows reports whether a single policy rule allows a (normalized)
// request, with the exact semantics of the Kubernetes RBAC authorizer:
// "*" wildcards for verbs, groups and resources, "*/sub" for any
// subresource, resourceNames restricting named requests only, and
// non-resource URLs with a trailing "*" prefix match.
func RuleAllows(rule *rbacv1.PolicyRule, r Request) bool {
	if !verbMatches(rule, r.Verb) {
		return false
	}
	if r.NonResourceURL != "" {
		return nonResourceURLMatches(rule, r.NonResourceURL)
	}
	return groupMatches(rule, r.Group) &&
		resourceMatches(rule, r.combined(), r.Subresource) &&
		resourceNameMatches(rule, r.Name)
}

func verbMatches(rule *rbacv1.PolicyRule, verb string) bool {
	for _, v := range rule.Verbs {
		if v == rbacv1.VerbAll || v == verb {
			return true
		}
	}
	return false
}

func groupMatches(rule *rbacv1.PolicyRule, group string) bool {
	for _, g := range rule.APIGroups {
		if g == rbacv1.APIGroupAll || g == group {
			return true
		}
	}
	return false
}

func resourceMatches(rule *rbacv1.PolicyRule, combined, subresource string) bool {
	for _, res := range rule.Resources {
		if res == rbacv1.ResourceAll || res == combined {
			return true
		}
		if subresource != "" && len(res) == len(subresource)+2 && strings.HasPrefix(res, "*/") &&
			strings.HasSuffix(res, subresource) {
			return true
		}
	}
	return false
}

func resourceNameMatches(rule *rbacv1.PolicyRule, name string) bool {
	if len(rule.ResourceNames) == 0 {
		return true
	}
	return slices.Contains(rule.ResourceNames, name)
}

func nonResourceURLMatches(rule *rbacv1.PolicyRule, url string) bool {
	for _, u := range rule.NonResourceURLs {
		if u == rbacv1.NonResourceAll || u == url {
			return true
		}
		if strings.HasSuffix(u, "*") && strings.HasPrefix(url, strings.TrimSuffix(u, "*")) {
			return true
		}
	}
	return false
}

// coverage reports whether a set of rules grants any of verbs on any of the
// group/resources, regardless of resource names; restricted is true when
// every matching rule is limited by resourceNames.
func coverage(rules []rbacv1.PolicyRule, group string, resources, verbs []string) (granted, restricted bool, names []string) {
	restricted = true
	for i := range rules {
		rule := &rules[i]
		if len(rule.NonResourceURLs) > 0 && len(rule.Resources) == 0 {
			continue
		}
		hit := false
		for _, verb := range verbs {
			if !verbMatches(rule, verb) {
				continue
			}
			for _, res := range resources {
				sub := ""
				if _, s, ok := strings.Cut(res, "/"); ok {
					sub = s
				}
				if groupMatches(rule, group) && resourceMatches(rule, res, sub) {
					hit = true
				}
			}
		}
		if !hit {
			continue
		}
		granted = true
		if len(rule.ResourceNames) == 0 {
			restricted = false
		} else {
			names = append(names, rule.ResourceNames...)
		}
	}
	if !granted {
		restricted = false
	}
	slices.Sort(names)
	return granted, restricted, slices.Compact(names)
}

// isFullWildcard reports whether a rule grants every verb on every resource
// of every group.
func isFullWildcard(rule *rbacv1.PolicyRule) bool {
	return slices.Contains(rule.Verbs, rbacv1.VerbAll) && slices.Contains(rule.Resources, rbacv1.ResourceAll) &&
		slices.Contains(rule.APIGroups, rbacv1.APIGroupAll) && len(rule.ResourceNames) == 0
}
