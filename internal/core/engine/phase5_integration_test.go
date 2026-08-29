//go:build integration

package engine

import (
	"context"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	metricsclient "k8s.io/metrics/pkg/client/clientset/versioned"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/action/builtin"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/core/security/policy"
)

func kindRESTConfig(t *testing.T) *rest.Config {
	t.Helper()
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{CurrentContext: kindContext}).ClientConfig()
	if err != nil {
		t.Skipf("no kubeconfig context %s: %v", kindContext, err)
	}
	return cfg
}

// TestIntegrationActionParams resolves built-in action parameters against
// the seeded cluster through engine.ActionParams.
func TestIntegrationActionParams(t *testing.T) {
	reg := action.NewRegistry()
	eng, err := New(Options{Context: kindContext, Actions: reg})
	if err != nil {
		t.Skipf("kind cluster not reachable: %v", err)
	}
	defer eng.Close()
	if err := builtin.Register(reg, builtin.Deps{
		Sessions:     eng.(ClusterAccess).ClusterSession,
		PortForwards: eng.(ClusterAccess).PortForwarder(),
	}); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	deploys, _ := eng.LookupKind("deployments")
	secrets, _ := eng.LookupKind("secrets")
	pods, _ := eng.LookupKind("pods")
	param := func(id string, k resource.Kind, ref resource.Ref, name string) action.Param {
		t.Helper()
		ref.Kind = k.ID()
		ps, err := eng.ActionParams(ctx, id, action.Target{Kind: k, Refs: []resource.Ref{ref}})
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		for _, p := range ps {
			if p.Name == name {
				return p
			}
		}
		t.Fatalf("%s: no parameter %s", id, name)
		return action.Param{}
	}
	if p := param(builtin.IDScale, deploys, resource.Ref{Namespace: "payments", Name: "api"}, "replicas"); p.Default != "3" {
		t.Errorf("scale default = %+v", p)
	}
	key := param(builtin.IDCopySecret, secrets, resource.Ref{Namespace: "payments", Name: "db-credentials"}, "key")
	if !slices.Equal(key.Choices, []string{"password", "username"}) || key.Default != "password" {
		t.Errorf("secret keys = %+v", key)
	}
	podList := waitSnap(t, eng, Query{Kind: pods, Namespace: "payments", LabelSelector: "app=api"}, func(s Snapshot) bool {
		return s.Synced && len(s.Rows) > 0
	})
	pod := resource.Ref{Namespace: "payments", Name: podList.Rows[0].Name}
	if c := param(builtin.IDShell, pods, pod, "container"); c.Default != "api" || !slices.Equal(c.Choices, []string{"api"}) {
		t.Errorf("shell container = %+v", c)
	}
	pf := param(builtin.IDPortForward, pods, pod, "remotePort")
	if pf.Default != "80/TCP" {
		t.Errorf("port-forward remote = %+v", pf)
	}
}

var policyReportCRD = &unstructured.Unstructured{Object: map[string]any{
	"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
	"metadata": map[string]any{"name": "policyreports.wgpolicyk8s.io"},
	"spec": map[string]any{
		"group": "wgpolicyk8s.io", "scope": "Namespaced",
		"names": map[string]any{"plural": "policyreports", "singular": "policyreport", "kind": "PolicyReport",
			"listKind": "PolicyReportList", "shortNames": []any{"polr"}},
		"versions": []any{map[string]any{
			"name": "v1alpha2", "served": true, "storage": true,
			"schema": map[string]any{"openAPIV3Schema": map[string]any{
				"type": "object", "x-kubernetes-preserve-unknown-fields": true,
			}},
		}},
	},
}}

// TestIntegrationPolicyReport creates the wg-policy PolicyReport CRD and a
// Kyverno-like report on the seeded deployment, then reads it as findings.
// The CRD (and so the report) is deleted afterwards, unless it existed.
func TestIntegrationPolicyReport(t *testing.T) {
	cfg := kindRESTConfig(t)
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	crds := dyn.Resource(crdGVR)
	const crdName = "policyreports.wgpolicyk8s.io"
	if _, err := crds.Get(ctx, crdName, metav1.GetOptions{}); apierrors.IsNotFound(err) {
		if _, err := crds.Create(ctx, policyReportCRD, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := crds.Delete(cctx, crdName, metav1.DeleteOptions{}); err != nil {
				t.Errorf("cleanup: %v", err)
			}
		})
	} else if err != nil {
		t.Skipf("kind cluster not reachable: %v", err)
	}
	gvr := schema.GroupVersionResource{Group: policy.ReportGroup, Version: "v1alpha2", Resource: "policyreports"}
	report := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "wgpolicyk8s.io/v1alpha2", "kind": "PolicyReport",
		"metadata": map[string]any{"name": "vigie-it-api", "namespace": "payments"},
		"scope":    map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": "api", "namespace": "payments"},
		"results": []any{map[string]any{
			"policy": "vigie-it-require-team", "rule": "check-team", "result": "fail", "severity": "high",
			"message": "label team is required", "source": "kyverno",
		}},
	}}
	waitGone(t, func() bool { // the CRD needs a moment to be served
		_ = dyn.Resource(gvr).Namespace("payments").Delete(ctx, "vigie-it-api", metav1.DeleteOptions{})
		_, err := dyn.Resource(gvr).Namespace("payments").Create(ctx, report, metav1.CreateOptions{})
		return err == nil
	})
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = dyn.Resource(gvr).Namespace("payments").Delete(cctx, "vigie-it-api", metav1.DeleteOptions{})
	})

	eng, err := New(Options{Context: kindContext})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	ref := resource.Ref{Kind: resource.Deployments.ID(), Namespace: "payments", Name: "api"}
	waitGone(t, func() bool {
		for _, f := range eng.Findings(ref) {
			if f.RuleID == "vigie-it-require-team/check-team" && f.Source == policy.SourceKyverno {
				return true
			}
		}
		return false
	})
	waitGone(t, func() bool {
		rep := eng.SecurityOverview("payments")
		return slices.ContainsFunc(rep.Findings, func(f security.Finding) bool { return f.RuleID == "vigie-it-require-team/check-team" })
	})
}

// TestIntegrationMetrics needs metrics-server. When the cluster has none
// and kubectl is available, it installs it (with --kubelet-insecure-tls for
// kind) and removes it afterwards; it skips when metrics-server is not
// ready in time.
func TestIntegrationMetrics(t *testing.T) {
	cfg := kindRESTConfig(t)
	mc, err := metricsclient.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	ready := func() bool {
		l, err := mc.MetricsV1beta1().PodMetricses("payments").List(ctx, metav1.ListOptions{})
		return err == nil && len(l.Items) > 0
	}
	if !ready() {
		installMetricsServer(t)
		deadline := time.Now().Add(4 * time.Minute)
		for !ready() {
			if time.Now().After(deadline) {
				t.Skip("metrics-server not ready in time")
			}
			time.Sleep(3 * time.Second)
		}
	}

	eng, err := New(Options{Context: kindContext, Metrics: MetricsOptions{Interval: 2 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	q := Query{Kind: resource.Pods, Namespace: "payments", LabelSelector: "app=api"}
	s := waitSnap(t, eng, q, func(s Snapshot) bool {
		i := colIndex(s.Columns, MetricsCPUColumnID)
		if !s.Synced || i < 0 || len(s.Rows) == 0 {
			return false
		}
		for _, r := range s.Rows {
			if !strings.HasSuffix(r.Cells[i].Text, "m") {
				return false
			}
		}
		return true
	})
	i := colIndex(s.Columns, MetricsCPUColumnID)
	r := s.Rows[0]
	if !strings.HasSuffix(r.Cells[i+1].Text, "Mi") || r.Cells[i+3].Text == MetricsCellNA {
		// api pods set CPU limits (100m): %CPU/L is a number.
		t.Errorf("cells = %+v", cellTexts(r))
	}
	m, ok := eng.Metrics(resource.Ref{Kind: resource.Pods.ID(), Namespace: "payments", Name: r.Name})
	if !ok || m.CPULimitMilli != 100 || m.MemLimitBytes != 64<<20 || len(m.History) == 0 || m.Containers["api"].Time.IsZero() {
		t.Fatalf("metrics = %+v %v", m, ok)
	}
	nodes := waitSnap(t, eng, Query{Kind: resource.Nodes}, func(s Snapshot) bool {
		i := colIndex(s.Columns, MetricsCPUColumnID)
		return s.Synced && i >= 0 && len(s.Rows) > 0 && strings.HasSuffix(s.Rows[0].Cells[i].Text, "m")
	})
	if nm, ok := eng.Metrics(nodes.Rows[0].Ref(nodes.Kind)); !ok || nm.CPULimitMilli == 0 {
		t.Fatalf("node metrics = %+v %v", nm, ok)
	}
}

const metricsServerManifest = "https://github.com/kubernetes-sigs/metrics-server/releases/latest/download/components.yaml"

func installMetricsServer(t *testing.T) {
	t.Helper()
	kubectl, err := exec.LookPath("kubectl")
	if err != nil {
		t.Skip("no metrics-server and no kubectl to install it")
	}
	run := func(args ...string) error {
		cmd := exec.Command(kubectl, append([]string{"--context", kindContext}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Logf("kubectl %v: %v\n%s", args, err, out)
		}
		return err
	}
	if err := run("apply", "-f", metricsServerManifest); err != nil {
		t.Skip("cannot install metrics-server")
	}
	t.Cleanup(func() { _ = run("delete", "--ignore-not-found", "--wait=false", "-f", metricsServerManifest) })
	_ = run("-n", "kube-system", "patch", "deployment", "metrics-server", "--type=json",
		`-p=[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--kubelet-insecure-tls"}]`)
}
