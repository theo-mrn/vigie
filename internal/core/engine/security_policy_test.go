package engine

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"

	"github.com/theo-mrn/vigie/internal/core/cluster/clustertest"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/core/security/policy"
)

// policyCRDs are the report kinds served by the fake cluster.
var policyCRDs = []clustertest.CRD{
	{GVR: schema.GroupVersionResource{Group: policy.ReportGroup, Version: "v1alpha2", Resource: "policyreports"}, Kind: "PolicyReport", Namespaced: true},
	{GVR: schema.GroupVersionResource{Group: policy.ReportGroup, Version: "v1beta1", Resource: "clusterpolicyreports"}, Kind: "ClusterPolicyReport"},
	{GVR: schema.GroupVersionResource{Group: policy.ConstraintsGroup, Version: "v1beta1", Resource: "k8srequiredlabels"}, Kind: "K8sRequiredLabels"},
	{GVR: schema.GroupVersionResource{Group: policy.ConstraintsGroup, Version: "v1beta1", Resource: "k8sallowedrepos"}, Kind: "K8sAllowedRepos"},
	{GVR: schema.GroupVersionResource{Group: policy.ConstraintsGroup, Version: "v1beta1", Resource: "k8srequiredprobes"}, Kind: "K8sRequiredProbes"},
}

// loadYAML decodes the documents of a repository fixture as unstructured objects.
func loadYAML(t *testing.T, rel string) []*unstructured.Unstructured {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", rel))
	if err != nil {
		t.Fatal(err)
	}
	r := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	var out []*unstructured.Unstructured
	for {
		doc, err := r.Read()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		u := &unstructured.Unstructured{}
		if err := utilyaml.Unmarshal(doc, &u.Object); err != nil {
			t.Fatal(err)
		}
		if len(u.Object) > 0 {
			out = append(out, u)
		}
	}
}

// policyCluster is the engine fixtures plus the report CRDs and the
// fixtures of testdata/security/policyreport.
func policyCluster(t *testing.T) *clustertest.Cluster {
	t.Helper()
	c := clustertest.NewCluster(fixtures(), policyCRDs)
	objs := append(loadYAML(t, "testdata/security/policyreport/reports.yaml"),
		loadYAML(t, "testdata/security/policyreport/constraints.yaml")...)
	for _, o := range objs {
		var gvr schema.GroupVersionResource
		for _, crd := range policyCRDs {
			if crd.Kind == o.GetKind() {
				gvr = crd.GVR
			}
		}
		o.SetAPIVersion(gvr.GroupVersion().String()) // the served version
		if _, err := c.Dynamic.Resource(gvr).Namespace(o.GetNamespace()).Create(t.Context(), o, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func TestPolicyFindings(t *testing.T) {
	c := policyCluster(t)
	env := secEnv(t, nil, c)
	e := env.e
	pod := resource.Ref{Kind: resource.Pods.ID(), Namespace: "payments", Name: "api-1"}
	// Each provider (and each report kind) syncs on its own informer: wait
	// for all of them before asserting.
	ns := resource.Ref{Kind: resource.Namespaces.ID(), Name: "payments"}
	eventually(t, "policy findings on the pod, the namespace and the overview", func() bool {
		fs, nsf := e.Findings(pod), e.Findings(ns)
		return hasFinding(fs, "disallow-privileged/privileged-containers", "") &&
			hasFindingFrom(fs, "K8sAllowedRepos/repo-is-internal", policy.SourceGatekeeper) &&
			hasFindingFrom(nsf, "require-ns-owner/check-owner", policy.SourceKyverno) &&
			hasFindingFrom(nsf, "K8sRequiredLabels/ns-must-have-owner", policy.SourceGatekeeper) &&
			hasFindingFrom(e.SecurityOverview("payments").Findings, "check-deprecated-apis", "kube-bench")
	})
	fs := e.Findings(pod)
	for _, want := range []struct{ rule, source string }{
		{"require-labels/check-team", policy.SourceKyverno},
		{"require-requests/cpu", policy.SourceKyverno},
		{"K8sAllowedRepos/repo-is-internal", policy.SourceGatekeeper},
	} {
		if !hasFindingFrom(fs, want.rule, want.source) {
			t.Errorf("missing %s (%s) in %+v", want.rule, want.source, fs)
		}
	}
	if fs := e.Findings(ns); !hasFindingFrom(fs, "require-ns-owner/check-owner", policy.SourceKyverno) ||
		!hasFindingFrom(fs, "K8sRequiredLabels/ns-must-have-owner", policy.SourceGatekeeper) {
		t.Errorf("namespace findings = %+v", fs)
	}

	// The overview lists them, and the SEC badge of the pod counts the
	// High kyverno finding.
	rep := e.SecurityOverview("payments")
	if !hasFindingFrom(rep.Findings, "check-deprecated-apis", "kube-bench") {
		t.Errorf("overview misses the legacy report finding")
	}
	s := waitList(t, e, Query{Kind: resource.Pods, Namespace: "payments"}, func(s Snapshot) bool {
		return s.Synced && !hasPending(s) && strings.Contains(secCell(t, s, "api-1").Text, "H")
	})
	if c := secCell(t, s, "api-1"); !strings.Contains(c.Text, "1H") {
		t.Errorf("api-1 badge = %+v", c)
	}

	// Deleting a report removes its findings (epoch bump).
	gvr := policyCRDs[0].GVR
	if err := c.Dynamic.Resource(gvr).Namespace("payments").Delete(t.Context(), "6e1c2c2b-api", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "kyverno findings gone", func() bool {
		return !hasFinding(e.Findings(pod), "disallow-privileged/privileged-containers", "")
	})
	waitList(t, e, Query{Kind: resource.Pods, Namespace: "payments"}, func(s Snapshot) bool {
		return !hasPending(s) && !strings.Contains(secCell(t, s, "api-1").Text, "H")
	})
}

func hasFindingFrom(fs []security.Finding, rule, source string) bool {
	for _, f := range fs {
		if f.RuleID == rule && f.Source == source {
			return true
		}
	}
	return false
}

func TestPolicyProvidersWithoutCRDs(t *testing.T) {
	env := secEnv(t, nil, nil)
	e := env.e
	e.Findings(resource.Ref{Kind: resource.Pods.ID(), Namespace: "payments", Name: "api-1"})
	ss := e.sec(e.active)
	for _, p := range ss.policies {
		if p.watching() || p.index.Load().Len() != 0 {
			t.Fatalf("%s watches without CRDs", p.id)
		}
		if got := p.AllFindings(""); got != nil {
			t.Fatalf("%s findings = %+v", p.id, got)
		}
	}
	if !e.SecurityOverview(AllNamespaces).Synced {
		// The overview may wait for other informers; it must never wait for absent CRDs.
		eventually(t, "overview synced", func() bool { return e.SecurityOverview(AllNamespaces).Synced })
	}
}

func TestPolicyKindResolver(t *testing.T) {
	env := secEnv(t, nil, policyCluster(t))
	ss := env.e.sec(env.e.active)
	cases := []struct {
		apiVersion, kind, id string
		namespaced, ok       bool
	}{
		{"v1", "Pod", "pods", true, true},
		{"apps/v1", "Deployment", "deployments.apps", true, true},
		{"wgpolicyk8s.io/v1beta1", "ClusterPolicyReport", "clusterpolicyreports.wgpolicyk8s.io", false, true},
		{"nope.io/v1", "Thing", "", false, false},
		{"bad/api/version", "Thing", "", false, false},
	}
	for _, c := range cases {
		id, ns, ok := ss.resolveKind(c.apiVersion, c.kind)
		if id != c.id || ns != c.namespaced || ok != c.ok {
			t.Errorf("resolveKind(%s, %s) = %s %v %v", c.apiVersion, c.kind, id, ns, ok)
		}
	}
}
