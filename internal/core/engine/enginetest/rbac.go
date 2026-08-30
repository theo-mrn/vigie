package enginetest

import (
	"context"
	"errors"
	"fmt"
	"strings"

	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/core/security/rbac"
)

// ErrRBACForbidden is returned (wrapping engine.ErrRBACForbidden) by WhoCan
// and SubjectPermissions in contexts where the RBAC objects are not
// readable (the prod context of the seed).
var ErrRBACForbidden = fmt.Errorf("list clusterrolebindings: %w", engine.ErrRBACForbidden)

func rule(verbs, groups, resources []string) rbacv1.PolicyRule {
	return rbacv1.PolicyRule{Verbs: verbs, APIGroups: groups, Resources: resources}
}

func meta(ns, name string) metav1.ObjectMeta { return metav1.ObjectMeta{Namespace: ns, Name: name} }

func sa(ns, name string) rbacv1.Subject {
	return rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: ns, Name: name}
}

func group(name string) rbacv1.Subject {
	return rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: name}
}

func user(name string) rbacv1.Subject {
	return rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: name}
}

func clusterRoleRef(name string) rbacv1.RoleRef {
	return rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name}
}

func roleRef(name string) rbacv1.RoleRef {
	return rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}
}

// devRBAC is the RBAC state of the dev contexts: a CI deployer with
// cluster-admin, an app reading its secrets, developers and on-call groups.
func devRBAC() rbac.Snapshot {
	all := []string{"*"}
	read := []string{"get", "list", "watch"}
	return rbac.Snapshot{
		ClusterRoles: []*rbacv1.ClusterRole{
			{ObjectMeta: meta("", "cluster-admin"), Rules: []rbacv1.PolicyRule{rule(all, all, all), {Verbs: all, NonResourceURLs: all}}},
			{ObjectMeta: meta("", "view"), Rules: []rbacv1.PolicyRule{
				rule(read, []string{""}, []string{"pods", "pods/log", "services", "configmaps", "events", "endpoints", "persistentvolumeclaims"}),
				rule(read, []string{"apps"}, []string{"deployments", "statefulsets", "daemonsets", "replicasets"}),
				rule(read, []string{"batch"}, []string{"jobs", "cronjobs"}),
			}},
			{ObjectMeta: meta("", "edit"), Rules: []rbacv1.PolicyRule{
				rule([]string{"get", "list", "watch", "create", "update", "patch", "delete"}, []string{""}, []string{"pods", "services", "configmaps", "secrets", "persistentvolumeclaims"}),
				rule([]string{"create"}, []string{""}, []string{"pods/exec", "pods/portforward"}),
				rule([]string{"get", "list", "watch", "create", "update", "patch", "delete"}, []string{"apps"}, []string{"deployments", "statefulsets", "deployments/scale"}),
			}},
			{ObjectMeta: meta("", "node-proxy"), Rules: []rbacv1.PolicyRule{rule([]string{"get", "create"}, []string{""}, []string{"nodes/proxy"})}},
		},
		Roles: []*rbacv1.Role{
			{ObjectMeta: meta("payments", "secret-reader"), Rules: []rbacv1.PolicyRule{rule([]string{"get", "list"}, []string{""}, []string{"secrets"})}},
			{ObjectMeta: meta("monitoring", "grafana-config"), Rules: []rbacv1.PolicyRule{rule(read, []string{""}, []string{"configmaps"})}},
		},
		ClusterRoleBindings: []*rbacv1.ClusterRoleBinding{
			{ObjectMeta: meta("", "ci-deployer-admin"), RoleRef: clusterRoleRef("cluster-admin"), Subjects: []rbacv1.Subject{sa("kube-system", "ci-deployer")}},
			{ObjectMeta: meta("", "oncall-view"), RoleRef: clusterRoleRef("view"), Subjects: []rbacv1.Subject{group("oncall")}},
			{ObjectMeta: meta("", "prometheus-node-proxy"), RoleRef: clusterRoleRef("node-proxy"), Subjects: []rbacv1.Subject{sa("monitoring", "prometheus")}},
			{ObjectMeta: meta("", "kind-admin"), RoleRef: clusterRoleRef("cluster-admin"), Subjects: []rbacv1.Subject{user("kind-vigie")}},
		},
		RoleBindings: []*rbacv1.RoleBinding{
			{ObjectMeta: meta("payments", "api-secrets"), RoleRef: roleRef("secret-reader"), Subjects: []rbacv1.Subject{sa("payments", "api")}},
			{ObjectMeta: meta("payments", "devs-edit"), RoleRef: clusterRoleRef("edit"), Subjects: []rbacv1.Subject{group("payments-devs"), user("theo@staging")}},
			{ObjectMeta: meta("checkout", "devs-edit"), RoleRef: clusterRoleRef("edit"), Subjects: []rbacv1.Subject{group("checkout-devs")}},
			{ObjectMeta: meta("monitoring", "grafana-config"), RoleRef: roleRef("grafana-config"), Subjects: []rbacv1.Subject{sa("monitoring", "grafana")}},
			{ObjectMeta: meta("payments", "worker-view"), RoleRef: clusterRoleRef("view"), Subjects: []rbacv1.Subject{sa("payments", "worker")}},
		},
	}
}

// devRules is the SelfSubjectRulesReview of the dev user: a developer of
// the payments team, read-only elsewhere.
func devRules(namespace string) authorizationv1.SubjectRulesReviewStatus {
	rr := func(verbs, groups, resources []string) authorizationv1.ResourceRule {
		return authorizationv1.ResourceRule{Verbs: verbs, APIGroups: groups, Resources: resources}
	}
	read := []string{"get", "list", "watch"}
	st := authorizationv1.SubjectRulesReviewStatus{
		ResourceRules: []authorizationv1.ResourceRule{
			rr([]string{"create"}, []string{"authorization.k8s.io"}, []string{"selfsubjectaccessreviews", "selfsubjectrulesreviews"}),
			rr(read, []string{""}, []string{"namespaces"}),
		},
		NonResourceRules: []authorizationv1.NonResourceRule{
			{Verbs: []string{"get"}, NonResourceURLs: []string{"/healthz", "/livez", "/readyz", "/version", "/api", "/api/*", "/apis", "/apis/*"}},
		},
	}
	switch namespace {
	case "payments", "checkout":
		st.ResourceRules = append(st.ResourceRules,
			rr([]string{"get", "list", "watch", "delete"}, []string{""}, []string{"pods"}),
			rr([]string{"get"}, []string{""}, []string{"pods/log"}),
			rr([]string{"create"}, []string{""}, []string{"pods/exec", "pods/portforward"}),
			rr(read, []string{""}, []string{"services", "configmaps", "events", "endpoints"}),
			rr([]string{"list"}, []string{""}, []string{"secrets"}),
			rr([]string{"get", "list", "watch", "update", "patch"}, []string{"apps"}, []string{"deployments", "statefulsets"}),
			rr([]string{"update", "patch"}, []string{"apps"}, []string{"deployments/scale"}),
			rr(read, []string{"batch"}, []string{"jobs", "cronjobs"}),
		)
	case "":
		st.ResourceRules = append(st.ResourceRules,
			rr([]string{"get", "list"}, []string{""}, []string{"nodes"}),
			rr(read, []string{"apiextensions.k8s.io"}, []string{"customresourcedefinitions"}),
		)
	default:
		st.ResourceRules = append(st.ResourceRules,
			rr(read, []string{""}, []string{"pods", "pods/log", "services", "events"}),
			rr(read, []string{"apps"}, []string{"deployments"}),
		)
	}
	return st
}

// prodRules is read-only and incomplete: a webhook authorizer is in play,
// so missing rights prove nothing.
func prodRules(string) authorizationv1.SubjectRulesReviewStatus {
	read := []string{"get", "list", "watch"}
	return authorizationv1.SubjectRulesReviewStatus{
		ResourceRules: []authorizationv1.ResourceRule{
			{Verbs: read, APIGroups: []string{""}, Resources: []string{"pods", "pods/log", "services", "events", "namespaces"}},
			{Verbs: read, APIGroups: []string{"apps"}, Resources: []string{"deployments", "replicasets"}},
		},
		Incomplete:      true,
		EvaluationError: "webhook authorizer (aws-iam-authenticator) does not support rules reviews",
	}
}

// rbacFindings adds the RBAC analysis findings of the seed's dangerous
// bindings to the ServiceAccounts they concern.
func (s *seeder) rbacFindings() {
	if len(s.ds.RBAC.ClusterRoleBindings) == 0 {
		return
	}
	add := func(ns, name, rule string, sev security.Severity, title, detail, fix string) {
		f := finding(resource.ServiceAccounts.ID(), ns, name, rule, sev, title, detail, fix)
		f.Source = security.SourceRBAC
		key := RefKey(resource.ServiceAccounts.ID(), ns, name)
		s.ds.Findings[key] = append(s.ds.Findings[key], f)
	}
	add("kube-system", "ci-deployer", "VIG-RBAC-001", security.SeverityCritical, "cluster-admin (* on *)",
		"ClusterRoleBinding ci-deployer-admin grants ClusterRole cluster-admin: every verb on every resource of the cluster.",
		"Bind a namespaced Role with only the verbs the pipeline needs:\nkind: RoleBinding\nroleRef:\n  kind: ClusterRole\n  name: edit")
	add("payments", "api", "VIG-RBAC-006", security.SeverityMedium, "Can read Secrets",
		"RoleBinding payments/api-secrets → Role secret-reader: get, list secrets in payments.",
		"Restrict the rule to the Secrets the app needs:\nrules:\n  - resources: [\"secrets\"]\n    resourceNames: [\"db-credentials\"]\n    verbs: [\"get\"]")
	add("monitoring", "prometheus", "VIG-RBAC-007", security.SeverityHigh, "nodes/proxy access",
		"ClusterRoleBinding prometheus-node-proxy grants create on nodes/proxy: commands can reach the kubelet API of every node.",
		"Scrape the kubelet through /metrics with a dedicated ClusterRole:\nrules:\n  - nonResourceURLs: [\"/metrics\"]\n    verbs: [\"get\"]")
}

// WhoCan implements engine.Engine.
func (f *Fake) WhoCan(req rbac.Request) ([]rbac.SubjectAccess, error) {
	f.mu.Lock()
	ds := f.dataLocked()
	if ds == nil {
		f.mu.Unlock()
		return nil, fmt.Errorf("who can: %w", errNoData)
	}
	snap, err := ds.RBAC, ds.RBACErr
	f.mu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("who can: %w", err)
	}
	out, err := rbac.NewAnalyzer(snap, rbac.Options{}).WhoCan(req)
	if err != nil {
		return nil, fmt.Errorf("enginetest: %w", err)
	}
	return out, nil
}

// SubjectPermissions implements engine.Engine.
func (f *Fake) SubjectPermissions(s rbac.Subject) (rbac.Permissions, error) {
	f.mu.Lock()
	ds := f.dataLocked()
	if ds == nil {
		f.mu.Unlock()
		return rbac.Permissions{}, fmt.Errorf("permissions of %s: %w", s, errNoData)
	}
	snap, err := ds.RBAC, ds.RBACErr
	f.mu.Unlock()
	if err != nil {
		return rbac.Permissions{}, fmt.Errorf("permissions of %s: %w", s, err)
	}
	return rbac.NewAnalyzer(snap, rbac.Options{}).Permissions(s), nil
}

// MyPermissions implements engine.Engine.
func (f *Fake) MyPermissions(ctx context.Context, namespace string) (rbac.Matrix, error) {
	if err := ctx.Err(); err != nil {
		return rbac.Matrix{}, fmt.Errorf("my permissions: %w", err)
	}
	f.mu.Lock()
	ds := f.dataLocked()
	var rules func(string) authorizationv1.SubjectRulesReviewStatus
	if ds != nil {
		rules = ds.Rules
	}
	f.mu.Unlock()
	if rules == nil {
		return rbac.Matrix{}, fmt.Errorf("my permissions in %q: rules review not available", namespace)
	}
	return rbac.FromSubjectRulesReview(rules(namespace)), nil
}

var errNoData = errors.New("no active session")

// bindings seeds the RoleBinding and ClusterRoleBinding lists from the RBAC
// snapshot, with the details the engine renders: the role, and the
// subjects linked to their permissions (ServiceAccounts to their object,
// Users and Groups to the resource.SubjectUser/SubjectGroup pseudo-kinds).
func (s *seeder) bindings() {
	snap := s.ds.RBAC
	cols := []render.Column{col("name", "NAME", 20, 3), col("role", "ROLE", 18, 2), col("subjects", "SUBJECTS", 16, 2), ageCol()}
	add := func(k resource.Kind, m metav1.ObjectMeta, ref rbacv1.RoleRef, subjects []rbacv1.Subject) {
		var names []string
		var fields []render.Field
		for _, sj := range subjects {
			names = append(names, sj.Name)
			f := render.Field{Key: sj.Kind, Value: sj.Name}
			switch sj.Kind {
			case rbacv1.ServiceAccountKind:
				ns := sj.Namespace
				if ns == "" {
					ns = m.Namespace
				}
				f.Value = ns + "/" + sj.Name
				f.Link = &resource.Ref{Kind: resource.ServiceAccounts.ID(), Namespace: ns, Name: sj.Name}
			case rbacv1.UserKind:
				f.Link = &resource.Ref{Kind: resource.SubjectUser, Name: sj.Name}
			case rbacv1.GroupKind:
				f.Link = &resource.Ref{Kind: resource.SubjectGroup, Name: sj.Name}
			}
			fields = append(fields, f)
		}
		roleKind, roleNS := resource.Roles.ID(), m.Namespace
		if ref.Kind == "ClusterRole" {
			roleKind, roleNS = resource.ClusterRoles.ID(), ""
		}
		h := render.HealthUnknown
		if ref.Name == "cluster-admin" {
			h = render.HealthWarn
		}
		r := s.row(k, m.Namespace, m.Name, 90*day, nil, render.HealthUnknown,
			render.Text(m.Name), render.Cell{Text: ref.Kind + "/" + ref.Name, Health: h}, render.Text(strings.Join(names, ", ")), render.Text(""))
		l := s.list(k, cols)
		l.Objects = append(l.Objects, &Object{Row: r, Details: render.Details{Sections: []render.Section{
			{Title: "Role", Fields: []render.Field{{Key: "Role", Value: ref.Kind + "/" + ref.Name, Health: h,
				Link: &resource.Ref{Kind: roleKind, Namespace: roleNS, Name: ref.Name}}}},
			{Title: "Subjects", Fields: fields},
		}}})
	}
	for _, b := range snap.ClusterRoleBindings {
		add(resource.ClusterRoleBindings, b.ObjectMeta, b.RoleRef, b.Subjects)
	}
	for _, b := range snap.RoleBindings {
		add(resource.RoleBindings, b.ObjectMeta, b.RoleRef, b.Subjects)
	}
}
