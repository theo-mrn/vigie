package rbac_test

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/core/security/rbac"
)

func TestAttackPaths(t *testing.T) {
	snap := rbac.Snapshot{
		ClusterRoles: []*rbacv1.ClusterRole{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster-admin"},
				Rules:      []rbacv1.PolicyRule{{Verbs: []string{"*"}, APIGroups: []string{"*"}, Resources: []string{"*"}}},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Name: "escalator"},
				Rules:      []rbacv1.PolicyRule{{Verbs: []string{"escalate"}, APIGroups: []string{rbacv1.GroupName}, Resources: []string{"roles"}}},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Name: "impersonator"},
				Rules:      []rbacv1.PolicyRule{{Verbs: []string{"impersonate"}, APIGroups: []string{""}, Resources: []string{"users"}}},
			},
		},
		ClusterRoleBindings: []*rbacv1.ClusterRoleBinding{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "admin-sa-binding"},
				Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: "payments", Name: "admin-sa"}},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Name: "esc-binding"},
				Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: "ops", Name: "esc-sa"}},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "escalator"},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Name: "imp-binding"},
				Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, Name: "bob"}},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "impersonator"},
			},
		},
		Roles: []*rbacv1.Role{
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "ci-deployer"},
				Rules: []rbacv1.PolicyRule{
					{Verbs: []string{"create", "patch"}, APIGroups: []string{"apps"}, Resources: []string{"deployments"}},
					{Verbs: []string{"get", "list"}, APIGroups: []string{""}, Resources: []string{"secrets"}},
					{Verbs: []string{"create"}, APIGroups: []string{""}, Resources: []string{"pods/exec"}},
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "isolated", Name: "safe-ci"},
				Rules:      []rbacv1.PolicyRule{{Verbs: []string{"create"}, APIGroups: []string{"apps"}, Resources: []string{"deployments"}}},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "ns-escalator"},
				Rules:      []rbacv1.PolicyRule{{Verbs: []string{"escalate"}, APIGroups: []string{rbacv1.GroupName}, Resources: []string{"roles"}}},
			},
		},
		RoleBindings: []*rbacv1.RoleBinding{
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "ci-rb"},
				Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: "payments", Name: "ci"}},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "ci-deployer"},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "isolated", Name: "safe-ci-rb"},
				Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: "isolated", Name: "ci"}},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "safe-ci"},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "ns-esc-rb"},
				Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: "ops", Name: "esc-ns-sa"}},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "ns-escalator"},
			},
		},
	}

	pods := []*corev1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "ci-runner"},
			Spec:       corev1.PodSpec{ServiceAccountName: "ci"},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "admin-pod"},
			Spec:       corev1.PodSpec{ServiceAccountName: "admin-sa"},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		},
	}

	a := rbac.NewAnalyzer(snap, rbac.Options{})
	paths := a.AttackPaths(pods)
	byKey := map[string]rbac.AttackPath{}
	for _, p := range paths {
		byKey[p.RuleID+"/"+p.Source.String()] = p
	}

	// payments/ci gets workload, secrets, and exec pivot paths to payments/admin-sa.
	for _, tc := range []struct {
		rule string
		want string
	}{
		{rbac.RulePathWorkloadEscalate, "Pod payments/ci-runner → ServiceAccount payments/ci"},
		{rbac.RulePathSecretTokenTheft, "read secrets / mint SA token"},
		{rbac.RulePathExecPivot, "Pod payments/admin-pod → ServiceAccount payments/admin-sa"},
	} {
		p, ok := byKey[tc.rule+"/ServiceAccount payments/ci"]
		if !ok {
			t.Errorf("missing %s for payments/ci; got %+v", tc.rule, paths)
			continue
		}
		if !strings.Contains(p.Detail, tc.want) {
			t.Errorf("%s detail %q missing %q", tc.rule, p.Detail, tc.want)
		}
	}

	// isolated/ci must NOT have a cross-namespace path to payments/admin-sa.
	if _, ok := byKey[rbac.RulePathWorkloadEscalate+"/ServiceAccount isolated/ci"]; ok {
		t.Error("unexpected cross-namespace attack path for isolated/ci")
	}

	// Already cluster-admin SA must not report self-escalation.
	for _, p := range paths {
		if p.Source == rbac.ServiceAccount("payments", "admin-sa") {
			t.Errorf("admin-sa should not report self-escalation: %+v", p)
		}
	}

	// User bob impersonate path.
	if _, ok := byKey[rbac.RulePathImpersonate+"/User bob"]; !ok {
		t.Error("missing VIG-PATH-005 for User bob")
	}
	// Namespaced escalate path.
	if _, ok := byKey[rbac.RulePathRBACEscalate+"/ServiceAccount ops/esc-ns-sa"]; !ok {
		t.Error("missing VIG-PATH-004 for ServiceAccount ops/esc-ns-sa")
	}

	// PathProvider lookups work by SA, Pod, Binding and namespace.
	prov := rbac.NewPathProvider(a, pods)
	if fs := prov.Findings(resource.Ref{Kind: resource.ServiceAccounts.ID(), Namespace: "payments", Name: "ci"}); len(fs) != 3 {
		t.Fatalf("expected 3 path findings on payments/ci SA, got %+v", fs)
	}
	if fs := prov.Findings(resource.Ref{Kind: resource.Pods.ID(), Namespace: "payments", Name: "admin-pod"}); len(fs) != 1 || fs[0].RuleID != rbac.RulePathExecPivot {
		t.Fatalf("expected exec pivot path on admin-pod, got %+v", fs)
	}
	if fs := prov.AllFindings("payments"); len(fs) != 3 || fs[0].Source != security.SourceRBACPath {
		t.Fatalf("expected 3 findings in payments, got %+v", fs)
	}
}
