package resource_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	authv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

var verbs = metav1.Verbs{"get", "list", "watch", "delete"}

func fakeDiscovery(lists ...*metav1.APIResourceList) *fakediscovery.FakeDiscovery {
	d := fake.NewClientset().Discovery().(*fakediscovery.FakeDiscovery)
	d.Resources = lists
	return d
}

func testLists() []*metav1.APIResourceList {
	return []*metav1.APIResourceList{
		{GroupVersion: "v1", APIResources: []metav1.APIResource{
			{Name: "pods", Kind: "Pod", Namespaced: true, Verbs: verbs, ShortNames: []string{"po"}},
			{Name: "pods/log", Kind: "Pod", Namespaced: true, Verbs: metav1.Verbs{"get"}},
			{Name: "bindings", Kind: "Binding", Namespaced: true, Verbs: metav1.Verbs{"create"}},
			{Name: "componentstatuses", Kind: "ComponentStatus", Verbs: metav1.Verbs{"get", "list"}, ShortNames: []string{"cs"}},
		}},
		{GroupVersion: "apps/v1", APIResources: []metav1.APIResource{
			{Name: "deployments", Kind: "Deployment", Namespaced: true, Verbs: verbs, ShortNames: []string{"deploy", "dpl"}},
		}},
		{GroupVersion: "events.k8s.io/v1", APIResources: []metav1.APIResource{
			{Name: "events", Kind: "Event", Namespaced: true, Verbs: verbs, ShortNames: []string{"ev"}},
		}},
		{GroupVersion: "vigie.test/v1", APIResources: []metav1.APIResource{
			{Name: "widgets", Kind: "Widget", Namespaced: true, Verbs: verbs, ShortNames: []string{"wd", "po"}},
		}},
	}
}

func TestRegistryBuiltinsBeforeDiscovery(t *testing.T) {
	r := resource.NewDiscoveryRegistry(nil)
	if err := r.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(r.All()) != len(resource.Builtins()) {
		t.Fatalf("All = %d kinds", len(r.All()))
	}
	k, ok := r.Lookup("deploy")
	if !ok || k.ID() != "deployments.apps" {
		t.Fatalf("Lookup(deploy) = %v %v", k.ID(), ok)
	}
}

func TestRegistryMergesDiscovery(t *testing.T) {
	r := resource.NewDiscoveryRegistry(memory.NewMemCacheClient(fakeDiscovery(testLists()...)))
	if err := r.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	w, ok := r.Lookup("wd")
	if !ok || w.ID() != "widgets.vigie.test" || !w.CRD || !w.Namespaced {
		t.Fatalf("widget = %+v %v", w, ok)
	}
	if !w.Can("watch") || w.Can("patch") {
		t.Fatalf("widget verbs = %v", w.Verbs)
	}
	if p, _ := r.Lookup("po"); p.ID() != "pods" {
		t.Fatalf("builtin alias must win, got %s", p.ID())
	}
	d, _ := r.ByID("deployments.apps")
	if !slices.Contains(d.Aliases, "dpl") || !slices.Contains(d.Aliases, "dp") || d.CRD {
		t.Fatalf("deployment aliases = %v", d.Aliases)
	}
	if !slices.Equal(d.Verbs, []string(verbs)) {
		t.Fatalf("deployment verbs not from discovery: %v", d.Verbs)
	}
	for _, id := range []string{"bindings", "componentstatuses", "events.events.k8s.io"} {
		if _, ok := r.ByID(id); ok {
			t.Errorf("%s should be skipped", id)
		}
	}
	all := r.All()
	for i := 1; i < len(all); i++ {
		if all[i-1].Title() > all[i].Title() {
			t.Fatalf("All not sorted: %s > %s", all[i-1].Title(), all[i].Title())
		}
	}
}

// partialDiscovery fails one group like a broken aggregated API.
type partialDiscovery struct {
	*fakediscovery.FakeDiscovery
}

func (p partialDiscovery) ServerResourcesForGroupVersionWithContext(ctx context.Context, gv string) (*metav1.APIResourceList, error) {
	if gv == "metrics.k8s.io/v1beta1" {
		return nil, errors.New("service unavailable")
	}
	return p.FakeDiscovery.ServerResourcesForGroupVersionWithContext(ctx, gv)
}

func (p partialDiscovery) ServerResourcesForGroupVersion(gv string) (*metav1.APIResourceList, error) {
	return p.ServerResourcesForGroupVersionWithContext(context.Background(), gv)
}

func TestRegistryToleratesPartialDiscovery(t *testing.T) {
	lists := append(testLists(), &metav1.APIResourceList{GroupVersion: "metrics.k8s.io/v1beta1"})
	d := partialDiscovery{fakeDiscovery(lists...)}
	var _ discovery.DiscoveryInterface = d
	r := resource.NewDiscoveryRegistry(d)
	if err := r.Refresh(t.Context()); err != nil {
		t.Fatalf("partial failure must not fail: %v", err)
	}
	if _, ok := r.ByID("widgets.vigie.test"); !ok {
		t.Fatal("healthy groups lost")
	}
}

func TestAccess(t *testing.T) {
	kube := fake.NewClientset()
	kube.PrependReactor("create", "selfsubjectrulesreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		ns := a.(k8stesting.CreateAction).GetObject().(*authv1.SelfSubjectRulesReview).Spec.Namespace
		rules := []authv1.ResourceRule{
			{Verbs: []string{"get", "list"}, APIGroups: []string{""}, Resources: []string{"pods"}},
			{Verbs: []string{"*"}, APIGroups: []string{"apps"}, Resources: []string{"*"}},
			{Verbs: []string{"list"}, APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{"one"}},
		}
		return true, &authv1.SelfSubjectRulesReview{Status: authv1.SubjectRulesReviewStatus{
			ResourceRules: rules, Incomplete: ns == "partial",
		}}, nil
	})
	kube.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		ra := a.(k8stesting.CreateAction).GetObject().(*authv1.SelfSubjectAccessReview).Spec.ResourceAttributes
		if ra.Resource == "storageclasses" {
			return true, nil, errors.New("boom")
		}
		return true, &authv1.SelfSubjectAccessReview{Status: authv1.SubjectAccessReviewStatus{Allowed: ra.Resource == "namespaces"}}, nil
	})
	a := resource.NewAccess(kube.AuthorizationV1())
	if !a.CanList(resource.Secrets) {
		t.Fatal("unknown must be allowed")
	}
	if err := a.Refresh(t.Context(), "payments", resource.Builtins()); err != nil {
		t.Fatal(err)
	}
	if a.Namespace() != "payments" {
		t.Fatalf("namespace = %q", a.Namespace())
	}
	cases := map[*resource.Kind]bool{
		&resource.Pods: true, &resource.Deployments: true, &resource.Secrets: false, &resource.ConfigMaps: false,
		&resource.Namespaces: true, &resource.Nodes: false, &resource.StorageClasses: true, // review error: unknown
	}
	for k, want := range cases {
		if got := a.CanList(*k); got != want {
			t.Errorf("CanList(%s) = %v, want %v", k.ID(), got, want)
		}
	}
	if err := a.Refresh(t.Context(), "partial", resource.Builtins()); err != nil {
		t.Fatal(err)
	}
	if !a.CanList(resource.Secrets) {
		t.Error("incomplete rules must allow")
	}
}

func TestContainerRef(t *testing.T) {
	pod := resource.Ref{Kind: "pods", Namespace: "a", Name: "api-1", UID: "u1"}
	r := resource.ContainerRef(pod, "nginx")
	if r.Kind != "containers" || r.Name != "api-1/nginx" || r.UID != "u1/nginx" {
		t.Fatalf("ref = %+v", r)
	}
	p, c, ok := resource.ParseContainerRef(r)
	if !ok || c != "nginx" || p != pod {
		t.Fatalf("parse = %+v %q %v", p, c, ok)
	}
	if _, _, ok := resource.ParseContainerRef(pod); ok {
		t.Fatal("pod ref parsed as container")
	}
}

func TestListOnlyKinds(t *testing.T) {
	lists := []*metav1.APIResourceList{{GroupVersion: "metrics.k8s.io/v1beta1", APIResources: []metav1.APIResource{
		{Name: "pods", Kind: "PodMetrics", Namespaced: true, Verbs: metav1.Verbs{"get", "list"}},
		{Name: "nodes", Kind: "NodeMetrics", Verbs: metav1.Verbs{"get", "list"}},
		{Name: "pods/x", Kind: "X", Verbs: metav1.Verbs{"get", "list"}},
		{Name: "reviews", Kind: "Review", Verbs: metav1.Verbs{"create"}},
	}}, {GroupVersion: "v1", APIResources: []metav1.APIResource{{Name: "pods", Kind: "Pod", Namespaced: true, Verbs: verbs}}}}
	r := resource.NewDiscoveryRegistry(memory.NewMemCacheClient(fakeDiscovery(lists...)))
	if _, ok := r.ListOnly("pods.metrics.k8s.io"); ok {
		t.Fatal("known before discovery")
	}
	if err := r.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	pods, ok := r.ListOnly("pods.metrics.k8s.io")
	if !ok || !pods.Namespaced || pods.Can("watch") {
		t.Fatalf("pod metrics = %+v %v", pods, ok)
	}
	if nodes, ok := r.ListOnly("nodes.metrics.k8s.io"); !ok || nodes.Namespaced {
		t.Fatalf("node metrics = %+v %v", nodes, ok)
	}
	for _, id := range []string{"pods", "pods/x.metrics.k8s.io", "reviews.metrics.k8s.io"} {
		if _, ok := r.ListOnly(id); ok {
			t.Errorf("%s is not list-only", id)
		}
	}
	// No informer: they must stay out of the kinds the rest of Vigie uses.
	if _, ok := r.ByID("pods.metrics.k8s.io"); ok {
		t.Error("ByID returns a kind that cannot be watched")
	}
	if slices.ContainsFunc(r.All(), func(k resource.Kind) bool { return k.GVR.Group == "metrics.k8s.io" }) {
		t.Error("All lists kinds that cannot be watched")
	}
}
