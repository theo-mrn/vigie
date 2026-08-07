// Package images reports container image vulnerabilities: from Trivy
// Operator VulnerabilityReports when installed (no local scan), or from the
// trivy CLI run on demand, cached on disk by image digest (ARCHITECTURE.md §7.3).
//
// The package is pure apart from the CLI runner (CLI): it never talks to the
// API server. The engine resolves which images an object runs (pod status
// imageID gives the digest) and hands Image values over.
package images

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/theo-mrn/vigie/internal/core/security"
)

// Well-known values of Report.Source (also used as Finding.Source).
const (
	// SourceCLI tags reports produced by the local trivy CLI.
	SourceCLI = "trivy"
	// SourceOperator tags reports read from Trivy Operator VulnerabilityReports.
	SourceOperator = "trivy-operator"
)

// Vulnerability is one CVE affecting an image.
type Vulnerability struct {
	ID        string // CVE-2024-1234
	Package   string
	Installed string
	Fixed     string // "" when no fix is available
	Severity  security.Severity
	Title     string
	URL       string
}

// Report is the scan result of one image.
type Report struct {
	Image     string // as referenced by the pod spec
	Digest    string // resolved digest (from pod status imageID), cache key
	Container string
	Source    string // "trivy" or "trivy-operator"
	Scanned   time.Time
	Counts    map[security.Severity]int
	Vulns     []Vulnerability // sorted by severity desc, then ID
	Err       string          // scan failure, shown instead of results
}

// Total returns the number of vulnerabilities counted in Counts.
func (r *Report) Total() int {
	n := 0
	for _, c := range r.Counts {
		n += c
	}
	return n
}

// Highest returns the most severe severity with a non-zero count; ok is
// false when the report counts nothing.
func (r *Report) Highest() (sev security.Severity, ok bool) {
	for _, s := range security.Severities() {
		if r.Counts[s] > 0 {
			return s, true
		}
	}
	return security.SeverityInfo, false
}

// CountsSummary renders the non-zero counts, most severe first:
// "3 critical, 5 high, 1 medium"; "" when nothing is counted.
func (r *Report) CountsSummary() string {
	var parts []string
	for _, s := range security.Severities() {
		if n := r.Counts[s]; n > 0 {
			parts = append(parts, strconv.Itoa(n)+" "+s.String())
		}
	}
	return strings.Join(parts, ", ")
}

// Image is one container image of a pod or workload, as resolved by the
// engine: the reference of the pod spec and, when a running pod reports it,
// the digest it actually runs.
type Image struct {
	// Container is the container name.
	Container string
	// Image is the image as written in the pod spec ("busybox:latest").
	Image string
	// Digest is the content digest ("sha256:…"), "" when unknown. It is the
	// cache key of CLI scans.
	Digest string
	// Pinned is a pullable reference by digest ("docker.io/library/busybox@sha256:…"),
	// "" when unknown. Scans use it to analyse exactly what runs.
	Pinned string
}

// Key identifies the image content: its digest when known, else its reference.
func (i Image) Key() string {
	if i.Digest != "" {
		return i.Digest
	}
	return i.Image
}

// Target is what a scan analyses: the pinned reference when known, else
// the image reference of the pod spec.
func (i Image) Target() string {
	if i.Pinned != "" {
		return i.Pinned
	}
	return i.Image
}

// ParseImageID extracts the digest and the pinned reference from a
// container status imageID. Accepted forms:
//
//	docker.io/library/busybox@sha256:abc   → sha256:abc, docker.io/library/busybox@sha256:abc
//	docker-pullable://busybox@sha256:abc   → sha256:abc, busybox@sha256:abc
//	sha256:abc (local image ID)            → sha256:abc, ""
func ParseImageID(imageID string) (digest, pinned string) {
	id := strings.TrimSpace(imageID)
	if i := strings.Index(id, "://"); i >= 0 {
		id = id[i+3:]
	}
	if id == "" {
		return "", ""
	}
	if at := strings.LastIndexByte(id, '@'); at >= 0 {
		d := id[at+1:]
		if !validDigest(d) {
			return "", ""
		}
		return d, id
	}
	if validDigest(id) {
		return id, ""
	}
	return "", ""
}

// validDigest reports whether s looks like "<algorithm>:<hex>".
func validDigest(s string) bool {
	alg, hex, ok := strings.Cut(s, ":")
	if !ok || alg == "" || len(hex) < 8 {
		return false
	}
	for _, c := range hex {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	for _, c := range alg {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// SortVulns sorts vulnerabilities by severity (most severe first), then ID,
// then package.
func SortVulns(vs []Vulnerability) {
	slices.SortStableFunc(vs, func(a, b Vulnerability) int {
		if c := cmp.Compare(b.Severity, a.Severity); c != 0 {
			return c
		}
		if c := strings.Compare(a.ID, b.ID); c != 0 {
			return c
		}
		return strings.Compare(a.Package, b.Package)
	})
}

// CountVulns counts vulnerabilities by severity.
func CountVulns(vs []Vulnerability) map[security.Severity]int {
	out := make(map[security.Severity]int, 5)
	for _, v := range vs {
		out[v.Severity]++
	}
	return out
}

// SortReports orders reports by container, then image.
func SortReports(rs []Report) {
	slices.SortStableFunc(rs, func(a, b Report) int {
		if c := strings.Compare(a.Container, b.Container); c != 0 {
			return c
		}
		return strings.Compare(a.Image, b.Image)
	})
}

// parseSeverity maps Trivy severities (CRITICAL, HIGH, MEDIUM, LOW, UNKNOWN)
// to security.Severity; UNKNOWN and anything else give SeverityInfo.
func parseSeverity(s string) security.Severity {
	return security.ParseSeverity(strings.ToLower(strings.TrimSpace(s)))
}
