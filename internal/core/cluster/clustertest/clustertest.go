// Package clustertest provides fake cluster sessions for tests: a temporary
// kubeconfig and a ClientFactory serving fake typed, dynamic and discovery
// clients, with permissive RBAC reviews by default.
package clustertest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	authv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery/cached/memory"
	fakediscovery "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	"github.com/theo-mrn/vigie/internal/core/cache/cachetest"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// WriteKubeconfig writes a kubeconfig with one context per name (cluster
// "<name>-cluster", user "<name>-user", namespace "default", fake server
// https://<name>.invalid) and current-context = names[0]. It returns its path.
func WriteKubeconfig(t testing.TB, names ...string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("apiVersion: v1\nkind: Config\n")
	if len(names) > 0 {
		fmt.Fprintf(&b, "current-context: %s\n", names[0])
	}
	b.WriteString("clusters:\n")
	for _, n := range names {
		fmt.Fprintf(&b, "- name: %s-cluster\n  cluster:\n    server: https://%s.invalid\n", n, n)
	}
	b.WriteString("users:\n")
	for _, n := range names {
		fmt.Fprintf(&b, "- name: %s-user\n  user:\n    token: fake\n", n)
	}
	b.WriteString("contexts:\n")
	for _, n := range names {
		fmt.Fprintf(&b, "- name: %s\n  context:\n    cluster: %s-cluster\n    user: %s-user\n    namespace: default\n", n, n, n)
	}
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Cluster is a fake cluster: the fake clients a ClientFactory hands out.
type Cluster struct {
	Kube    *fake.Clientset
	Dynamic *dynamicfake.FakeDynamicClient
	// Discovery is the fake discovery behind the memory cache.
	Discovery *fakediscovery.FakeDiscovery
}

// Clients returns the clients of the fake cluster.
func (c *Cluster) Clients() cluster.Clients {
	return cluster.Clients{Kube: c.Kube, Dynamic: c.Dynamic, Discovery: memory.NewMemCacheClient(c.Discovery)}
}

// CRD describes a custom resource served by the fake dynamic client.
type CRD struct {
	GVR        schema.GroupVersionResource
	Kind       string
	Namespaced bool
	ShortNames []string
	// Verbs default to every verb.
	Verbs []string
}

// NewCluster returns a fake cluster holding typed objects (builtins) and
// unstructured objects (custom resources of the given CRDs). Discovery lists
// every builtin kind plus the CRDs; RBAC reviews allow everything.
func NewCluster(typed []runtime.Object, crds []CRD, unstructuredObjs ...runtime.Object) *Cluster {
	kube := cachetest.CopyWatched(fake.NewClientset(typed...))
	disc, _ := kube.Discovery().(*fakediscovery.FakeDiscovery)
	if disc != nil {
		disc.Resources = discoveryLists(crds)
	}
	AllowAll(kube)

	listKinds := map[schema.GroupVersionResource]string{
		{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}: "CustomResourceDefinitionList",
	}
	// The fake client panics on a list of a kind it was not told about.
	for _, k := range resource.Builtins() {
		listKinds[k.GVR] = k.GVK.Kind + "List"
	}
	for _, c := range crds {
		listKinds[c.GVR] = c.Kind + "List"
	}
	dyn := cachetest.CopyWatched(dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, unstructuredObjs...))
	return &Cluster{Kube: kube, Dynamic: dyn, Discovery: disc}
}

// AllowAll makes every SelfSubjectRulesReview and SelfSubjectAccessReview allow everything.
func AllowAll(kube *fake.Clientset) {
	kube.PrependReactor("create", "selfsubjectrulesreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authv1.SelfSubjectRulesReview{Status: authv1.SubjectRulesReviewStatus{
			ResourceRules: []authv1.ResourceRule{{Verbs: []string{"*"}, APIGroups: []string{"*"}, Resources: []string{"*"}}},
		}}, nil
	})
	kube.PrependReactor("create", "selfsubjectaccessreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authv1.SelfSubjectAccessReview{Status: authv1.SubjectAccessReviewStatus{Allowed: true}}, nil
	})
}

func discoveryLists(crds []CRD) []*metav1.APIResourceList {
	byGV := map[string]*metav1.APIResourceList{}
	var order []string
	add := func(gv schema.GroupVersion, ar metav1.APIResource) {
		l, ok := byGV[gv.String()]
		if !ok {
			l = &metav1.APIResourceList{GroupVersion: gv.String()}
			byGV[gv.String()] = l
			order = append(order, gv.String())
		}
		l.APIResources = append(l.APIResources, ar)
	}
	verbs := metav1.Verbs{"get", "list", "watch", "create", "update", "patch", "delete"}
	for _, k := range resource.Builtins() {
		add(k.GVR.GroupVersion(), metav1.APIResource{
			Name: k.GVR.Resource, Kind: k.GVK.Kind, Namespaced: k.Namespaced, Verbs: verbs, SingularName: k.Singular,
		})
		if k.GVR.Resource == "pods" {
			add(k.GVR.GroupVersion(), metav1.APIResource{Name: "pods/log", Kind: "Pod", Namespaced: true, Verbs: metav1.Verbs{"get"}})
		}
	}
	for _, c := range crds {
		add(c.GVR.GroupVersion(), metav1.APIResource{
			Name: c.GVR.Resource, Kind: c.Kind, Namespaced: c.Namespaced, Verbs: crdVerbs(c, verbs), ShortNames: c.ShortNames,
		})
	}
	out := make([]*metav1.APIResourceList, 0, len(order))
	for _, gv := range order {
		out = append(out, byGV[gv])
	}
	return out
}

// Factory serves fake clusters by API server host: each context written by
// WriteKubeconfig gets the cluster registered under its name, or a default
// empty cluster. It counts the clients it builds.
type Factory struct {
	mu       sync.Mutex
	clusters map[string]*Cluster
	built    map[string]int
}

// NewFactory returns a factory serving the given clusters, keyed by context name.
func NewFactory(clusters map[string]*Cluster) *Factory {
	if clusters == nil {
		clusters = map[string]*Cluster{}
	}
	return &Factory{clusters: clusters, built: map[string]int{}}
}

// Built returns how many times clients were built for a context.
func (f *Factory) Built(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.built[name]
}

// NewClients implements cluster.ClientFactory.
func (f *Factory) NewClients(cfg *rest.Config) (cluster.Clients, error) {
	name := strings.TrimSuffix(strings.TrimPrefix(cfg.Host, "https://"), ".invalid")
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.clusters[name]
	if !ok {
		c = NewCluster(nil, nil)
		f.clusters[name] = c
	}
	f.built[name]++
	return c.Clients(), nil
}

func crdVerbs(c CRD, all metav1.Verbs) metav1.Verbs {
	if len(c.Verbs) > 0 {
		return c.Verbs
	}
	return all
}
