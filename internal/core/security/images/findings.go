package images

import (
	"strconv"
	"strings"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

// RuleVulnerableImage is the rule ID of the findings summarizing the known
// vulnerabilities of an image.
const RuleVulnerableImage = "VIG-CVE-001"

// ReportFindings turns reports into one finding per image with at least one
// Low or more severe vulnerability, targeting target. The severity of a
// finding is the highest severity counted in the report; the title carries
// the counts ("image busybox:latest: 3 critical, 5 high CVEs"). Reports in
// error and reports of the same image and digest seen twice (several
// containers) are reported once.
func ReportFindings(target resource.Ref, reports []Report) []security.Finding {
	var out []security.Finding
	seen := map[string]bool{}
	for i := range reports {
		r := &reports[i]
		if r.Err != "" {
			continue
		}
		sev, ok := r.Highest()
		if !ok || sev < security.SeverityLow {
			continue
		}
		key := r.Image + "|" + r.Digest
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, security.Finding{
			RuleID:   RuleVulnerableImage,
			Severity: sev,
			Target:   target,
			Title:    "image " + r.Image + ": " + r.CountsSummary() + " CVEs",
			Detail:   reportDetail(r),
			Fix:      "# Rebuild or bump the image to a version with the fixes, then roll the workload.\n" + fixHint(r),
			Source:   r.Source,
		})
	}
	security.SortFindings(out)
	return out
}

// maxDetailVulns caps the number of CVEs quoted in a finding detail.
const maxDetailVulns = 5

func reportDetail(r *Report) string {
	var b strings.Builder
	b.WriteString("Container ")
	b.WriteString(r.Container)
	b.WriteString(" runs ")
	b.WriteString(r.Image)
	if r.Digest != "" {
		b.WriteString(" (")
		b.WriteString(r.Digest)
		b.WriteByte(')')
	}
	b.WriteString(" with known vulnerabilities: ")
	b.WriteString(r.CountsSummary())
	b.WriteString(" (source: ")
	b.WriteString(r.Source)
	b.WriteString(").")
	n := 0
	for _, v := range r.Vulns {
		if v.Severity < security.SeverityHigh || n == maxDetailVulns {
			break
		}
		if n == 0 {
			b.WriteString(" Most severe:")
		}
		b.WriteString(" ")
		b.WriteString(v.ID)
		b.WriteString(" (")
		b.WriteString(v.Package)
		if v.Fixed != "" {
			b.WriteString(", fixed in ")
			b.WriteString(v.Fixed)
		}
		b.WriteString(");")
		n++
	}
	return strings.TrimSuffix(b.String(), ";")
}

func fixHint(r *Report) string {
	fixable := 0
	for _, v := range r.Vulns {
		if v.Fixed != "" && v.Severity >= security.SeverityHigh {
			fixable++
		}
	}
	if len(r.Vulns) == 0 {
		return "# See the full report in the Vulnerabilities tab."
	}
	if fixable == 0 {
		return "# No fix is published yet for the critical/high CVEs: consider a smaller base image (distroless, alpine)."
	}
	return "# " + strconv.Itoa(fixable) + " critical/high CVEs have a fixed version: update the affected packages or the base image."
}
