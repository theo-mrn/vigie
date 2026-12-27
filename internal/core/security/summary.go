package security

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// CompareFindings orders findings by severity (most severe first), then rule
// ID, then target (kind/namespace/name), then title. It is a total order
// suitable for slices.SortFunc.
func CompareFindings(a, b Finding) int {
	if c := cmp.Compare(b.Severity, a.Severity); c != 0 {
		return c
	}
	at, bt := a.Source == SourceToxic, b.Source == SourceToxic
	if at != bt {
		if at {
			return -1
		}
		return 1
	}
	if c := strings.Compare(a.RuleID, b.RuleID); c != 0 {
		return c
	}
	if c := compareRefStrings(a.Target, b.Target); c != 0 {
		return c
	}
	return strings.Compare(a.Title, b.Title)
}

// compareRefStrings compares a.String() and b.String() without building the
// strings: sorting tens of thousands of findings must not allocate per
// comparison.
func compareRefStrings(a, b resource.Ref) int {
	// Fast paths: same kind (and namespace), the common case.
	if a.Kind == b.Kind {
		switch {
		case a.Namespace == b.Namespace:
			return strings.Compare(a.Name, b.Name)
		case a.Namespace != "" && b.Namespace != "":
			// "ns1/name1" vs "ns2/name2": decided by the namespaces unless one
			// is a prefix of the other, then by the byte following it.
			if !strings.HasPrefix(a.Namespace, b.Namespace) && !strings.HasPrefix(b.Namespace, a.Namespace) {
				return strings.Compare(a.Namespace, b.Namespace)
			}
		}
	}
	pa, pb := refParts(&a), refParts(&b)
	var i, j, oi, oj int // part index and offset within the part, for a and b
	for {
		for i < len(pa) && oi == len(pa[i]) {
			i, oi = i+1, 0
		}
		for j < len(pb) && oj == len(pb[j]) {
			j, oj = j+1, 0
		}
		switch {
		case i == len(pa) && j == len(pb):
			return 0
		case i == len(pa):
			return -1
		case j == len(pb):
			return 1
		}
		ca, cb := pa[i][oi], pb[j][oj]
		if ca != cb {
			if ca < cb {
				return -1
			}
			return 1
		}
		oi++
		oj++
	}
}

// refParts returns the pieces of r.String().
func refParts(r *resource.Ref) [5]string {
	if r.Namespace == "" {
		return [5]string{r.Kind, "/", r.Name}
	}
	return [5]string{r.Kind, "/", r.Namespace, "/", r.Name}
}

// SortFindings sorts findings in place with CompareFindings (stable).
func SortFindings(fs []Finding) {
	slices.SortStableFunc(fs, CompareFindings)
}

// HighestSeverity returns the highest severity among fs; ok is false when fs
// is empty.
func HighestSeverity(fs []Finding) (sev Severity, ok bool) {
	for i, f := range fs {
		if i == 0 || f.Severity > sev {
			sev = f.Severity
		}
	}
	return sev, len(fs) > 0
}

// FilterMinSeverity returns the findings whose severity is at least min.
func FilterMinSeverity(fs []Finding, minSev Severity) []Finding {
	var out []Finding
	for _, f := range fs {
		if f.Severity >= minSev {
			out = append(out, f)
		}
	}
	return out
}

// Summary counts findings by severity.
type Summary struct {
	Total int
	// Counts is indexed by Severity.
	Counts [SeverityCritical + 1]int
}

// Summarize counts fs by severity.
func Summarize(fs []Finding) Summary {
	var s Summary
	for _, f := range fs {
		s.Add(f.Severity)
	}
	return s
}

// Add counts one finding of severity sev (out-of-range values count as Info).
func (s *Summary) Add(sev Severity) {
	if sev < SeverityInfo || sev > SeverityCritical {
		sev = SeverityInfo
	}
	s.Total++
	s.Counts[sev]++
}

// Merge adds the counts of o to s.
func (s *Summary) Merge(o Summary) {
	s.Total += o.Total
	for i := range s.Counts {
		s.Counts[i] += o.Counts[i]
	}
}

// Count returns the number of findings of exactly this severity.
func (s Summary) Count(sev Severity) int {
	if sev < SeverityInfo || sev > SeverityCritical {
		return 0
	}
	return s.Counts[sev]
}

// AtLeast returns the number of findings of severity sev or higher.
func (s Summary) AtLeast(sev Severity) int {
	n := 0
	for v := max(sev, SeverityInfo); v <= SeverityCritical; v++ {
		n += s.Counts[v]
	}
	return n
}

// Highest returns the highest severity counted; ok is false when empty.
func (s Summary) Highest() (sev Severity, ok bool) {
	for v := SeverityCritical; v >= SeverityInfo; v-- {
		if s.Counts[v] > 0 {
			return v, true
		}
	}
	return SeverityInfo, false
}

// BadgePart is one "count × severity" item of a Badge.
type BadgePart struct {
	Severity Severity
	Count    int
}

// String renders the part as "<count><letter>", e.g. "2C".
func (p BadgePart) String() string { return strconv.Itoa(p.Count) + p.Severity.Letter() }

// Badge is the unstyled data of a compact findings badge for a list row:
// the UI picks colours from Highest and renders the parts.
type Badge struct {
	// Highest is the most severe severity shown; meaningless when Parts is empty.
	Highest Severity
	// Parts lists the non-zero counts, most severe first.
	Parts []BadgePart
}

// Empty reports whether the badge has nothing to show.
func (b Badge) Empty() bool { return len(b.Parts) == 0 }

// String renders the badge as "2C 1H 3M" ("" when empty).
func (b Badge) String() string {
	parts := make([]string, len(b.Parts))
	for i, p := range b.Parts {
		parts[i] = p.String()
	}
	return strings.Join(parts, " ")
}

// Badge returns the badge data for severities Low and above (Info findings
// are counted in the Summary but not shown on rows).
func (s Summary) Badge() Badge { return s.BadgeAtLeast(SeverityLow) }

// BadgeAtLeast returns the badge data for severities minSev and above.
func (s Summary) BadgeAtLeast(minSev Severity) Badge {
	var b Badge
	for _, sev := range Severities() {
		if sev < minSev || s.Count(sev) == 0 {
			continue
		}
		if len(b.Parts) == 0 {
			b.Highest = sev
		}
		b.Parts = append(b.Parts, BadgePart{Severity: sev, Count: s.Count(sev)})
	}
	return b
}
