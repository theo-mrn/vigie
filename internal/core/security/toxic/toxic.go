// Package toxic detects toxic security combinations: workloads that are
// externally exposed AND carry a severe compromise factor (critical CVE,
// privileged/host-escape posture risk, or dangerous ServiceAccount RBAC /
// attack path).
package toxic

import (
	"strings"

	"github.com/theo-mrn/vigie/internal/core/graph"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

// RuleToxicCombination is the stable rule ID for toxic combination findings.
const RuleToxicCombination = "VIG-TOX-001"

var hostEscapeRules = map[string]bool{
	"VIG-POD-001": true, // privileged container
	"VIG-POD-002": true, // hostPID
	"VIG-POD-003": true, // hostNetwork
	"VIG-POD-004": true, // hostIPC
	"VIG-POD-005": true, // hostPath
	"VIG-PSS-001": true, // fails PSS baseline
}

// Input combines exposure and security findings for one workload.
type Input struct {
	Ref resource.Ref
	// Exposure is called only for a workload with a compromise factor:
	// it is the expensive part on a large cluster.
	Exposure   func() graph.ExposureReport
	Findings   []security.Finding
	SAFindings []security.Finding
}

// Detect returns one Critical VIG-TOX-001 finding per externally exposed
// workload that also carries at least one severe compromise factor.
func Detect(inputs []Input) []security.Finding {
	var out []security.Finding
	for _, in := range inputs {
		risks := factors(in)
		if len(risks) == 0 {
			continue
		}
		exp := in.Exposure()
		if !exp.External {
			continue
		}
		out = append(out, security.Finding{
			RuleID:   RuleToxicCombination,
			Severity: security.SeverityCritical,
			Target:   in.Ref,
			Title:    "Toxic combination: externally exposed with severe risk",
			Detail:   exp.Summary + " + " + strings.Join(risks, " + "),
			Fix:      "Break the attack chain: restrict external exposure (Ingress/Gateway/NetworkPolicy), patch critical CVEs, remove privileged/host access, and scope the ServiceAccount to least privilege.",
			Source:   security.SourceToxic,
		})
	}
	return out
}

// factors lists what makes a compromise of the workload severe, at most one
// of each family (CVE, host access, ServiceAccount).
func factors(in Input) []string {
	var out []string
	hasCVE, hasPriv := false, false
	for _, f := range in.Findings {
		if !hasCVE && (f.RuleID == "VIG-CVE-001" || (f.Source == "trivy" && f.Severity == security.SeverityCritical)) {
			hasCVE = true
			out = append(out, "Critical CVE ("+f.RuleID+")")
		}
		if !hasPriv && hostEscapeRules[f.RuleID] {
			hasPriv = true
			out = append(out, f.Title+" ("+f.RuleID+")")
		}
	}
	for _, f := range in.SAFindings {
		if strings.HasPrefix(f.RuleID, "VIG-PATH-") ||
			(strings.HasPrefix(f.RuleID, "VIG-RBAC-") && f.Severity >= security.SeverityHigh) {
			return append(out, "Dangerous SA permission ("+f.RuleID+")")
		}
	}
	return out
}
