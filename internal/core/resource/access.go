package resource

import (
	"context"
	"fmt"
	"slices"
	"sync"

	authv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	authclient "k8s.io/client-go/kubernetes/typed/authorization/v1"
)

// accessReviewConcurrency bounds the parallel SelfSubjectAccessReviews.
const accessReviewConcurrency = 8

// Access caches which kinds the user may list (ARCHITECTURE.md §5.2):
// a SelfSubjectRulesReview for the namespaced kinds of one namespace and a
// SelfSubjectAccessReview per cluster-scoped kind. Anything unknown (review
// failed, incomplete rules, not refreshed yet) is assumed allowed: hiding a
// kind the user can actually list is worse than showing a "forbidden" view.
type Access struct {
	client authclient.AuthorizationV1Interface

	mu         sync.RWMutex
	namespace  string
	known      bool // rules fetched for namespace
	incomplete bool
	rules      []authv1.ResourceRule
	cluster    map[string]bool // cluster-scoped kind ID → allowed
}

// NewAccess returns an empty permission cache (everything allowed until Refresh).
// client may be nil: everything stays allowed.
func NewAccess(client authclient.AuthorizationV1Interface) *Access {
	return &Access{client: client, cluster: map[string]bool{}}
}

// Namespace is the namespace the namespaced rules were fetched for.
func (a *Access) Namespace() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.namespace
}

// CanList reports whether the user may list the kind (in the refreshed
// namespace for namespaced kinds). Unknown means allowed.
func (a *Access) CanList(k Kind) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if !k.Namespaced {
		allowed, ok := a.cluster[k.ID()]
		return !ok || allowed
	}
	if !a.known || a.incomplete {
		return true
	}
	return rulesAllow(a.rules, k.GVR.Group, k.GVR.Resource, "list")
}

// Refresh re-reads the permissions for namespace ("" = "default") and kinds.
// On error the previous state is replaced by "unknown" (allowed) for the
// parts that failed, and the first error is returned for logging.
func (a *Access) Refresh(ctx context.Context, namespace string, kinds []Kind) error {
	if a.client == nil {
		return nil
	}
	if namespace == "" {
		namespace = "default"
	}
	var firstErr error
	rules, incomplete, err := a.rulesReview(ctx, namespace)
	if err != nil {
		firstErr = err
	}
	cluster := a.clusterReviews(ctx, kinds)

	a.mu.Lock()
	a.namespace = namespace
	a.known = err == nil
	a.rules = rules
	a.incomplete = incomplete
	a.cluster = cluster
	a.mu.Unlock()
	return firstErr
}

func (a *Access) rulesReview(ctx context.Context, namespace string) ([]authv1.ResourceRule, bool, error) {
	review := &authv1.SelfSubjectRulesReview{Spec: authv1.SelfSubjectRulesReviewSpec{Namespace: namespace}}
	res, err := a.client.SelfSubjectRulesReviews().Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		return nil, false, fmt.Errorf("self subject rules review in %q: %w", namespace, err)
	}
	return res.Status.ResourceRules, res.Status.Incomplete || res.Status.EvaluationError != "", nil
}

func (a *Access) clusterReviews(ctx context.Context, kinds []Kind) map[string]bool {
	out := map[string]bool{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, accessReviewConcurrency)
	for _, k := range kinds {
		if k.Namespaced {
			continue
		}
		wg.Add(1)
		go func(k Kind) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			review := &authv1.SelfSubjectAccessReview{Spec: authv1.SelfSubjectAccessReviewSpec{
				ResourceAttributes: &authv1.ResourceAttributes{Verb: "list", Group: k.GVR.Group, Resource: k.GVR.Resource},
			}}
			res, err := a.client.SelfSubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
			if err != nil || res.Status.EvaluationError != "" {
				return // unknown: allowed
			}
			mu.Lock()
			out[k.ID()] = res.Status.Allowed
			mu.Unlock()
		}(k)
	}
	wg.Wait()
	return out
}

// rulesAllow reports whether one of the rules grants verb on group/resource
// for every object (rules restricted to resourceNames cannot list).
func rulesAllow(rules []authv1.ResourceRule, group, resource, verb string) bool {
	for i := range rules {
		r := &rules[i]
		if len(r.ResourceNames) > 0 {
			continue
		}
		if matchAny(r.Verbs, verb) && matchAny(r.APIGroups, group) && matchAny(r.Resources, resource) {
			return true
		}
	}
	return false
}

func matchAny(list []string, s string) bool {
	return slices.Contains(list, "*") || slices.Contains(list, s)
}
