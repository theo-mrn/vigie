package report

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/theo-mrn/vigie/internal/core/security"
)

type complianceRow struct {
	framework string
	control   string
	match     func(f security.Finding) bool
}

var complianceMapping = []complianceRow{
	{
		framework: "Toxic Combinations",
		control:   "Externally exposed + critical CVE / privileged / dangerous SA",
		match: func(f security.Finding) bool {
			return f.Source == security.SourceToxic || strings.HasPrefix(f.RuleID, "VIG-TOX-")
		},
	},
	{
		framework: "PSS Baseline",
		control:   "Privileged / Host namespaces / HostPath / Unsafe capabilities",
		match: func(f security.Finding) bool {
			return f.RuleID == "VIG-PSS-001" || hasRuleRange(f.RuleID, "VIG-POD-001", "VIG-POD-008")
		},
	},
	{
		framework: "PSS Restricted",
		control:   "Non-root / Seccomp / Drop ALL caps / Privilege escalation",
		match: func(f security.Finding) bool {
			return f.RuleID == "VIG-PSS-002" || hasRuleRange(f.RuleID, "VIG-POD-009", "VIG-POD-016")
		},
	},
	{
		framework: "NSA-CISA §Pod Hardening",
		control:   "Read-only rootfs / Probes / Resources / ServiceAccount tokens",
		match: func(f security.Finding) bool {
			return strings.HasPrefix(f.RuleID, "VIG-POD-") && !hasRuleRange(f.RuleID, "VIG-POD-001", "VIG-POD-016")
		},
	},
	{
		framework: "NSA-CISA §Supply Chain",
		control:   "Image tags, digests, approved registries & CVE scans",
		match: func(f security.Finding) bool {
			return strings.HasPrefix(f.RuleID, "VIG-IMG-") || f.Source == "trivy"
		},
	},
	{
		framework: "NSA-CISA §Network Separation",
		control:   "NetworkPolicies, Ingress TLS, LoadBalancer / NodePort exposure",
		match: func(f security.Finding) bool {
			return strings.HasPrefix(f.RuleID, "VIG-NET-")
		},
	},
	{
		framework: "NSA-CISA §AuthN & AuthZ (RBAC)",
		control:   "Least-privilege RBAC & multi-hop escalation paths",
		match: func(f security.Finding) bool {
			return strings.HasPrefix(f.RuleID, "VIG-RBAC-") || strings.HasPrefix(f.RuleID, "VIG-PATH-")
		},
	},
	{
		framework: "NSA-CISA §Admission Control",
		control:   "Webhooks failurePolicy & ValidatingAdmissionPolicy enforcement",
		match: func(f security.Finding) bool {
			return strings.HasPrefix(f.RuleID, "VIG-ADM-")
		},
	},
	{
		framework: "Policy / Custom CEL",
		control:   "Team CEL rules, Kyverno PolicyReports & Gatekeeper constraints",
		match: func(f security.Finding) bool {
			return f.Source == security.SourceCustom || f.Source == "kyverno" || f.Source == "gatekeeper" || f.Source == "policy-report"
		},
	},
}

func hasRuleRange(id, low, high string) bool {
	return id >= low && id <= high
}

// FormatMarkdown renders a security audit report in Markdown with summary
// counts, PSS / NSA-CISA control mapping, and detailed remediations.
func FormatMarkdown(findings []security.Finding, meta ReportMeta) string {
	sorted := append([]security.Finding(nil), findings...)
	slices.SortFunc(sorted, security.CompareFindings)
	sum := security.Summarize(sorted)

	now := meta.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	scope := meta.Scope
	if scope == "" {
		scope = "scan"
	}

	var b strings.Builder
	b.WriteString("# Vigie Security Audit Report\n\n")
	fmt.Fprintf(&b, "- **Scope:** `%s`\n", scope)
	fmt.Fprintf(&b, "- **Generated:** %s\n", now.UTC().Format(time.RFC3339))
	if meta.ToolVersion != "" {
		fmt.Fprintf(&b, "- **Tool:** Vigie `%s`\n", meta.ToolVersion)
	}
	if !meta.Complete {
		b.WriteString("- **Completeness:** Partial (some cluster lists were still loading)\n")
	}
	if meta.Suppressed > 0 {
		fmt.Fprintf(&b, "- **Baseline suppressed:** %d\n", meta.Suppressed)
	}

	b.WriteString("\n## Summary\n\n")
	b.WriteString("| Critical | High | Medium | Low | Info | Total |\n")
	b.WriteString("| :---: | :---: | :---: | :---: | :---: | :---: |\n")
	fmt.Fprintf(&b, "| %d | %d | %d | %d | %d | %d |\n",
		sum.Count(security.SeverityCritical),
		sum.Count(security.SeverityHigh),
		sum.Count(security.SeverityMedium),
		sum.Count(security.SeverityLow),
		sum.Count(security.SeverityInfo),
		len(sorted))

	b.WriteString("\n## PSS & NSA-CISA Mapping\n\n")
	b.WriteString("| Framework / Section | Focus | Findings | Status |\n")
	b.WriteString("| :--- | :--- | :---: | :---: |\n")
	for _, row := range complianceMapping {
		count := 0
		for _, f := range sorted {
			if row.match(f) {
				count++
			}
		}
		status := "PASS"
		if count > 0 {
			status = "FAIL"
		}
		fmt.Fprintf(&b, "| %s | %s | %d | %s |\n", row.framework, row.control, count, status)
	}

	if len(sorted) == 0 {
		b.WriteString("\n## Findings\n\nNo security findings detected.\n")
		return b.String()
	}

	b.WriteString("\n## Findings\n")
	for _, sev := range security.Severities() {
		var group []security.Finding
		for _, f := range sorted {
			if f.Severity == sev {
				group = append(group, f)
			}
		}
		if len(group) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n### %s (%d)\n", strings.ToUpper(sev.String()), len(group))
		for _, f := range group {
			locText := ""
			if loc, ok := meta.Locations[RefKey(f.Target)]; ok && loc.File != "" {
				if loc.Line > 0 {
					locText = fmt.Sprintf(" (`%s:%d`)", loc.File, loc.Line)
				} else {
					locText = " (`" + loc.File + "`)"
				}
			}
			fmt.Fprintf(&b, "\n#### `%s` — %s\n\n", f.RuleID, f.Title)
			fmt.Fprintf(&b, "- **Target:** `%s`%s\n", f.Target.String(), locText)
			fmt.Fprintf(&b, "- **Source:** `%s`\n", dash(f.Source))
			if f.Detail != "" {
				fmt.Fprintf(&b, "- **Detail:** %s\n", f.Detail)
			}
			if f.Fix != "" {
				b.WriteString("\n```yaml\n")
				b.WriteString(strings.TrimSpace(f.Fix))
				b.WriteString("\n```\n")
			}
		}
	}
	return b.String()
}
