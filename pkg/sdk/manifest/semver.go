package manifest

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Grammar of versions and constraints, shared with the JSON Schema.
const (
	numID       = `(0|[1-9][0-9]*)`
	preID       = `(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)`
	versionCore = numID + `\.` + numID + `\.` + numID + `(-` + preID + `(\.` + preID + `)*)?`

	// VersionPattern is Semantic Versioning 2.0.0 (build metadata allowed).
	VersionPattern = `^` + versionCore + `(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`

	comparator = `(>=|<=|>|<|=|\^|~)?v?` + versionCore

	// ConstraintPattern is the grammar of the "vigie" field: "*", or
	// comparators (an optional operator among >=, <=, >, <, =, ^ and ~
	// followed by a version without spaces) separated by commas or spaces,
	// all of which must hold. The empty string means any version.
	ConstraintPattern = `^(\s*\*\s*|\s*` + comparator + `((\s*,\s*|\s+)` + comparator + `)*\s*)?$`
)

var (
	versionRE    = regexp.MustCompile(VersionPattern)
	constraintRE = regexp.MustCompile(ConstraintPattern)
	comparatorRE = regexp.MustCompile(`^(>=|<=|>|<|=|\^|~)?v?(` + versionCore + `)$`)
)

// Version is a semantic version.
type Version struct {
	Major, Minor, Patch uint64
	// Pre holds the dot-separated pre-release identifiers ("rc", "1").
	Pre []string
	// Build is the build metadata, ignored in comparisons.
	Build string
}

// ParseVersion parses a semantic version; a leading "v" is accepted
// ("v0.6.0", as produced by git tags).
func ParseVersion(s string) (Version, error) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if !versionRE.MatchString(s) {
		return Version{}, fmt.Errorf("manifest: invalid semantic version %q", s)
	}
	var v Version
	core, build, _ := strings.Cut(s, "+")
	v.Build = build
	core, pre, hasPre := strings.Cut(core, "-")
	if hasPre {
		v.Pre = strings.Split(pre, ".")
	}
	parts := strings.Split(core, ".")
	nums := [3]*uint64{&v.Major, &v.Minor, &v.Patch}
	for i, p := range parts {
		n, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return Version{}, fmt.Errorf("manifest: invalid semantic version %q: %w", s, err)
		}
		*nums[i] = n
	}
	return v, nil
}

// String renders the version.
func (v Version) String() string {
	s := fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
	if len(v.Pre) > 0 {
		s += "-" + strings.Join(v.Pre, ".")
	}
	if v.Build != "" {
		s += "+" + v.Build
	}
	return s
}

// Compare returns -1, 0 or +1 following Semantic Versioning precedence
// (pre-releases sort before the release; build metadata is ignored).
func (v Version) Compare(o Version) int {
	for _, d := range [...][2]uint64{{v.Major, o.Major}, {v.Minor, o.Minor}, {v.Patch, o.Patch}} {
		if d[0] != d[1] {
			if d[0] < d[1] {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(v.Pre) == 0 && len(o.Pre) == 0:
		return 0
	case len(v.Pre) == 0:
		return 1
	case len(o.Pre) == 0:
		return -1
	}
	for i := 0; i < len(v.Pre) && i < len(o.Pre); i++ {
		if c := comparePre(v.Pre[i], o.Pre[i]); c != 0 {
			return c
		}
	}
	switch {
	case len(v.Pre) < len(o.Pre):
		return -1
	case len(v.Pre) > len(o.Pre):
		return 1
	default:
		return 0
	}
}

func comparePre(a, b string) int {
	na, ea := strconv.ParseUint(a, 10, 64)
	nb, eb := strconv.ParseUint(b, 10, 64)
	switch {
	case ea == nil && eb == nil:
		switch {
		case na < nb:
			return -1
		case na > nb:
			return 1
		default:
			return 0
		}
	case ea == nil:
		return -1 // numeric identifiers sort before alphanumeric ones
	case eb == nil:
		return 1
	default:
		return strings.Compare(a, b)
	}
}

// Constraint is a parsed "vigie" field: every comparator must hold.
type Constraint struct {
	raw   string
	terms []term
}

type term struct {
	op string
	v  Version
}

// ParseConstraint parses a constraint such as ">=0.6.0", "^1.2.0",
// ">=0.6.0, <1.0.0", "~0.6.1" or "*". The empty string matches every
// version. Operators:
//
//	=1.2.3 or 1.2.3   exactly
//	>, >=, <, <=      comparison
//	~1.2.3            >=1.2.3 <1.3.0
//	^1.2.3            >=1.2.3 <2.0.0 (^0.6.1: <0.7.0, ^0.0.3: <0.0.4)
//
// Comparison follows Semantic Versioning precedence: "0.6.0-rc.1" does not
// satisfy ">=0.6.0".
func ParseConstraint(s string) (Constraint, error) {
	if !constraintRE.MatchString(s) {
		return Constraint{}, fmt.Errorf("manifest: invalid version constraint %q", s)
	}
	c := Constraint{raw: s}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || trimmed == "*" {
		return c, nil
	}
	fields := strings.FieldsFunc(trimmed, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\f' })
	for _, f := range fields {
		m := comparatorRE.FindStringSubmatch(f)
		if m == nil {
			return Constraint{}, fmt.Errorf("manifest: invalid comparator %q", f)
		}
		v, err := ParseVersion(m[2])
		if err != nil {
			return Constraint{}, err
		}
		op := m[1]
		if op == "" {
			op = "="
		}
		c.terms = append(c.terms, term{op: op, v: v})
	}
	return c, nil
}

// String returns the constraint as written.
func (c Constraint) String() string { return c.raw }

// Allows reports whether v satisfies every comparator.
func (c Constraint) Allows(v Version) bool {
	for _, t := range c.terms {
		if !t.allows(v) {
			return false
		}
	}
	return true
}

func (t term) allows(v Version) bool {
	cmp := v.Compare(t.v)
	switch t.op {
	case "=":
		return cmp == 0
	case ">":
		return cmp > 0
	case ">=":
		return cmp >= 0
	case "<":
		return cmp < 0
	case "<=":
		return cmp <= 0
	case "~":
		return cmp >= 0 && v.Compare(Version{Major: t.v.Major, Minor: t.v.Minor + 1, Pre: []string{"0"}}) < 0
	case "^":
		var upper Version
		switch {
		case t.v.Major > 0:
			upper = Version{Major: t.v.Major + 1}
		case t.v.Minor > 0:
			upper = Version{Minor: t.v.Minor + 1}
		default:
			upper = Version{Patch: t.v.Patch + 1}
		}
		upper.Pre = []string{"0"} // exclude pre-releases of the upper bound
		return cmp >= 0 && v.Compare(upper) < 0
	default:
		return false
	}
}

// CheckVigieVersion reports whether the Vigie version satisfies the
// manifest's "vigie" constraint. It returns an error if either string is
// invalid; hosts built without a release version ("dev") should skip the
// check rather than call it.
func CheckVigieVersion(constraint, vigieVersion string) (bool, error) {
	c, err := ParseConstraint(constraint)
	if err != nil {
		return false, err
	}
	v, err := ParseVersion(vigieVersion)
	if err != nil {
		return false, err
	}
	return c.Allows(v), nil
}
