package rbac_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/core/security/internal/fixture"
	"github.com/theo-mrn/vigie/internal/core/security/rbac"
)

func loadSnapshot(t testing.TB) rbac.Snapshot {
	t.Helper()
	var objs []runtime.Object
	for _, o := range fixture.Load(t, "testdata/security/rbac/cluster.yaml") {
		objs = append(objs, o.Obj)
	}
	snap, err := rbac.SnapshotFromObjects(objs...)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func analyzer(t testing.TB) *rbac.Analyzer {
	t.Helper()
	return rbac.NewAnalyzer(loadSnapshot(t), rbac.Options{})
}

func subjectNames(sas []rbac.SubjectAccess) []string {
	out := make([]string, len(sas))
	for i, s := range sas {
		out[i] = s.Subject.String()
	}
	return out
}

func TestWhoCan(t *testing.T) {
	a := analyzer(t)
	const (
		deployer = "ServiceAccount tooling/deployer"
		masters  = "Group system:masters"
	)
	tests := []struct {
		name string
		req  rbac.Request
		want []string
	}{
		{"get secrets in payments: wildcards and SA namespace group, resourceNames rule excluded",
			rbac.Request{Verb: "get", Resource: "secrets", Namespace: "payments"},
			[]string{deployer, "Group payments-admins", masters, "Group system:serviceaccounts:payments"}},
		{"get a named secret: resourceNames rule applies",
			rbac.Request{Verb: "get", Resource: "secrets", Name: "app-config", Namespace: "payments"},
			[]string{"ServiceAccount payments/api", deployer, "Group payments-admins", masters, "Group system:serviceaccounts:payments"}},
		{"list secrets: resourceNames never match a list",
			rbac.Request{Verb: "list", Resource: "secrets", Namespace: "payments"},
			[]string{deployer, "Group payments-admins", masters, "Group system:serviceaccounts:payments"}},
		{"RoleBindings do not leak to other namespaces",
			rbac.Request{Verb: "get", Resource: "secrets", Namespace: "tooling"},
			[]string{deployer, masters}},
		{"exec subresource via combined resource",
			rbac.Request{Verb: "create", Resource: "pods/exec", Namespace: "payments"},
			[]string{deployer, "User alice", "User system:serviceaccount:tooling:legacy", "Group payments-admins", masters}},
		{"exec subresource via Subresource field, other namespace",
			rbac.Request{Verb: "create", Resource: "pods", Subresource: "exec", Namespace: "tooling"},
			[]string{deployer, "User system:serviceaccount:tooling:legacy", masters}},
		{"pods permission does not grant pods/exec",
			rbac.Request{Verb: "get", Resource: "pods/log", Namespace: "payments"},
			[]string{deployer, "Group payments-admins", masters}},
		{"cluster-wide list only through ClusterRoleBindings, aggregation resolved",
			rbac.Request{Verb: "list", Resource: "pods"},
			[]string{"ServiceAccount monitoring/prometheus", deployer, "User system:serviceaccount:tooling:legacy", "Group system:authenticated", masters}},
		{"transitive aggregation",
			rbac.Request{Verb: "list", Resource: "services"},
			[]string{"ServiceAccount monitoring/prometheus", deployer, "User system:anonymous", masters}},
		{"*/scale matches any scale subresource of the group",
			rbac.Request{Verb: "update", Group: "apps", Resource: "deployments/scale", Namespace: "tooling"},
			[]string{deployer, "User sre", masters}},
		{"*/scale does not match the parent resource",
			rbac.Request{Verb: "update", Group: "apps", Resource: "deployments", Namespace: "tooling"},
			[]string{deployer, masters}},
		{"group must match",
			rbac.Request{Verb: "update", Group: "extensions", Resource: "deployments/scale", Namespace: "tooling"},
			[]string{deployer, masters}},
		{"Role in binding namespace; SA namespace defaulted to the binding's",
			rbac.Request{Verb: "create", Group: "apps", Resource: "deployments", Namespace: "payments"},
			[]string{"ServiceAccount payments/builder", "ServiceAccount tooling/ci", deployer, "Group payments-admins", masters}},
		{"non-resource URL with prefix wildcard",
			rbac.Request{Verb: "get", NonResourceURL: "/debug/pprof"},
			[]string{deployer, masters, "Group system:serviceaccounts"}},
		{"missing role grants nothing",
			rbac.Request{Verb: "get", Resource: "configmaps", Namespace: "x"},
			[]string{deployer, masters}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := a.WhoCan(tt.req)
			if err != nil {
				t.Fatal(err)
			}
			if names := subjectNames(got); !slices.Equal(names, tt.want) {
				t.Fatalf("WhoCan(%s)\n got %v\nwant %v", tt.req, names, tt.want)
			}
			for _, sa := range got {
				if len(sa.Via) == 0 || sa.Via[0].Binding.Name == "" || len(sa.Via[0].Rule.Verbs) == 0 {
					t.Errorf("%s: incomplete via %+v", sa.Subject, sa.Via)
				}
			}
		})
	}
	got, _ := a.WhoCan(rbac.Request{Verb: "get", Resource: "secrets", Namespace: "payments"})
	if v := got[0].Via[0]; v.Binding.Kind != "clusterrolebindings.rbac.authorization.k8s.io" || v.Binding.Name != "deployer-admin" ||
		v.Role.Name != "cluster-admin" || v.Namespace != "" || !strings.Contains(v.String(), "ClusterRoleBinding deployer-admin → ClusterRole cluster-admin") {
		t.Errorf("via = %+v", v)
	}
	for _, bad := range []rbac.Request{{Resource: "pods"}, {Verb: "get"}} {
		if _, err := a.WhoCan(bad); !errors.Is(err, rbac.ErrInvalidRequest) {
			t.Errorf("WhoCan(%+v) err = %v", bad, err)
		}
	}
}

func TestCan(t *testing.T) {
	a := analyzer(t)
	secrets := rbac.Request{Verb: "get", Resource: "secrets", Namespace: "payments"}
	tests := []struct {
		name    string
		subject rbac.Subject
		req     rbac.Request
		groups  []string
		want    bool
		via     string // expected MatchedAs name of the first via
	}{
		{"SA via its namespace group", rbac.ServiceAccount("payments", "worker"), secrets, nil, true, "system:serviceaccounts:payments"},
		{"SA of another namespace", rbac.ServiceAccount("tooling", "worker"), secrets, nil, false, ""},
		{"SA user name resolves to the SA", rbac.User("system:serviceaccount:tooling:deployer"), secrets, nil, true, "deployer"},
		{"binding to a SA user name", rbac.ServiceAccount("tooling", "legacy"), rbac.Request{Verb: "create", Resource: "pods/exec", Namespace: "x"}, nil, true, "system:serviceaccount:tooling:legacy"},
		{"every SA reads /metrics", rbac.ServiceAccount("x", "y"), rbac.Request{Verb: "get", NonResourceURL: "/metrics"}, nil, true, "system:serviceaccounts"},
		{"users are not service accounts", rbac.User("alice"), rbac.Request{Verb: "get", NonResourceURL: "/metrics"}, nil, false, ""},
		{"authenticated users inherit system:authenticated", rbac.User("zoe"), rbac.Request{Verb: "watch", Resource: "pods"}, nil, true, "system:authenticated"},
		{"anonymous is not authenticated", rbac.User("system:anonymous"), rbac.Request{Verb: "watch", Resource: "pods"}, nil, false, ""},
		{"extra groups", rbac.User("frank"), rbac.Request{Verb: "delete", Resource: "pods", Namespace: "payments"}, []string{"payments-admins"}, true, "payments-admins"},
		{"group subject", rbac.Group("payments-admins"), rbac.Request{Verb: "delete", Resource: "pods", Namespace: "payments"}, nil, true, "payments-admins"},
		{"group without the right", rbac.Group("payments-admins"), rbac.Request{Verb: "delete", Resource: "pods", Namespace: "tooling"}, nil, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok, vias, err := a.Can(tt.subject, tt.req, tt.groups...)
			if err != nil {
				t.Fatal(err)
			}
			if ok != tt.want {
				t.Fatalf("Can = %v, want %v (%v)", ok, tt.want, vias)
			}
			if ok && vias[0].MatchedAs.Name != tt.via {
				t.Errorf("matched as %+v, want %s", vias[0].MatchedAs, tt.via)
			}
		})
	}
	if _, _, err := a.Can(rbac.User("x"), rbac.Request{}); !errors.Is(err, rbac.ErrInvalidRequest) {
		t.Fatalf("err = %v", err)
	}
}

func row(m rbac.Matrix, group, res string) (rbac.ResourceRow, bool) {
	for _, r := range m.Resources {
		if r.Group == group && r.Resource == res {
			return r, true
		}
	}
	return rbac.ResourceRow{}, false
}

func TestPermissions(t *testing.T) {
	a := analyzer(t)

	prom := a.Permissions(rbac.ServiceAccount("monitoring", "prometheus"))
	if ns := prom.Namespaces(); len(ns) != 0 {
		t.Fatalf("namespaces = %v", ns)
	}
	cw := prom.ClusterWide()
	if r, ok := row(cw, "", "pods"); !ok || !slices.Equal(r.Verbs, []string{"get", "list", "watch"}) || !r.Can("watch") || r.Can("delete") {
		t.Fatalf("pods row = %+v", r)
	}
	if r, ok := row(cw, "", "services"); !ok || !slices.Contains(r.Via, "ClusterRoleBinding monitoring → ClusterRole monitoring") {
		t.Fatalf("services row = %+v", r)
	}
	if len(cw.NonResource) != 2 || !cw.NonResource[0].Can("get") {
		t.Fatalf("non-resource = %+v", cw.NonResource)
	}
	if !cw.Allows(rbac.Request{Verb: "list", Resource: "pods", Namespace: "any"}) || cw.Allows(rbac.Request{Verb: "delete", Resource: "pods"}) {
		t.Fatal("Allows")
	}

	api := a.Permissions(rbac.ServiceAccount("payments", "api"))
	if got := api.Namespaces(); !slices.Equal(got, []string{"payments"}) {
		t.Fatalf("namespaces = %v", got)
	}
	nsm := api.Namespaced("payments")
	if len(nsm.Resources) != 2 || nsm.Resources[0].ResourceNames != nil ||
		!slices.Equal(nsm.Resources[1].ResourceNames, []string{"app-config"}) || nsm.Resources[1].Via[0] != "RoleBinding payments/app-secrets → ClusterRole secret-reader" {
		t.Fatalf("expected an unrestricted (group) and a named secrets row; got %+v", nsm.Resources)
	}
	in := api.In("payments")
	if !in.Allows(rbac.Request{Verb: "get", NonResourceURL: "/metrics"}) || !in.Allows(rbac.Request{Verb: "list", Resource: "pods"}) {
		t.Fatal("In must include cluster-wide grants")
	}
	if !in.Allows(rbac.Request{Verb: "get", Resource: "secrets", Name: "app-config", Namespace: "payments"}) {
		t.Fatal("named secret")
	}
	if api.In("tooling").Allows(rbac.Request{Verb: "get", Resource: "secrets", Name: "app-config", Namespace: "tooling"}) {
		t.Fatal("RoleBinding leaked to tooling")
	}

	admin := a.Permissions(rbac.ServiceAccount("tooling", "deployer"))
	if r, ok := row(admin.ClusterWide(), "*", "*"); !ok || !r.Can("escalate") || r.Name() != "*.*" {
		t.Fatalf("wildcard row = %+v", r)
	}
	verbs := a.Permissions(rbac.User("bob")).ClusterWide().Verbs()
	if !slices.Contains(verbs, "escalate") || !slices.Contains(verbs, "bind") || verbs[0] != "get" {
		t.Fatalf("Verbs = %v", verbs)
	}
	for _, g := range a.Permissions(rbac.User("eve")).Grants {
		if g.Binding.Name == "dangling" {
			t.Fatal("dangling binding must grant nothing")
		}
	}
}

func TestFindings(t *testing.T) {
	a := analyzer(t)
	byBinding := map[string][]string{}
	for _, f := range a.Findings() {
		key := f.Target.Name
		if f.Target.Namespace != "" {
			key = f.Target.Namespace + "/" + key
		}
		byBinding[key] = append(byBinding[key], f.RuleID+"="+f.Severity.String())
		if f.Source != security.SourceRBAC || f.Detail == "" || f.Fix == "" || f.Title == "" {
			t.Errorf("incomplete finding %+v", f)
		}
	}
	want := map[string][]string{
		"deployer-admin":       {"VIG-RBAC-001=critical"},
		"payments/ns-admin":    {"VIG-RBAC-001=high"},
		"escalators":           {"VIG-RBAC-002=critical", "VIG-RBAC-003=critical"},
		"impersonators":        {"VIG-RBAC-004=critical"},
		"payments/exec":        {"VIG-RBAC-005=high"},
		"user-as-sa":           {"VIG-RBAC-005=critical"},
		"payments/ci":          {"VIG-RBAC-006=medium"},
		"payments/builder":     {"VIG-RBAC-006=medium"},
		"payments/all-sa-read": {"VIG-RBAC-007=medium"},
		"payments/app-secrets": {"VIG-RBAC-007=low"},
		"node-proxy":           {"VIG-RBAC-008=critical"},
		"tokens":               {"VIG-RBAC-009=high"},
		"rbac-writer":          {"VIG-RBAC-010=high"},
		"webhooks":             {"VIG-RBAC-011=high"},
		"pv":                   {"VIG-RBAC-012=high"},
		"csr":                  {"VIG-RBAC-013=high"},
		"dangling":             {"VIG-RBAC-014=low"},
		"authenticated-view":   {"VIG-RBAC-015=medium"},
		"metrics":              {"VIG-RBAC-015=medium"},
		"anonymous":            {"VIG-RBAC-015=critical"},
	}
	for b, ids := range want {
		got := byBinding[b]
		slices.Sort(got)
		if !slices.Equal(got, ids) {
			t.Errorf("%s: got %v, want %v", b, got, ids)
		}
	}
	for b := range byBinding {
		if _, ok := want[b]; !ok {
			t.Errorf("unexpected findings on %s: %v", b, byBinding[b])
		}
	}

	// Bootstrap bindings are reported on request.
	all := rbac.NewAnalyzer(loadSnapshot(t), rbac.Options{IncludeBootstrap: true})
	if fs := all.FindingsForRef(resource.Ref{Kind: resource.ClusterRoleBindings.ID(), Name: "system:controller:foo"}); len(fs) != 1 || fs[0].RuleID != rbac.RuleEscalate {
		t.Fatalf("bootstrap findings = %+v", fs)
	}
}

func TestFindingsLookup(t *testing.T) {
	a := analyzer(t)
	fs := a.FindingsFor(rbac.ServiceAccount("tooling", "deployer"))
	ids := map[string]bool{}
	for _, f := range fs {
		ids[f.Target.Name+"/"+f.RuleID] = true
	}
	// Direct binding plus the bindings of its implicit groups.
	for _, k := range []string{"deployer-admin/VIG-RBAC-001", "metrics/VIG-RBAC-015", "authenticated-view/VIG-RBAC-015"} {
		if !ids[k] {
			t.Errorf("missing %s in %v", k, ids)
		}
	}
	if fs[0].RuleID != rbac.RuleWildcard || fs[0].Severity != security.SeverityCritical {
		t.Fatalf("not sorted by severity: %+v", fs[0])
	}
	if !strings.Contains(fs[0].Detail, "ServiceAccount tooling/deployer") {
		t.Errorf("detail must name the subject: %s", fs[0].Detail)
	}

	p := rbac.NewProvider(nil)
	if p.Findings(resource.Ref{Kind: "serviceaccounts", Namespace: "tooling", Name: "deployer"}) != nil || p.AllFindings("") != nil {
		t.Fatal("empty provider")
	}
	p.Update(a)
	if p.Analyzer() != a || p.ID() != "rbac" || p.Source() != "builtin" {
		t.Fatal("provider identity")
	}
	reg := security.NewProviderRegistry()
	if err := reg.Register(p); err != nil {
		t.Fatal(err)
	}
	if got := reg.Findings(resource.Ref{Kind: "serviceaccounts", Namespace: "tooling", Name: "deployer"}); len(got) != len(fs) {
		t.Fatalf("provider SA findings = %d, want %d", len(got), len(fs))
	}
	if got := p.Findings(resource.Ref{Kind: resource.ClusterRoles.ID(), Name: "cluster-admin"}); len(got) != 1 || got[0].Target.Name != "deployer-admin" {
		t.Fatalf("role lookup = %+v", got)
	}
	if got := p.Findings(resource.Ref{Kind: resource.Roles.ID(), Namespace: "payments", Name: "deployer"}); len(got) != 2 {
		t.Fatalf("namespaced role lookup = %+v", got)
	}
	if got := p.Findings(resource.Ref{Kind: "pods", Name: "x"}); got != nil {
		t.Fatal("pods have no RBAC findings")
	}
	for _, f := range p.AllFindings("payments") {
		if f.Target.Namespace != "payments" {
			t.Fatalf("AllFindings(payments) leaked %+v", f.Target)
		}
	}
	if len(reg.AllFindings("")) != len(a.Findings()) {
		t.Fatal("AllFindings")
	}
}

func TestSubject(t *testing.T) {
	sa := rbac.ServiceAccount("tooling", "deployer")
	if sa.Username() != "system:serviceaccount:tooling:deployer" || sa.String() != "ServiceAccount tooling/deployer" {
		t.Fatal(sa)
	}
	if ref, ok := sa.Ref(); !ok || ref.Kind != "serviceaccounts" || ref.Name != "deployer" {
		t.Fatal("Ref")
	}
	if _, ok := rbac.User("a").Ref(); ok {
		t.Fatal("users have no ref")
	}
	if rbac.Group("g").Username() != "" || rbac.Group("system:serviceaccounts:x").Description() != "every ServiceAccount in namespace x" {
		t.Fatal("group")
	}
}

func TestAggregationLoopTerminates(t *testing.T) {
	snap := loadSnapshot(t)
	snap.ClusterRoleBindings = []*rbacv1.ClusterRoleBinding{{
		ObjectMeta: metav1.ObjectMeta{Name: "loop"},
		Subjects:   []rbacv1.Subject{{Kind: "User", Name: "looper"}},
		RoleRef:    rbacv1.RoleRef{Kind: "ClusterRole", Name: "loop-a"},
	}}
	a := rbac.NewAnalyzer(snap, rbac.Options{})
	if p := a.Permissions(rbac.User("looper")); len(p.Grants) != 1 || !p.ClusterWide().Empty() {
		t.Fatalf("aggregation loop must resolve to no rules: %+v", p)
	}
}

func TestFromSubjectRulesReview(t *testing.T) {
	st := authorizationv1.SubjectRulesReviewStatus{
		ResourceRules: []authorizationv1.ResourceRule{
			{Verbs: []string{"get", "list"}, APIGroups: []string{""}, Resources: []string{"pods", "pods/log"}},
			{Verbs: []string{"watch"}, APIGroups: []string{""}, Resources: []string{"pods"}},
			{Verbs: []string{"*"}, APIGroups: []string{"apps"}, Resources: []string{"deployments"}},
			{Verbs: []string{"get"}, APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{"b", "a"}},
		},
		NonResourceRules: []authorizationv1.NonResourceRule{{Verbs: []string{"get"}, NonResourceURLs: []string{"/healthz", "/api/*"}}},
		Incomplete:       true,
		EvaluationError:  "webhook authorizer: unknown",
	}
	m := rbac.FromSubjectRulesReview(st)
	if !m.Incomplete || m.EvaluationError == "" {
		t.Fatal("incomplete not carried")
	}
	if r, ok := row(m, "", "pods"); !ok || !slices.Equal(r.Verbs, []string{"get", "list", "watch"}) || r.Via[0] != "SelfSubjectRulesReview" {
		t.Fatalf("pods = %+v", r)
	}
	if r, ok := row(m, "apps", "deployments"); !ok || r.Verbs[0] != "*" || !r.Can("delete") {
		t.Fatalf("deployments = %+v", r)
	}
	if r, _ := row(m, "", "configmaps"); !slices.Equal(r.ResourceNames, []string{"a", "b"}) {
		t.Fatalf("configmaps = %+v", r)
	}
	tests := []struct {
		req  rbac.Request
		want bool
	}{
		{rbac.Request{Verb: "get", Resource: "pods/log", Namespace: "x"}, true},
		{rbac.Request{Verb: "create", Resource: "pods/exec", Namespace: "x"}, false},
		{rbac.Request{Verb: "patch", Group: "apps", Resource: "deployments", Namespace: "x"}, true},
		{rbac.Request{Verb: "get", Resource: "configmaps", Name: "a", Namespace: "x"}, true},
		{rbac.Request{Verb: "get", Resource: "configmaps", Name: "c", Namespace: "x"}, false},
		{rbac.Request{Verb: "get", NonResourceURL: "/api/v1"}, true},
		{rbac.Request{Verb: "get", NonResourceURL: "/metrics"}, false},
		{rbac.Request{}, false},
	}
	for _, tt := range tests {
		if got := m.Allows(tt.req); got != tt.want {
			t.Errorf("Allows(%s) = %v", tt.req, got)
		}
	}
	if !rbac.FromSubjectRulesReview(authorizationv1.SubjectRulesReviewStatus{}).Empty() {
		t.Fatal("empty review")
	}
}

func TestRuleAllows(t *testing.T) {
	tests := []struct {
		name string
		rule rbacv1.PolicyRule
		req  rbac.Request
		want bool
	}{
		{"exact", rbacv1.PolicyRule{Verbs: []string{"get"}, APIGroups: []string{""}, Resources: []string{"pods"}},
			rbac.Request{Verb: "get", Resource: "pods"}, true},
		{"verb mismatch", rbacv1.PolicyRule{Verbs: []string{"get"}, APIGroups: []string{""}, Resources: []string{"pods"}},
			rbac.Request{Verb: "list", Resource: "pods"}, false},
		{"*/sub", rbacv1.PolicyRule{Verbs: []string{"get"}, APIGroups: []string{""}, Resources: []string{"*/status"}},
			rbac.Request{Verb: "get", Resource: "pods/status"}, true},
		{"res/* is not a wildcard", rbacv1.PolicyRule{Verbs: []string{"get"}, APIGroups: []string{""}, Resources: []string{"pods/*"}},
			rbac.Request{Verb: "get", Resource: "pods/exec"}, false},
		{"resource rule ignores URLs", rbacv1.PolicyRule{Verbs: []string{"get"}, APIGroups: []string{"*"}, Resources: []string{"*"}},
			rbac.Request{Verb: "get", NonResourceURL: "/metrics"}, false},
		{"url exact", rbacv1.PolicyRule{Verbs: []string{"get"}, NonResourceURLs: []string{"/metrics"}},
			rbac.Request{Verb: "get", NonResourceURL: "/metrics"}, true},
		{"url wildcard", rbacv1.PolicyRule{Verbs: []string{"*"}, NonResourceURLs: []string{"*"}},
			rbac.Request{Verb: "post", NonResourceURL: "/anything"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := tt.req
			if req.NonResourceURL == "" {
				req.Subresource = ""
				if res, sub, ok := strings.Cut(req.Resource, "/"); ok {
					req.Resource, req.Subresource = res, sub
				}
			}
			if got := rbac.RuleAllows(&tt.rule, req); got != tt.want {
				t.Fatalf("RuleAllows = %v", got)
			}
		})
	}
}

type fakeLister struct {
	snap rbac.Snapshot
	err  error
}

func (l fakeLister) Roles() ([]*rbacv1.Role, error)               { return l.snap.Roles, l.err }
func (l fakeLister) ClusterRoles() ([]*rbacv1.ClusterRole, error) { return l.snap.ClusterRoles, nil }
func (l fakeLister) RoleBindings() ([]*rbacv1.RoleBinding, error) { return l.snap.RoleBindings, nil }
func (l fakeLister) ClusterRoleBindings() ([]*rbacv1.ClusterRoleBinding, error) {
	return l.snap.ClusterRoleBindings, nil
}

func TestSnapshotSources(t *testing.T) {
	snap := loadSnapshot(t)
	got, err := rbac.SnapshotFrom(fakeLister{snap: snap})
	if err != nil || len(got.ClusterRoleBindings) != len(snap.ClusterRoleBindings) {
		t.Fatalf("SnapshotFrom: %v", err)
	}
	if _, err := rbac.SnapshotFrom(fakeLister{err: errors.New("forbidden")}); err == nil || !strings.Contains(err.Error(), "list roles") {
		t.Fatalf("err = %v", err)
	}
	role := &rbacv1.Role{
		TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "Role"},
		ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "n"},
		Rules:      []rbacv1.PolicyRule{{Verbs: []string{"get"}, APIGroups: []string{""}, Resources: []string{"pods"}}},
	}
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(role)
	if err != nil {
		t.Fatal(err)
	}
	s, err := rbac.SnapshotFromObjects(&unstructured.Unstructured{Object: u}, nil, &rbacv1.ClusterRole{})
	if err != nil || len(s.Roles) != 1 || s.Roles[0].Rules[0].Resources[0] != "pods" || len(s.ClusterRoles) != 1 {
		t.Fatalf("unstructured: %+v %v", s, err)
	}
	// Nil entries are tolerated.
	_ = rbac.NewAnalyzer(rbac.Snapshot{Roles: []*rbacv1.Role{nil}, RoleBindings: []*rbacv1.RoleBinding{nil}}, rbac.Options{})
}

// bigSnapshot builds ~550 RBAC objects over 50 namespaces.
func bigSnapshot() rbac.Snapshot {
	var s rbac.Snapshot
	for i := range 20 {
		s.ClusterRoles = append(s.ClusterRoles, &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("cr-%d", i)},
			Rules: []rbacv1.PolicyRule{
				{Verbs: []string{"get", "list", "watch"}, APIGroups: []string{"", "apps"}, Resources: []string{"pods", "deployments", "configmaps"}},
				{Verbs: []string{"get"}, APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{fmt.Sprintf("s-%d", i)}},
			},
		})
	}
	for i := range 30 {
		s.ClusterRoleBindings = append(s.ClusterRoleBindings, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("crb-%d", i)},
			Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: fmt.Sprintf("ns-%d", i%50), Name: fmt.Sprintf("sa-%d", i)}},
			RoleRef:    rbacv1.RoleRef{Kind: "ClusterRole", Name: fmt.Sprintf("cr-%d", i%20)},
		})
	}
	for i := range 250 {
		ns := fmt.Sprintf("ns-%d", i%50)
		s.Roles = append(s.Roles, &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("role-%d", i), Namespace: ns},
			Rules: []rbacv1.PolicyRule{
				{Verbs: []string{"get", "list"}, APIGroups: []string{""}, Resources: []string{"secrets", "configmaps"}},
				{Verbs: []string{"create", "update", "patch"}, APIGroups: []string{"apps"}, Resources: []string{"deployments"}},
			},
		})
		kind, name := "Role", fmt.Sprintf("role-%d", i)
		if i%5 == 0 {
			kind, name = "ClusterRole", fmt.Sprintf("cr-%d", i%20)
		}
		s.RoleBindings = append(s.RoleBindings, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("rb-%d", i), Namespace: ns},
			Subjects: []rbacv1.Subject{
				{Kind: "ServiceAccount", Name: fmt.Sprintf("app-%d", i)},
				{Kind: "Group", Name: "team-" + ns},
			},
			RoleRef: rbacv1.RoleRef{Kind: kind, Name: name},
		})
	}
	return s
}

func BenchmarkWhoCan(b *testing.B) {
	a := rbac.NewAnalyzer(bigSnapshot(), rbac.Options{})
	req := rbac.Request{Verb: "get", Resource: "secrets", Namespace: "ns-7"}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := a.WhoCan(req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkNewAnalyzer(b *testing.B) {
	snap := bigSnapshot()
	b.ReportAllocs()
	for b.Loop() {
		rbac.NewAnalyzer(snap, rbac.Options{})
	}
}
