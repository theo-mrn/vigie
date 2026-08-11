package rbac

import (
	"slices"
	"strings"

	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
)

// StandardVerbs returns the Kubernetes API verbs in display order.
func StandardVerbs() []string {
	return []string{"get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"}
}

// Matrix is a resources × verbs view of permissions, shared by the subject
// view and the SelfSubjectRulesReview conversion.
type Matrix struct {
	// Resources has one row per (group, resource, resourceNames), sorted by
	// group then resource. Wildcards are kept as "*".
	Resources []ResourceRow
	// NonResource has one row per non-resource URL ("/metrics", "/healthz*").
	NonResource []NonResourceRow
	// Incomplete is true when the source could not evaluate every rule
	// (SelfSubjectRulesReview with webhook authorizers…): absence of a
	// permission then proves nothing.
	Incomplete bool
	// EvaluationError explains Incomplete, when known.
	EvaluationError string
}

// ResourceRow is the verbs granted on one resource.
type ResourceRow struct {
	Group    string // "" for core, "*" for every group
	Resource string // "pods", "pods/exec", "*", "*/scale"
	// ResourceNames restricts the row to named objects; nil means any.
	ResourceNames []string
	// Verbs are sorted: "*" first, then StandardVerbs order, then others.
	Verbs []string
	// Via lists where the row comes from (bindings → roles), sorted.
	Via []string
}

// Can reports whether the row grants verb (directly or through "*").
func (r ResourceRow) Can(verb string) bool {
	return slices.Contains(r.Verbs, rbacv1.VerbAll) || slices.Contains(r.Verbs, verb)
}

// Name renders the resource as kubectl does: "pods", "deployments.apps", "*.*".
func (r ResourceRow) Name() string {
	if r.Group == "" {
		return r.Resource
	}
	return r.Resource + "." + r.Group
}

// NonResourceRow is the verbs granted on a non-resource URL.
type NonResourceRow struct {
	URL   string
	Verbs []string
	Via   []string
}

// Can reports whether the row grants verb (directly or through "*").
func (r NonResourceRow) Can(verb string) bool {
	return slices.Contains(r.Verbs, rbacv1.VerbAll) || slices.Contains(r.Verbs, verb)
}

// Empty reports whether the matrix grants nothing.
func (m Matrix) Empty() bool { return len(m.Resources) == 0 && len(m.NonResource) == 0 }

// Verbs returns the verb columns to display: StandardVerbs followed by any
// other verb found in the rows (escalate, bind, impersonate, approve…).
func (m Matrix) Verbs() []string {
	cols := StandardVerbs()
	var extra []string
	add := func(vs []string) {
		for _, v := range vs {
			if v != rbacv1.VerbAll && !slices.Contains(cols, v) && !slices.Contains(extra, v) {
				extra = append(extra, v)
			}
		}
	}
	for _, r := range m.Resources {
		add(r.Verbs)
	}
	for _, r := range m.NonResource {
		add(r.Verbs)
	}
	slices.Sort(extra)
	return append(cols, extra...)
}

// Allows reports whether the matrix grants req, with RBAC semantics.
func (m Matrix) Allows(req Request) bool {
	req, err := req.normalize()
	if err != nil {
		return false
	}
	if req.NonResourceURL != "" {
		for _, r := range m.NonResource {
			rule := rbacv1.PolicyRule{Verbs: r.Verbs, NonResourceURLs: []string{r.URL}}
			if RuleAllows(&rule, req) {
				return true
			}
		}
		return false
	}
	for _, r := range m.Resources {
		rule := rbacv1.PolicyRule{
			Verbs: r.Verbs, APIGroups: []string{r.Group}, Resources: []string{r.Resource}, ResourceNames: r.ResourceNames,
		}
		if RuleAllows(&rule, req) {
			return true
		}
	}
	return false
}

// FromSubjectRulesReview converts the status of a (Self)SubjectRulesReview
// into a Matrix. Incomplete and EvaluationError are carried over.
func FromSubjectRulesReview(st authorizationv1.SubjectRulesReviewStatus) Matrix {
	const via = "SelfSubjectRulesReview"
	var b matrixBuilder
	for _, r := range st.ResourceRules {
		b.addRule(r.Verbs, r.APIGroups, r.Resources, r.ResourceNames, nil, via)
	}
	for _, r := range st.NonResourceRules {
		b.addRule(r.Verbs, nil, nil, nil, r.NonResourceURLs, via)
	}
	m := b.build()
	m.Incomplete = st.Incomplete
	m.EvaluationError = st.EvaluationError
	return m
}

// matrixBuilder merges rules into rows.
type matrixBuilder struct {
	rows    map[string]*ResourceRow
	nonRes  map[string]*NonResourceRow
	verbSet map[string]map[string]bool
	viaSet  map[string]map[string]bool
}

func (b *matrixBuilder) init() {
	if b.rows == nil {
		b.rows, b.nonRes = map[string]*ResourceRow{}, map[string]*NonResourceRow{}
		b.verbSet, b.viaSet = map[string]map[string]bool{}, map[string]map[string]bool{}
	}
}

func (b *matrixBuilder) mark(key string, verbs []string, via string) {
	if b.verbSet[key] == nil {
		b.verbSet[key], b.viaSet[key] = map[string]bool{}, map[string]bool{}
	}
	for _, v := range verbs {
		b.verbSet[key][v] = true
	}
	if via != "" {
		b.viaSet[key][via] = true
	}
}

func (b *matrixBuilder) addRule(verbs, groups, resources, names, urls []string, via string) {
	b.init()
	if len(verbs) == 0 {
		return
	}
	var sortedNames []string
	if len(names) > 0 {
		sortedNames = slices.Clone(names)
		slices.Sort(sortedNames)
		sortedNames = slices.Compact(sortedNames)
	}
	for _, g := range groups {
		for _, r := range resources {
			key := "r\x00" + g + "\x00" + r + "\x00" + strings.Join(sortedNames, ",")
			if _, ok := b.rows[key]; !ok {
				b.rows[key] = &ResourceRow{Group: g, Resource: r, ResourceNames: sortedNames}
			}
			b.mark(key, verbs, via)
		}
	}
	for _, u := range urls {
		key := "n\x00" + u
		if _, ok := b.nonRes[key]; !ok {
			b.nonRes[key] = &NonResourceRow{URL: u}
		}
		b.mark(key, verbs, via)
	}
}

func (b *matrixBuilder) build() Matrix {
	var m Matrix
	for key, row := range b.rows {
		row.Verbs, row.Via = sortVerbs(b.verbSet[key]), sortedSet(b.viaSet[key])
		m.Resources = append(m.Resources, *row)
	}
	for key, row := range b.nonRes {
		row.Verbs, row.Via = sortVerbs(b.verbSet[key]), sortedSet(b.viaSet[key])
		m.NonResource = append(m.NonResource, *row)
	}
	slices.SortFunc(m.Resources, func(x, y ResourceRow) int {
		if c := strings.Compare(x.Group, y.Group); c != 0 {
			return c
		}
		if c := strings.Compare(x.Resource, y.Resource); c != 0 {
			return c
		}
		return strings.Compare(strings.Join(x.ResourceNames, ","), strings.Join(y.ResourceNames, ","))
	})
	slices.SortFunc(m.NonResource, func(x, y NonResourceRow) int { return strings.Compare(x.URL, y.URL) })
	return m
}

func sortVerbs(set map[string]bool) []string {
	std := StandardVerbs()
	out := make([]string, 0, len(set))
	if set[rbacv1.VerbAll] {
		out = append(out, rbacv1.VerbAll)
	}
	for _, v := range std {
		if set[v] {
			out = append(out, v)
		}
	}
	var extra []string
	for v := range set {
		if v != rbacv1.VerbAll && !slices.Contains(std, v) {
			extra = append(extra, v)
		}
	}
	slices.Sort(extra)
	return append(out, extra...)
}

func sortedSet(set map[string]bool) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for v := range set {
		out = append(out, v)
	}
	slices.Sort(out)
	return out
}
