//go:build integration

package engine

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Integration tests run against the kind cluster seeded from
// testdata/e2e/seed.yaml: go test -tags integration ./internal/core/...
const kindContext = "kind-vigie-dev"

func waitSnap(t *testing.T, e Engine, q Query, cond func(Snapshot) bool) Snapshot {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var s Snapshot
	for time.Now().Before(deadline) {
		s = e.List(q)
		if cond(s) {
			return s
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out: synced=%v forbidden=%v err=%v rows=%v", s.Synced, s.Forbidden, s.Err, names(s.Rows))
	return s
}

func TestIntegrationEngine(t *testing.T) {
	eng, err := New(Options{Context: kindContext})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	info, err := eng.Session()
	if err != nil || info.Context != kindContext || info.ID != 1 {
		t.Fatalf("session = %+v %v", info, err)
	}

	pods := waitSnap(t, eng, Query{Kind: resource.Pods, Namespace: "payments"}, func(s Snapshot) bool { return s.Synced && len(s.Rows) >= 5 })
	if pods.Err != nil || pods.Forbidden || len(pods.Columns) == 0 {
		t.Fatalf("pods snapshot = %+v", pods)
	}

	waitSnap(t, eng, Query{Kind: resource.Deployments, Namespace: "payments"}, func(s Snapshot) bool { return s.Synced })
	q, ok := eng.Drill(resource.Ref{Kind: "deployments.apps", Namespace: "payments", Name: "api"})
	if !ok || q.Title != "deploy/api" {
		t.Fatalf("drill = %+v %v", q, ok)
	}
	apiPods := waitSnap(t, eng, q, func(s Snapshot) bool { return s.Synced && len(s.Rows) == 3 })
	for _, r := range apiPods.Rows {
		if !strings.HasPrefix(r.Name, "api-") {
			t.Fatalf("drilled pod %s", r.Name)
		}
	}
	podRef := apiPods.Rows[0].Ref(apiPods.Kind)
	if c := eng.Containers(podRef); c.Err != nil || len(c.Rows) != 1 || c.Rows[0].Cells[0].Text != "api" {
		t.Fatalf("containers = %+v", c)
	}
	d, err := eng.Describe(t.Context(), podRef)
	if err != nil || !strings.Contains(d, podRef.Name) {
		t.Fatalf("describe pod: %v\n%s", err, d)
	}

	secrets := waitSnap(t, eng, Query{Kind: resource.Secrets, Namespace: "payments"}, func(s Snapshot) bool {
		return s.Synced && slices.Contains(names(s.Rows), "db-credentials")
	})
	ref := resource.Ref{Kind: "secrets", Namespace: "payments", Name: "db-credentials"}
	y, err := eng.YAML(ref)
	if err != nil {
		t.Fatal(err)
	}
	desc, err := eng.Describe(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	for _, txt := range []string{y, desc, strings.Join(cellTexts(secrets.Rows[0]), " ")} {
		if strings.Contains(txt, "s3cr3t-do-not-show") || strings.Contains(txt, "czNjcjN0") {
			t.Fatalf("secret value leaked:\n%s", txt)
		}
	}

	ns, err := eng.Namespaces()
	if err != nil || !slices.Contains(ns, "payments") || !slices.Contains(ns, "tooling") {
		// the namespace informer may still be syncing
		time.Sleep(time.Second)
		if ns, err = eng.Namespaces(); err != nil || !slices.Contains(ns, "payments") {
			t.Fatalf("namespaces = %v %v", ns, err)
		}
	}
	ev := eng.Events(podRef)
	if ev.Err != nil {
		t.Fatalf("events = %v", ev.Err)
	}
	if len(eng.Kinds()) < len(resource.Builtins()) {
		t.Fatalf("kinds = %d", len(eng.Kinds()))
	}
}

var (
	itGVR = schema.GroupVersionResource{Group: "vigie-it.dev", Version: "v1", Resource: "gadgets"}
)

func TestIntegrationCRD(t *testing.T) {
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{CurrentContext: kindContext}).ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	crd := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
		"metadata": map[string]any{"name": "gadgets.vigie-it.dev"},
		"spec": map[string]any{
			"group": "vigie-it.dev", "scope": "Namespaced",
			"names": map[string]any{"plural": "gadgets", "singular": "gadget", "kind": "Gadget", "shortNames": []any{"gdg"}},
			"versions": []any{map[string]any{
				"name": "v1", "served": true, "storage": true,
				"schema": map[string]any{"openAPIV3Schema": map[string]any{
					"type": "object", "x-kubernetes-preserve-unknown-fields": true,
				}},
				"additionalPrinterColumns": []any{
					map[string]any{"name": "Size", "type": "integer", "jsonPath": ".spec.size"},
				},
			}},
		},
	}}
	crds := dyn.Resource(crdGVR)
	ctx := t.Context()
	_ = crds.Delete(ctx, "gadgets.vigie-it.dev", metav1.DeleteOptions{})
	waitGone(t, func() bool {
		_, err := crds.Get(ctx, "gadgets.vigie-it.dev", metav1.GetOptions{})
		return apierrors.IsNotFound(err)
	})
	if _, err := crds.Create(ctx, crd, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// t.Context() is already cancelled when cleanups run.
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := crds.Delete(cctx, "gadgets.vigie-it.dev", metav1.DeleteOptions{}); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	waitGone(t, func() bool {
		got, err := crds.Get(ctx, "gadgets.vigie-it.dev", metav1.GetOptions{})
		if err != nil {
			return false
		}
		conds, _, _ := unstructured.NestedSlice(got.Object, "status", "conditions")
		for _, c := range conds {
			m, _ := c.(map[string]any)
			if m["type"] == "Established" && m["status"] == "True" {
				return true
			}
		}
		return false
	})
	cr := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "vigie-it.dev/v1", "kind": "Gadget",
		"metadata": map[string]any{"name": "g1", "namespace": "tooling"},
		"spec":     map[string]any{"size": int64(42)},
	}}
	waitGone(t, func() bool {
		_, err := dyn.Resource(itGVR).Namespace("tooling").Create(ctx, cr, metav1.CreateOptions{})
		return err == nil
	})

	eng, err := New(Options{Context: kindContext})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	k, ok := eng.LookupKind("gdg")
	if !ok || !k.CRD || k.ID() != "gadgets.vigie-it.dev" {
		t.Fatalf("kind = %+v %v", k, ok)
	}
	s := waitSnap(t, eng, Query{Kind: k, Namespace: "tooling"}, func(s Snapshot) bool {
		return s.Synced && len(s.Rows) == 1 && slices.ContainsFunc(s.Columns, func(c render.Column) bool {
			return strings.EqualFold(c.Title, "size")
		})
	})
	if s.Rows[0].Name != "g1" || !slices.ContainsFunc(s.Rows[0].Cells, func(c render.Cell) bool { return c.Text == "42" }) {
		t.Fatalf("row = %+v", cellTexts(s.Rows[0]))
	}
	if y, err := eng.YAML(resource.Ref{Kind: k.ID(), Namespace: "tooling", Name: "g1"}); err != nil || !strings.Contains(y, "size: 42") {
		t.Fatalf("yaml = %v\n%s", err, y)
	}
	if d, err := eng.Describe(ctx, resource.Ref{Kind: k.ID(), Namespace: "tooling", Name: "g1"}); err != nil || !strings.Contains(d, "g1") {
		t.Fatalf("describe CR = %v\n%s", err, d)
	}
}

func waitGone(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(100 * time.Millisecond)
	}
}
