// Package report aggregates, filters, baselines and formats Vigie security
// findings for terminal tables, JSON, SARIF 2.1.0, and Markdown audit reports
// (with PSS and NSA-CISA mapping), and evaluates local Kubernetes manifests
// offline using the exact same posture, CEL and RBAC engines as the TUI.
package report

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

// Location records the source file and 1-based line number of a manifest object.
type Location struct {
	File string
	Line int
}

// RefKey returns the lookup key used to associate a finding target with a Location.
func RefKey(r resource.Ref) string {
	return r.Kind + "\x00" + r.Namespace + "\x00" + r.Name
}

// ReportMeta carries report-level metadata shared by all formatters.
type ReportMeta struct {
	Scope       string
	ToolVersion string
	Complete    bool
	Suppressed  int
	Now         time.Time
	Locations   map[string]Location
}

// ParseFailOn parses the --fail-on flag. ok is false for "never".
func ParseFailOn(s string) (sev security.Severity, ok bool, err error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "never":
		return 0, false, nil
	case "info":
		return security.SeverityInfo, true, nil
	case "low":
		return security.SeverityLow, true, nil
	case "medium":
		return security.SeverityMedium, true, nil
	case "high":
		return security.SeverityHigh, true, nil
	case "critical":
		return security.SeverityCritical, true, nil
	default:
		return 0, false, fmt.Errorf("--fail-on: want critical, high, medium, low, info or never, got %q", s)
	}
}

// MeetsThreshold reports whether any finding has severity >= minSev.
func MeetsThreshold(findings []security.Finding, minSev security.Severity) bool {
	for i := range findings {
		if findings[i].Severity >= minSev {
			return true
		}
	}
	return false
}

// FilterFindings drops findings matching ignoreRules or targeting excludeNamespaces.
func FilterFindings(findings []security.Finding, ignoreRules, excludeNamespaces []string) []security.Finding {
	if len(ignoreRules) == 0 && len(excludeNamespaces) == 0 {
		return findings
	}
	ignored := make(map[string]bool, len(ignoreRules))
	for _, r := range ignoreRules {
		if r = strings.TrimSpace(r); r != "" {
			ignored[r] = true
		}
	}
	exclNS := make(map[string]bool, len(excludeNamespaces))
	for _, ns := range excludeNamespaces {
		if ns = strings.TrimSpace(ns); ns != "" {
			exclNS[ns] = true
		}
	}
	out := make([]security.Finding, 0, len(findings))
	for _, f := range findings {
		if ignored[f.RuleID] {
			continue
		}
		ns := f.Target.Namespace
		if f.Target.Kind == resource.Namespaces.ID() {
			ns = f.Target.Name
		}
		if ns != "" && exclNS[ns] {
			continue
		}
		out = append(out, f)
	}
	return out
}

// FormatTable renders findings as an aligned terminal table.
func FormatTable(findings []security.Finding, meta ReportMeta) string {
	scope := meta.Scope
	if scope == "" {
		scope = "scan"
	}
	var b strings.Builder
	if len(findings) == 0 {
		fmt.Fprintf(&b, "✓ No security findings in %s", scope)
		if meta.Suppressed > 0 {
			fmt.Fprintf(&b, " (%d suppressed by baseline)", meta.Suppressed)
		}
		b.WriteByte('\n')
		if !meta.Complete {
			b.WriteString("note: some lists were still loading: the report may be incomplete\n")
		}
		return b.String()
	}

	sorted := append([]security.Finding(nil), findings...)
	slices.SortFunc(sorted, security.CompareFindings)

	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SEVERITY\tRULE\tSOURCE\tTARGET\tTITLE")
	for _, f := range sorted {
		target := f.Target.String()
		if loc, ok := meta.Locations[RefKey(f.Target)]; ok && loc.File != "" {
			if loc.Line > 0 {
				target = fmt.Sprintf("%s (%s:%d)", target, loc.File, loc.Line)
			} else {
				target = fmt.Sprintf("%s (%s)", target, loc.File)
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
			strings.ToUpper(f.Severity.String()), f.RuleID, dash(f.Source), target, f.Title)
	}
	_ = tw.Flush()

	sum := security.Summarize(sorted)
	fmt.Fprintf(&b, "\n%d critical, %d high, %d medium, %d low, %d info in %s",
		sum.Count(security.SeverityCritical),
		sum.Count(security.SeverityHigh),
		sum.Count(security.SeverityMedium),
		sum.Count(security.SeverityLow),
		sum.Count(security.SeverityInfo),
		scope)
	if meta.Suppressed > 0 {
		fmt.Fprintf(&b, " (%d suppressed by baseline)", meta.Suppressed)
	}
	b.WriteByte('\n')
	if !meta.Complete {
		b.WriteString("note: some lists were still loading: the report may be incomplete\n")
	}
	return b.String()
}

type jsonSummary struct {
	Critical   int `json:"critical"`
	High       int `json:"high"`
	Medium     int `json:"medium"`
	Low        int `json:"low"`
	Info       int `json:"info"`
	Total      int `json:"total"`
	Suppressed int `json:"suppressed,omitempty"`
}

type jsonFinding struct {
	RuleID      string `json:"ruleId"`
	Severity    string `json:"severity"`
	Source      string `json:"source"`
	Kind        string `json:"kind"`
	Namespace   string `json:"namespace,omitempty"`
	Name        string `json:"name"`
	Title       string `json:"title"`
	Detail      string `json:"detail,omitempty"`
	Fix         string `json:"fix,omitempty"`
	File        string `json:"file,omitempty"`
	Line        int    `json:"line,omitempty"`
	Fingerprint string `json:"fingerprint"`
}

// FormatJSON renders findings as pretty-printed JSON.
func FormatJSON(findings []security.Finding, meta ReportMeta) ([]byte, error) {
	sorted := append([]security.Finding(nil), findings...)
	slices.SortFunc(sorted, security.CompareFindings)
	sum := security.Summarize(sorted)

	doc := struct {
		Scope    string        `json:"scope"`
		Complete bool          `json:"complete"`
		Summary  jsonSummary   `json:"summary"`
		Findings []jsonFinding `json:"findings"`
	}{
		Scope:    meta.Scope,
		Complete: meta.Complete,
		Summary: jsonSummary{
			Critical:   sum.Count(security.SeverityCritical),
			High:       sum.Count(security.SeverityHigh),
			Medium:     sum.Count(security.SeverityMedium),
			Low:        sum.Count(security.SeverityLow),
			Info:       sum.Count(security.SeverityInfo),
			Total:      len(sorted),
			Suppressed: meta.Suppressed,
		},
		Findings: make([]jsonFinding, 0, len(sorted)),
	}
	for _, f := range sorted {
		jf := jsonFinding{
			RuleID:      f.RuleID,
			Severity:    f.Severity.String(),
			Source:      f.Source,
			Kind:        f.Target.Kind,
			Namespace:   f.Target.Namespace,
			Name:        f.Target.Name,
			Title:       f.Title,
			Detail:      f.Detail,
			Fix:         f.Fix,
			Fingerprint: Fingerprint(f),
		}
		if loc, ok := meta.Locations[RefKey(f.Target)]; ok {
			jf.File = loc.File
			jf.Line = loc.Line
		}
		doc.Findings = append(doc.Findings, jf)
	}
	return json.MarshalIndent(doc, "", "  ")
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
