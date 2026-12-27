// Package security holds the security findings model shared by posture
// rules, RBAC analysis, image scanning and policy reports (ARCHITECTURE.md §7).
package security

import (
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Severity of a finding.
type Severity int

const (
	SeverityInfo Severity = iota
	SeverityLow
	SeverityMedium
	SeverityHigh
	SeverityCritical
)

// String implements fmt.Stringer.
func (s Severity) String() string {
	switch s {
	case SeverityLow:
		return "low"
	case SeverityMedium:
		return "medium"
	case SeverityHigh:
		return "high"
	case SeverityCritical:
		return "critical"
	default:
		return "info"
	}
}

// Letter is the one-letter abbreviation of the severity, used in compact
// badges: "C", "H", "M", "L", "I".
func (s Severity) Letter() string {
	switch s {
	case SeverityLow:
		return "L"
	case SeverityMedium:
		return "M"
	case SeverityHigh:
		return "H"
	case SeverityCritical:
		return "C"
	default:
		return "I"
	}
}

// Severities returns every severity, most severe first.
func Severities() []Severity {
	return []Severity{SeverityCritical, SeverityHigh, SeverityMedium, SeverityLow, SeverityInfo}
}

// ParseSeverity is the inverse of Severity.String; unknown words give SeverityInfo.
func ParseSeverity(s string) Severity {
	switch s {
	case "low":
		return SeverityLow
	case "medium":
		return SeverityMedium
	case "high":
		return SeverityHigh
	case "critical":
		return SeverityCritical
	default:
		return SeverityInfo
	}
}

// Finding is the result of one security check on one object.
type Finding struct {
	RuleID   string // "VIG-POD-001"
	Severity Severity
	Target   resource.Ref
	Title    string
	Detail   string
	Fix      string // concrete remediation, YAML snippet when possible
	Source   string // "posture", "rbac", "trivy", "kyverno"…
}

// Well-known values of Finding.Source.
const (
	// SourcePosture tags findings produced by the local posture rules.
	SourcePosture = "posture"
	// SourceRBAC tags findings produced by the RBAC analysis.
	SourceRBAC = "rbac"
	// SourceRBACPath tags findings produced by multi-hop RBAC attack path analysis.
	SourceRBACPath = "rbac-path"
	// SourceCustom tags findings produced by user-declared CEL posture rules.
	SourceCustom = "custom"
	// SourceToxic tags critical toxic combinations (externally exposed + severe risk).
	SourceToxic = "toxic"
)

// Rule is a local posture check, evaluated continuously on cached objects.
type Rule interface {
	ID() string
	Title() string
	Severity() Severity
	Source() contrib.Source
	Applies(k resource.Kind) bool
	Check(k resource.Kind, obj runtime.Object) []Finding
}
