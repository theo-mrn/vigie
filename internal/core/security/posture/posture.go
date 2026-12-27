// Package posture is Vigie's local workload posture engine
// (ARCHITECTURE.md §7.2): Pod Security Standards levels and best-practice
// rules evaluated on objects served by the engine cache. It is pure: it never
// talks to the API server; related objects (NetworkPolicies, ServiceAccounts)
// come from small lister interfaces the engine implements over its cache.
//
// Pod rules apply to Pods and to the pod templates of Deployments,
// StatefulSets, DaemonSets, ReplicaSets, ReplicationControllers, Jobs and
// CronJobs; their findings target the object carrying the spec.
package posture

import (
	"slices"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

// NetworkPolicyLister returns the NetworkPolicies of a namespace, from the
// engine cache. It must not block on the network. An error means "unknown"
// (not synced, forbidden): the rule then reports nothing.
type NetworkPolicyLister interface {
	NetworkPolicies(namespace string) ([]*networkingv1.NetworkPolicy, error)
}

// NetworkPolicyListerFunc adapts a function to NetworkPolicyLister.
type NetworkPolicyListerFunc func(namespace string) ([]*networkingv1.NetworkPolicy, error)

// NetworkPolicies implements NetworkPolicyLister.
func (f NetworkPolicyListerFunc) NetworkPolicies(namespace string) ([]*networkingv1.NetworkPolicy, error) {
	return f(namespace)
}

// ServiceAccountGetter returns a ServiceAccount from the engine cache. It
// must not block on the network. An error or a nil account means "unknown".
type ServiceAccountGetter interface {
	ServiceAccount(namespace, name string) (*corev1.ServiceAccount, error)
}

// ServiceAccountGetterFunc adapts a function to ServiceAccountGetter.
type ServiceAccountGetterFunc func(namespace, name string) (*corev1.ServiceAccount, error)

// ServiceAccount implements ServiceAccountGetter.
func (f ServiceAccountGetterFunc) ServiceAccount(namespace, name string) (*corev1.ServiceAccount, error) {
	return f(namespace, name)
}

// Options configures DefaultRules. The zero value is valid.
type Options struct {
	// AllowedRegistries lists the image prefixes allowed in the cluster
	// ("registry.example.com/", "ghcr.io/acme", "docker.io/library").
	// Rule VIG-IMG-003 is disabled when empty.
	AllowedRegistries []string
	// NetworkPolicies enables VIG-NET-001 (namespace without NetworkPolicy).
	NetworkPolicies NetworkPolicyLister
	// ServiceAccounts, when set, lets VIG-POD-020/022 honour
	// automountServiceAccountToken set on the ServiceAccount itself.
	ServiceAccounts ServiceAccountGetter
	// ExcludeNamespaces lists namespaces whose objects are never checked
	// (e.g. "kube-system").
	ExcludeNamespaces []string
	// Disabled lists rule IDs to leave out.
	Disabled []string
}

// DefaultRules returns the built-in posture rules configured by opts, sorted
// by ID. Rules needing an unset option are left out.
func DefaultRules(opts Options) []security.Rule {
	all := slices.Concat(podRules(opts), pssRules(), imageRules(opts), networkRules(opts), admissionRules())
	out := make([]security.Rule, 0, len(all))
	m := &memo{}
	for _, r := range all {
		if slices.Contains(opts.Disabled, r.id) {
			continue
		}
		r.exclude = opts.ExcludeNamespaces
		r.memo = m
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b security.Rule) int {
		switch {
		case a.ID() < b.ID():
			return -1
		case a.ID() > b.ID():
			return 1
		}
		return 0
	})
	return out
}

// rule is the implementation of security.Rule shared by every posture rule.
type rule struct {
	id       string
	title    string
	sev      security.Severity
	applies  func(k resource.Kind) bool
	check    func(r *rule, k resource.Kind, obj runtime.Object) []security.Finding
	volatile bool
	exclude  []string
	memo     *memo // shared by the rules of one DefaultRules set
}

var (
	_ security.Rule     = (*rule)(nil)
	_ security.Volatile = (*rule)(nil)
)

// ID implements security.Rule.
func (r *rule) ID() string { return r.id }

// Title implements security.Rule.
func (r *rule) Title() string { return r.title }

// Severity implements security.Rule: the base severity; some findings are
// raised or lowered depending on what was found.
func (r *rule) Severity() security.Severity { return r.sev }

// Source implements security.Rule.
func (r *rule) Source() contrib.Source { return contrib.Builtin }

// Applies implements security.Rule.
func (r *rule) Applies(k resource.Kind) bool { return r.applies(k) }

// Volatile implements security.Volatile.
func (r *rule) Volatile() bool { return r.volatile }

// Check implements security.Rule.
func (r *rule) Check(k resource.Kind, obj runtime.Object) []security.Finding {
	if obj == nil || !r.applies(k) || r.excluded(k, obj) {
		return nil
	}
	return r.check(r, k, obj)
}

func (r *rule) excluded(k resource.Kind, obj runtime.Object) bool {
	if len(r.exclude) == 0 {
		return false
	}
	m, err := meta.Accessor(obj)
	if err != nil {
		return false
	}
	ns := m.GetNamespace()
	if k.ID() == kindNamespaces {
		ns = m.GetName()
	}
	return slices.Contains(r.exclude, ns)
}

// finding builds a finding of this rule.
func (r *rule) finding(target resource.Ref, sev security.Severity, detail, fix string) security.Finding {
	return security.Finding{
		RuleID:   r.id,
		Severity: sev,
		Target:   target,
		Title:    r.title,
		Detail:   detail,
		Fix:      fix,
		Source:   security.SourcePosture,
	}
}

// result is what a workload check reports; nil means "no finding".
type result struct {
	sev    security.Severity
	detail string
	fix    string
}

// workloadRule builds a rule over the pod spec of workloads.
func workloadRule(id, title string, sev security.Severity, fn func(w *Workload) *result) *rule {
	return &rule{
		id: id, title: title, sev: sev, applies: IsWorkloadKind,
		check: func(r *rule, k resource.Kind, obj runtime.Object) []security.Finding {
			w, ok := r.memo.workload(k, obj)
			if !ok {
				return nil
			}
			res := fn(w)
			if res == nil {
				return nil
			}
			return []security.Finding{r.finding(w.Ref, res.sev, res.detail, res.fix)}
		},
	}
}

// kindIs returns an Applies function matching one kind ID.
func kindIs(id string) func(resource.Kind) bool {
	return func(k resource.Kind) bool { return k.ID() == id }
}
