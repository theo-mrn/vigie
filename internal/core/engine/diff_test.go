package engine

import (
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/cluster/clustertest"
	"github.com/theo-mrn/vigie/internal/core/diff"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestCrossContextDiff(t *testing.T) {
	eng := twoContexts(t)

	// Cross-context Deployment diff with security findings delta.
	depRes, err := eng.Diff(t.Context(), diff.Request{
		LeftContext:  "alpha",
		RightContext: "beta",
		KindID:       resource.Deployments.ID(),
		Namespace:    "prod",
		Name:         "api",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(depRes.Changes) < 2 {
		t.Fatalf("expected replica + image drift, got %+v", depRes.Changes)
	}
	foundPrivDelta := false
	for _, fd := range depRes.Findings {
		if fd.Side == "+" && fd.Finding.RuleID == "VIG-POD-001" {
			foundPrivDelta = true
		}
	}
	if !foundPrivDelta {
		t.Fatalf("expected + VIG-POD-001 security delta, got %+v", depRes.Findings)
	}

	// Cross-context Namespace diff.
	nsRes, err := eng.Diff(t.Context(), diff.Request{
		LeftContext:  "alpha",
		RightContext: "beta",
		KindID:       resource.Namespaces.ID(),
		Namespace:    "prod",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(nsRes.Summary, "1 modified, 1 only-left, 1 only-right") {
		t.Fatalf("unexpected namespace diff summary: %q (%+v)", nsRes.Summary, nsRes.NamespaceDiff)
	}
}

// What the user may not read on one context must never show as drift.
func TestDiffReportsForbiddenInsteadOfMissing(t *testing.T) {
	objs := []k8sruntime.Object{
		&corev1.ConfigMap{ObjectMeta: smeta("prod", "cfg", "cm", nil), Data: map[string]string{"k": "v"}},
		&corev1.ConfigMap{ObjectMeta: smeta("prod", "kube-root-ca.crt", "ca", nil), Data: map[string]string{"ca.crt": "x"}},
		&appsv1.Deployment{ObjectMeta: smeta("prod", "api", "dep", nil)},
	}
	alpha, beta := clustertest.NewCluster(objs, nil), clustertest.NewCluster(objs[:2], nil)
	beta.Kube.PrependReactor("*", "deployments", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, "", nil)
	})
	eng, err := New(Options{
		Kubeconfig: clustertest.WriteKubeconfig(t, "alpha", "beta"), KubeconfigDiscover: []string{},
		ClientFactory: func(cfg *rest.Config) (cluster.Clients, error) {
			if strings.Contains(cfg.Host, "beta") {
				return beta.Clients(), nil
			}
			return alpha.Clients(), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	res, err := eng.Diff(t.Context(), diff.Request{LeftContext: "alpha", RightContext: "beta", Namespace: "prod"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Skipped) != 1 || !strings.Contains(res.Skipped[0], "forbidden on beta") {
		t.Errorf("Skipped = %q", res.Skipped)
	}
	if len(res.NamespaceDiff) != 1 || res.NamespaceDiff[0].Name != "cfg" || res.NamespaceDiff[0].Status != "equal" {
		t.Errorf("NamespaceDiff = %+v, want only configmap cfg, equal", res.NamespaceDiff)
	}

	req := diff.Request{LeftContext: "alpha", RightContext: "beta", Namespace: "prod", KindID: resource.Deployments.ID(), Name: "api"}
	if _, err = eng.Diff(t.Context(), req); !apierrors.IsForbidden(err) {
		t.Errorf("object diff error = %v, want forbidden", err)
	}
	req.KindID = resource.Secrets.ID()
	if _, err = eng.Diff(t.Context(), req); err == nil {
		t.Error("Secrets must not be comparable")
	}
}
