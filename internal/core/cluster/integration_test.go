//go:build integration

package cluster_test

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Integration tests run against the kind cluster seeded from
// testdata/e2e/seed.yaml: go test -tags integration ./internal/core/...
const kindContext = "kind-vigie-dev"

func TestIntegrationSessionAndSecretTransform(t *testing.T) {
	m, err := cluster.NewManager(cluster.ManagerOptions{Load: cluster.LoadOptions{Context: kindContext}})
	if err != nil {
		t.Fatal(err)
	}
	defer m.CloseAll()
	s, err := m.Open(t.Context(), kindContext)
	if err != nil {
		t.Fatal(err)
	}
	if s.Server == "" || s.RESTConfig() == nil {
		t.Fatalf("session = %+v", s)
	}
	if k, ok := s.Registry().Lookup("deploy"); !ok || k.ID() != "deployments.apps" || !k.Can("list") {
		t.Fatalf("registry lookup = %+v", k)
	}
	c := s.Cache()
	deadline := time.Now().Add(30 * time.Second)
	for !c.HasSynced(resource.Secrets, "payments") || !c.HasSynced(resource.Pods, "payments") {
		if time.Now().After(deadline) {
			t.Fatal("cache not synced")
		}
		time.Sleep(20 * time.Millisecond)
	}
	pods, err := c.List(resource.Pods, "payments")
	if err != nil || len(pods) < 5 {
		t.Fatalf("pods in payments = %d, %v", len(pods), err)
	}
	for _, o := range pods {
		if p := o.(*corev1.Pod); p.ManagedFields != nil {
			t.Fatalf("pod %s kept managedFields", p.Name)
		}
	}
	objs, err := c.List(resource.Secrets, "")
	if err != nil || len(objs) == 0 {
		t.Fatalf("secrets = %d, %v", len(objs), err)
	}
	found := false
	for _, o := range objs {
		sec := o.(*corev1.Secret)
		if sec.Name == "db-credentials" {
			found = true
			if _, ok := sec.Data["password"]; !ok {
				t.Error("secret keys lost")
			}
		}
		for k, v := range sec.Data {
			if len(v) != 0 {
				t.Fatalf("secret %s/%s holds a value for %q in the cache", sec.Namespace, sec.Name, k)
			}
		}
		if sec.StringData != nil || sec.Annotations[corev1.LastAppliedConfigAnnotation] != "" {
			t.Fatalf("secret %s/%s holds stringData or last-applied", sec.Namespace, sec.Name)
		}
	}
	if !found {
		t.Fatal("payments/db-credentials not found")
	}
}
