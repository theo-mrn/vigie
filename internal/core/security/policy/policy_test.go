package policy

import (
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/core/security/internal/fixture"
)

func byName(t *testing.T, objs []*unstructured.Unstructured, name string) *unstructured.Unstructured {
	t.Helper()
	for _, o := range objs {
		if o.GetName() == name {
			return o
		}
	}
	t.Fatalf("no fixture %s", name)
	return nil
}

// brief is the comparable part of a finding.
type brief struct {
	rule, source, target string
	sev                  security.Severity
}

func briefs(fs []security.Finding) []brief {
	out := make([]brief, 0, len(fs))
	for _, f := range fs {
		out = append(out, brief{f.RuleID, f.Source, f.Target.String(), f.Severity})
	}
	return out
}

func TestReportFindings(t *testing.T) {
	objs := fixture.LoadUnstructured(t, "testdata/security/policyreport/reports.yaml")
	tests := []struct {
		report string
		want   []brief
	}{
		{"6e1c2c2b-api", []brief{
			{"require-labels/check-team", SourceKyverno, "pods/payments/api-1", security.SeverityMedium},
			{"disallow-privileged/privileged-containers", SourceKyverno, "pods/payments/api-1", security.SeverityHigh},
			{"require-requests/cpu", SourceKyverno, "pods/payments/api-1", security.SeverityLow},
		}},
		{"polr-ns-payments", []brief{
			// resources without namespace take the report's.
			{"check-deprecated-apis", "kube-bench", "deployments.apps/payments/api", security.SeverityLow},
			{"check-deprecated-apis", "kube-bench", "services/payments/api", security.SeverityLow},
			// No resource, no scope: the report itself.
			{"orphan/no-target", SourcePolicyReport, "policyreports.wgpolicyk8s.io/payments/polr-ns-payments", security.SeverityCritical},
		}},
		{"cpol-cluster", []brief{
			// Cluster-scoped targets drop the namespace; "Kyverno" normalized.
			{"require-ns-owner/check-owner", SourceKyverno, "namespaces/payments", security.SeverityLow},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.report, func(t *testing.T) {
			fs := ReportFindings(byName(t, objs, tt.report), nil)
			if got := briefs(fs); !slices.Equal(got, tt.want) {
				t.Fatalf("findings =\n%+v\nwant\n%+v", got, tt.want)
			}
			for _, f := range fs {
				if f.Title == "" || f.Detail == "" {
					t.Errorf("incomplete finding %+v", f)
				}
			}
		})
	}
	fs := ReportFindings(byName(t, objs, "6e1c2c2b-api"), nil)
	if !strings.Contains(fs[0].Detail, "label 'team' is required") || !strings.Contains(fs[0].Detail, "category: Best Practices") ||
		!strings.Contains(fs[0].Fix, "require-labels") || fs[0].Target.UID != "uid-api-1" {
		t.Errorf("finding = %+v", fs[0])
	}
	if !strings.HasPrefix(fs[2].Title, "Policy warning") {
		t.Errorf("warn title = %q", fs[2].Title)
	}
	empty := &unstructured.Unstructured{Object: map[string]any{"kind": "PolicyReport"}}
	if ReportFindings(empty, nil) != nil {
		t.Error("report without results")
	}
}

func TestConstraintFindings(t *testing.T) {
	objs := fixture.LoadUnstructured(t, "testdata/security/policyreport/constraints.yaml")
	tests := []struct {
		name string
		want []brief
	}{
		{"ns-must-have-owner", []brief{
			{"K8sRequiredLabels/ns-must-have-owner", SourceGatekeeper, "namespaces/payments", security.SeverityMedium},
			{"K8sRequiredLabels/ns-must-have-owner", SourceGatekeeper, "namespaces/tooling", security.SeverityMedium},
		}},
		{"repo-is-internal", []brief{
			{"K8sAllowedRepos/repo-is-internal", SourceGatekeeper, "pods/payments/api-1", security.SeverityLow},
			{"K8sAllowedRepos/repo-is-internal", SourceGatekeeper, "deployments.apps/payments/api", security.SeverityLow},
		}},
		{"no-violations", []brief{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := briefs(ConstraintFindings(byName(t, objs, tt.name), nil))
			if !slices.Equal(got, tt.want) {
				t.Fatalf("findings =\n%+v\nwant\n%+v", got, tt.want)
			}
		})
	}
	fs := ConstraintFindings(byName(t, objs, "repo-is-internal"), nil)
	if !strings.Contains(fs[0].Detail, "enforcementAction: dryrun") || !strings.Contains(fs[1].Detail, "enforcementAction: warn") {
		t.Errorf("details = %q / %q", fs[0].Detail, fs[1].Detail)
	}
	// The spec's enforcementAction is the default.
	if fs := ConstraintFindings(byName(t, objs, "ns-must-have-owner"), nil); !strings.Contains(fs[1].Detail, "enforcementAction: deny") {
		t.Errorf("default action: %q", fs[1].Detail)
	}
}

func TestKindResolution(t *testing.T) {
	tests := []struct {
		apiVersion, kind, id string
		namespaced           bool
	}{
		{"v1", "Pod", "pods", true},
		{"apps/v1", "Deployment", "deployments.apps", true},
		{"v1", "Namespace", "namespaces", false},
		{"acme.io/v1", "Widget", "widgets.acme.io", true},
		{"networking.k8s.io/v1", "Ingress", "ingresses.networking.k8s.io", true},
	}
	for _, tt := range tests {
		id, ns, _ := DefaultKinds(tt.apiVersion, tt.kind)
		if id != tt.id || ns != tt.namespaced {
			t.Errorf("DefaultKinds(%s, %s) = %s, %v", tt.apiVersion, tt.kind, id, ns)
		}
	}
	// A resolver takes precedence.
	custom := func(apiVersion, kind string) (string, bool, bool) {
		if kind == "Widget" {
			return "gizmos.acme.io", false, true
		}
		return "", false, false
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"kind": "PolicyReport", "metadata": map[string]any{"name": "r", "namespace": "ns"},
		"results": []any{map[string]any{"policy": "p", "result": "fail", "resources": []any{
			map[string]any{"apiVersion": "acme.io/v1", "kind": "Widget", "name": "w", "namespace": "ns"},
		}}},
	}}
	if fs := ReportFindings(u, custom); len(fs) != 1 || fs[0].Target.String() != "gizmos.acme.io/w" {
		t.Fatalf("custom resolver: %+v", fs)
	}
}

func TestKindPredicates(t *testing.T) {
	pr := resource.Kind{GVR: schema.GroupVersionResource{Group: ReportGroup, Version: "v1alpha2", Resource: "policyreports"}}
	cpr := resource.Kind{GVR: schema.GroupVersionResource{Group: ReportGroup, Version: "v1beta1", Resource: "clusterpolicyreports"}}
	other := resource.Kind{GVR: schema.GroupVersionResource{Group: ReportGroup, Version: "v1alpha2", Resource: "other"}}
	con := resource.Kind{GVR: schema.GroupVersionResource{Group: ConstraintsGroup, Version: "v1beta1", Resource: "k8srequiredlabels"}}
	if !IsReportKind(pr) || !IsReportKind(cpr) || IsReportKind(other) || IsReportKind(con) || !IsConstraintKind(con) || IsConstraintKind(pr) {
		t.Fatal("kind predicates")
	}
}

func TestCacheIndex(t *testing.T) {
	reports := fixture.LoadUnstructured(t, "testdata/security/policyreport/reports.yaml")
	objs := make([]runtime.Object, 0, len(reports))
	for _, r := range reports {
		objs = append(objs, r)
	}
	parses := 0
	c := NewCache(func(u *unstructured.Unstructured, k KindResolver) []security.Finding {
		parses++
		return ReportFindings(u, k)
	}, nil)
	x := c.Index(objs)
	if x.Len() != 7 || parses != 3 {
		t.Fatalf("len = %d, parses = %d", x.Len(), parses)
	}
	pod := x.For(resource.Ref{Kind: "pods", Namespace: "payments", Name: "api-1", UID: "ignored"})
	if len(pod) != 3 || pod[0].Severity != security.SeverityHigh {
		t.Fatalf("pod findings = %+v", briefs(pod))
	}
	if got := len(x.All("payments")); got != 6 {
		t.Fatalf("payments findings = %d", got)
	}
	if got := len(x.All("")); got != 7 {
		t.Fatalf("all findings = %d", got)
	}
	// Unchanged objects: same index, nothing re-parsed.
	if c.Index(objs) != x || parses != 3 {
		t.Fatal("unchanged objects must return the same index")
	}
	// One changed object: only it is re-parsed.
	changed := reports[2].DeepCopy()
	changed.SetResourceVersion("99")
	unstructured.RemoveNestedField(changed.Object, "results")
	x2 := c.Index([]runtime.Object{reports[0], reports[1], changed})
	if x2 == x || parses != 4 || x2.Len() != 6 {
		t.Fatalf("after change: len %d parses %d", x2.Len(), parses)
	}
	// Duplicated results are reported once.
	dup := reports[0].DeepCopy()
	dup.SetUID("uid-dup")
	if x3 := c.Index([]runtime.Object{reports[0], dup}); x3.Len() != 3 {
		t.Fatalf("duplicates: len %d", x3.Len())
	}
	var nilIndex *Index
	if nilIndex.For(resource.Ref{}) != nil || nilIndex.All("") != nil || nilIndex.Len() != 0 {
		t.Fatal("nil index")
	}
}
