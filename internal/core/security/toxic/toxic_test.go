package toxic

import (
	"slices"
	"strings"
	"testing"

	"github.com/theo-mrn/vigie/internal/core/graph"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

func exposure(r graph.ExposureReport) func() graph.ExposureReport {
	return func() graph.ExposureReport { return r }
}

func TestExposureOnlyComputedForRiskyWorkloads(t *testing.T) {
	fs := Detect([]Input{{
		Ref: resource.Ref{Kind: resource.Pods.ID(), Namespace: "a", Name: "clean"},
		Exposure: func() graph.ExposureReport {
			t.Error("exposure computed without a risk factor")
			return graph.ExposureReport{}
		},
		Findings: []security.Finding{{RuleID: "VIG-POD-009", Severity: security.SeverityLow}},
	}})
	if len(fs) != 0 {
		t.Fatalf("unexpected findings: %+v", fs)
	}
}

func TestDetectAndSortPriority(t *testing.T) {
	ref := resource.Ref{Kind: resource.Pods.ID(), Namespace: "prod", Name: "api"}
	inputs := []Input{
		{
			Ref:      ref,
			Exposure: exposure(graph.ExposureReport{External: true, Summary: "External (Ingress api.example.com)"}),
			Findings: []security.Finding{
				{RuleID: "VIG-POD-001", Severity: security.SeverityCritical, Title: "Privileged container"},
				{RuleID: "VIG-CVE-001", Severity: security.SeverityCritical, Title: "Image with critical CVEs", Source: "trivy"},
			},
			SAFindings: []security.Finding{
				{RuleID: "VIG-RBAC-001", Severity: security.SeverityCritical, Title: "Full admin"},
			},
		},
		{
			Ref:      resource.Ref{Kind: resource.Pods.ID(), Namespace: "prod", Name: "internal"},
			Exposure: exposure(graph.ExposureReport{External: false, Summary: "Internal (ClusterIP)"}),
			Findings: []security.Finding{{RuleID: "VIG-POD-001", Severity: security.SeverityCritical, Title: "Privileged"}},
		},
	}

	fs := Detect(inputs)
	if len(fs) != 1 || fs[0].RuleID != RuleToxicCombination || fs[0].Source != security.SourceToxic {
		t.Fatalf("unexpected toxic findings: %+v", fs)
	}
	if !strings.Contains(fs[0].Detail, "Critical CVE") || !strings.Contains(fs[0].Detail, "VIG-RBAC-001") {
		t.Fatalf("detail missing factors: %s", fs[0].Detail)
	}

	// Toxic findings sort ahead of regular critical findings.
	other := security.Finding{RuleID: "AAA-001", Severity: security.SeverityCritical, Target: ref, Source: security.SourcePosture}
	all := []security.Finding{other, fs[0]}
	slices.SortFunc(all, security.CompareFindings)
	if all[0].Source != security.SourceToxic {
		t.Fatalf("toxic combination must sort first, got %+v", all)
	}
}
