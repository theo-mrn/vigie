package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"

	"github.com/theo-mrn/vigie/internal/core/cluster/clustertest"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/core/security/images"
	"github.com/theo-mrn/vigie/internal/core/security/posture"
	"github.com/theo-mrn/vigie/internal/core/security/rbac"
)

const testDigest = "sha256:02bb6f428431fbc2809c5d1b41eab5a68350194fb508869a33cb1af4444c9b11"

// hasPending reports whether a snapshot still has pending cells.
func hasPending(s Snapshot) bool {
	for _, r := range s.Rows {
		for _, c := range r.Cells {
			if c.Pending {
				return true
			}
		}
	}
	return false
}

func secCol(t *testing.T, s Snapshot) int {
	t.Helper()
	i := slices.IndexFunc(s.Columns, func(c render.Column) bool { return c.ID == SecurityColumnID })
	if i < 0 {
		t.Fatalf("no SEC column in %+v", s.Columns)
	}
	return i
}

func secCell(t *testing.T, s Snapshot, name string) render.Cell {
	t.Helper()
	i := secCol(t, s)
	for _, r := range s.Rows {
		if r.Name == name {
			return r.Cells[i]
		}
	}
	t.Fatalf("no row %s in %v", name, names(s.Rows))
	return render.Cell{}
}

func smeta(ns, name, uid string, owner *metav1.OwnerReference) metav1.ObjectMeta {
	m := metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID(uid), ResourceVersion: "1",
		CreationTimestamp: metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))}
	if owner != nil {
		m.OwnerReferences = []metav1.OwnerReference{*owner}
	}
	return m
}

func controller(kind, name, uid string) *metav1.OwnerReference {
	yes := true
	return &metav1.OwnerReference{APIVersion: "apps/v1", Kind: kind, Name: name, UID: types.UID(uid), Controller: &yes}
}

// riskySpec mirrors the payments/risky deployment of testdata/e2e/seed.yaml.
func riskySpec() corev1.PodSpec {
	yes := true
	return corev1.PodSpec{
		HostNetwork: true,
		Containers: []corev1.Container{{
			Name: "risky", Image: "busybox:latest",
			SecurityContext: &corev1.SecurityContext{Privileged: &yes, Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"SYS_ADMIN", "NET_RAW"}}},
			VolumeMounts:    []corev1.VolumeMount{{Name: "host", MountPath: "/host"}},
		}},
		Volumes: []corev1.Volume{{Name: "host", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/var/log"}}}},
	}
}

func secFixtures() []k8sruntime.Object {
	sel := &metav1.LabelSelector{MatchLabels: map[string]string{"app": "risky"}}
	riskyPod := &corev1.Pod{
		ObjectMeta: smeta("payments", "risky-1", "uid-risky-1", controller("ReplicaSet", "risky-rs", "uid-risky-rs")),
		Spec:       riskySpec(),
		Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{
			Name: "risky", Image: "busybox:latest", ImageID: "docker.io/library/busybox@" + testDigest,
		}}},
	}
	standalone := &corev1.Pod{ObjectMeta: smeta("payments", "standalone", "uid-standalone", nil), Spec: riskySpec()}
	return []k8sruntime.Object{
		&corev1.Namespace{ObjectMeta: smeta("", "payments", "uid-ns-payments", nil)},
		&corev1.Namespace{ObjectMeta: smeta("", "tooling", "uid-ns-tooling", nil)},
		&appsv1.Deployment{ObjectMeta: smeta("payments", "risky", "uid-risky", nil), Spec: appsv1.DeploymentSpec{
			Selector: sel, Template: corev1.PodTemplateSpec{Spec: riskySpec()}}},
		&appsv1.ReplicaSet{ObjectMeta: smeta("payments", "risky-rs", "uid-risky-rs", controller("Deployment", "risky", "uid-risky")),
			Spec: appsv1.ReplicaSetSpec{Selector: sel, Template: corev1.PodTemplateSpec{Spec: riskySpec()}}},
		riskyPod, standalone,
		&corev1.Service{ObjectMeta: smeta("payments", "api", "uid-svc-api", nil), Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP}},
		&corev1.Service{ObjectMeta: smeta("payments", "api-public", "uid-svc-public", nil), Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeNodePort, Ports: []corev1.ServicePort{{Port: 80, NodePort: 30080}}}},
		&corev1.ServiceAccount{ObjectMeta: smeta("tooling", "deployer", "uid-sa-deployer", nil)},
		&corev1.ServiceAccount{ObjectMeta: smeta("payments", "default", "uid-sa-default", nil)},
		&rbacv1.ClusterRole{ObjectMeta: smeta("", "cluster-admin", "uid-cr-admin", nil), Rules: []rbacv1.PolicyRule{
			{Verbs: []string{"*"}, APIGroups: []string{"*"}, Resources: []string{"*"}}, {Verbs: []string{"*"}, NonResourceURLs: []string{"*"}}}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: smeta("", "deployer-admin", "uid-crb-deployer", nil),
			Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "deployer", Namespace: "tooling"}},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"}},
		&rbacv1.Role{ObjectMeta: smeta("payments", "secret-reader", "uid-role-sr", nil), Rules: []rbacv1.PolicyRule{
			{Verbs: []string{"get", "list"}, APIGroups: []string{""}, Resources: []string{"secrets"}}}},
		&rbacv1.RoleBinding{ObjectMeta: smeta("payments", "reader-secrets", "uid-rb-reader", nil),
			Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "reader"}},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "secret-reader"}},
	}
}

func secEnv(t *testing.T, mutate func(*Options), cl *clustertest.Cluster) *testEnv {
	t.Helper()
	if cl == nil {
		cl = clustertest.NewCluster(secFixtures(), nil)
	}
	return newEnv(t, func(o *Options) {
		o.Security.RBACDebounce = 10 * time.Millisecond
		o.Security.Trivy.CacheDir = t.TempDir()
		o.Security.Trivy.Binary = filepath.Join(t.TempDir(), "no-trivy")
		if mutate != nil {
			mutate(o)
		}
	}, map[string]*clustertest.Cluster{"alpha": cl})
}

func hasFinding(fs []security.Finding, rule string, target string) bool {
	return slices.ContainsFunc(fs, func(f security.Finding) bool {
		return f.RuleID == rule && (target == "" || f.Target.String() == target)
	})
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitSynced(t *testing.T, e *engine, k resource.Kind, ns string) {
	t.Helper()
	st, _ := e.current()
	eventually(t, k.ID()+" synced", func() bool { return st.sess.Cache().HasSynced(k, ns) })
}

func TestSecurityFindings(t *testing.T) {
	env := secEnv(t, nil, nil)
	e := env.e
	waitSynced(t, e, resource.Deployments, "payments")
	waitSynced(t, e, resource.Services, "payments")
	fs := e.Findings(resource.Ref{Kind: "deployments.apps", Namespace: "payments", Name: "risky"})
	for _, id := range []string{posture.RulePrivileged, posture.RuleHostNetwork, posture.RuleDangerousCaps, posture.RuleHostPath, posture.RuleMutableTag, posture.RulePSSBaseline} {
		if !hasFinding(fs, id, "deployments.apps/payments/risky") {
			t.Errorf("risky: missing %s", id)
		}
	}
	if fs[0].Severity != security.SeverityCritical {
		t.Errorf("not sorted: %+v", fs[0])
	}
	if fs := e.Findings(resource.Ref{Kind: "services", Namespace: "payments", Name: "api-public"}); !hasFinding(fs, posture.RuleNodePort, "") {
		t.Errorf("api-public findings = %+v", fs)
	}
	if fs := e.Findings(resource.Ref{Kind: "services", Namespace: "payments", Name: "nope"}); len(fs) != 0 {
		t.Errorf("unknown object findings = %+v", fs)
	}
	// RBAC findings show on the ServiceAccount once the analysis is built.
	sa := resource.Ref{Kind: "serviceaccounts", Namespace: "tooling", Name: "deployer"}
	eventually(t, "VIG-RBAC-001 on tooling/deployer", func() bool { return hasFinding(e.Findings(sa), rbac.RuleWildcard, "") })
	waitSynced(t, e, resource.Namespaces, "")
	eventually(t, "namespace without NetworkPolicy", func() bool {
		return hasFinding(e.Findings(resource.Ref{Kind: "namespaces", Name: "payments"}), posture.RuleNoNetworkPolicy, "")
	})
}

func TestSecColumnPendingThenFilled(t *testing.T) {
	env := secEnv(t, nil, nil)
	e := env.e
	q := Query{Kind: resource.Services, Namespace: "payments"}
	ch, unsub := e.Subscribe(q)
	defer unsub()
	waitSynced(t, e, resource.Services, "payments")
	drainChanges(ch)
	s := e.List(q)
	i := secCol(t, s)
	if s.Columns[i].Title != "SEC" || s.Columns[i].Source != "builtin" {
		t.Fatalf("column = %+v", s.Columns[i])
	}
	for _, r := range s.Rows {
		if len(r.Cells) != len(s.Columns) || !r.Cells[i].Pending {
			t.Fatalf("row %s: cells %+v", r.Name, r.Cells)
		}
	}
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("no notification after background evaluation")
	}
	s = waitList(t, e, q, func(s Snapshot) bool { return !hasPending(s) })
	if c := secCell(t, s, "api-public"); c.Text != "1M" || c.Health != render.HealthWarn {
		t.Errorf("api-public cell = %+v", c)
	}
	if c := secCell(t, s, "api"); c.Text != SecurityCellOK || !c.Attr.Has(render.AttrMuted) {
		t.Errorf("api cell = %+v", c)
	}
	// Warm: rows (and their decorated cells) are reused.
	s2 := e.List(q)
	if &s2.Rows[0].Cells[0] != &s.Rows[0].Cells[0] {
		t.Error("warm list re-decorated rows")
	}

	pods := waitList(t, e, Query{Kind: resource.Pods, Namespace: "payments"}, func(s Snapshot) bool {
		return s.Synced && len(s.Rows) == 2 && !hasPending(s)
	})
	c := secCell(t, pods, "risky-1")
	if !strings.HasPrefix(c.Text, "2C") || c.Health != render.HealthBad || !c.Attr.Has(render.AttrEmphasis) {
		t.Errorf("risky-1 cell = %+v", c)
	}
	// The SEC column comes before the wide columns.
	pi := secCol(t, pods)
	if pods.Columns[pi-1].Wide || (pi+1 < len(pods.Columns) && !pods.Columns[pi+1].Wide) {
		t.Errorf("SEC column at %d in %+v", pi, pods.Columns)
	}
	// Kinds without rules get no column.
	cm := waitList(t, e, Query{Kind: resource.ConfigMaps, Namespace: "payments"}, synced)
	if slices.ContainsFunc(cm.Columns, func(c render.Column) bool { return c.ID == SecurityColumnID }) {
		t.Error("configmaps got a SEC column")
	}

	// A change re-evaluates the object: pending, then filled again.
	kube := env.clusters["alpha"].Kube
	svc, _ := kube.CoreV1().Services("payments").Get(t.Context(), "api", metav1.GetOptions{})
	svc.ResourceVersion = "2"
	svc.Spec.Type = corev1.ServiceTypeLoadBalancer
	if _, err := kube.CoreV1().Services("payments").Update(t.Context(), svc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitList(t, e, q, func(s Snapshot) bool { c := secCell(t, s, "api"); return !c.Pending && c.Text == "1M" })
}

func TestSecColumnRBACKinds(t *testing.T) {
	env := secEnv(t, nil, nil)
	s := waitList(t, env.e, Query{Kind: resource.ClusterRoleBindings}, func(s Snapshot) bool { return s.Synced && len(s.Rows) == 1 && !hasPending(s) })
	if c := secCell(t, s, "deployer-admin"); !strings.HasPrefix(c.Text, "1C") || c.Health != render.HealthBad {
		t.Errorf("deployer-admin cell = %+v", c)
	}
	sa := waitList(t, env.e, Query{Kind: resource.ServiceAccounts, Namespace: "tooling"}, func(s Snapshot) bool { return s.Synced && len(s.Rows) == 1 && !hasPending(s) })
	if c := secCell(t, sa, "deployer"); !strings.HasPrefix(c.Text, "1C") {
		t.Errorf("deployer cell = %+v", c)
	}
}

func TestRBACWhoCanAndRebuild(t *testing.T) {
	env := secEnv(t, nil, nil)
	e := env.e
	req := rbac.Request{Verb: "get", Resource: "secrets", Namespace: "payments"}
	if _, err := e.WhoCan(req); err != nil && !errors.Is(err, ErrRBACNotSynced) {
		t.Fatalf("early WhoCan err = %v", err)
	}
	subjects := func() []string {
		got, err := e.WhoCan(req)
		if err != nil {
			return nil
		}
		var out []string
		for _, s := range got {
			out = append(out, s.Subject.String())
		}
		return out
	}
	eventually(t, "who can get secrets", func() bool {
		s := subjects()
		return slices.Contains(s, "ServiceAccount tooling/deployer") && slices.Contains(s, "ServiceAccount payments/reader")
	})
	if _, err := e.WhoCan(rbac.Request{}); err == nil {
		t.Fatal("invalid request accepted")
	}
	p, err := e.SubjectPermissions(rbac.ServiceAccount("tooling", "deployer"))
	if err != nil || len(p.Grants) != 1 || p.Grants[0].Binding.Name != "deployer-admin" || !p.ClusterWide().Allows(rbac.Request{Verb: "delete", Resource: "nodes"}) {
		t.Fatalf("permissions = %+v %v", p, err)
	}

	// A new binding is picked up after the (debounced) rebuild.
	crb := &rbacv1.ClusterRoleBinding{ObjectMeta: smeta("", "newbie-admin", "uid-crb-newbie", nil),
		Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "newbie", Namespace: "tooling"}},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"}}
	if _, err := env.clusters["alpha"].Kube.RbacV1().ClusterRoleBindings().Create(t.Context(), crb, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "newbie in who-can", func() bool { return slices.Contains(subjects(), "ServiceAccount tooling/newbie") })
	eventually(t, "newbie findings", func() bool {
		return hasFinding(e.Findings(resource.Ref{Kind: "serviceaccounts", Namespace: "tooling", Name: "newbie"}), rbac.RuleWildcard, "")
	})
}

func TestRBACForbidden(t *testing.T) {
	cl := clustertest.NewCluster(secFixtures(), nil)
	cl.Kube.PrependReactor("list", "clusterroles", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: rbacv1.GroupName, Resource: "clusterroles"}, "", errors.New("rbac"))
	})
	env := secEnv(t, nil, cl)
	eventually(t, "forbidden error", func() bool {
		_, err := env.e.WhoCan(rbac.Request{Verb: "get", Resource: "secrets"})
		return errors.Is(err, ErrRBACForbidden)
	})
	if _, err := env.e.SubjectPermissions(rbac.User("alice")); !errors.Is(err, ErrRBACForbidden) {
		t.Fatalf("permissions err = %v", err)
	}
	s := waitList(t, env.e, Query{Kind: resource.ClusterRoleBindings}, func(s Snapshot) bool { return s.Synced && len(s.Rows) == 1 })
	if c := secCell(t, s, "deployer-admin"); c.Text != SecurityCellUnknown || c.Pending {
		t.Errorf("cell = %+v", c)
	}
}

func TestMyPermissions(t *testing.T) {
	env := secEnv(t, nil, nil)
	m, err := env.e.MyPermissions(t.Context(), "payments")
	if err != nil || !m.Allows(rbac.Request{Verb: "delete", Resource: "pods", Namespace: "payments"}) {
		t.Fatalf("matrix = %+v %v", m, err)
	}
	if _, err := env.e.MyPermissions(t.Context(), AllNamespaces); err != nil {
		t.Fatal(err)
	}
}

func TestSecurityOverviewDedupe(t *testing.T) {
	env := secEnv(t, nil, nil)
	e := env.e
	var rep SecurityReport
	// Volatile rules (no NetworkPolicy…) are re-evaluated shortly after
	// their dependencies sync: wait for their findings too.
	eventually(t, "synced overview", func() bool {
		rep = e.SecurityOverview("payments")
		return rep.Synced && hasFinding(rep.Findings, posture.RuleNoNetworkPolicy, "namespaces/payments")
	})
	if rep.SessionID != 1 || rep.Namespace != "payments" || rep.Summary.Total != len(rep.Findings) {
		t.Fatalf("report = %+v", rep)
	}
	fs := rep.Findings
	if !hasFinding(fs, posture.RulePrivileged, "deployments.apps/payments/risky") {
		t.Error("risky deployment finding missing")
	}
	if hasFinding(fs, posture.RulePrivileged, "pods/payments/risky-1") || hasFinding(fs, posture.RulePrivileged, "replicasets.apps/payments/risky-rs") {
		t.Error("controlled pod/replicaset findings not deduplicated")
	}
	if !hasFinding(fs, posture.RulePrivileged, "pods/payments/standalone") {
		t.Error("standalone pod finding missing")
	}
	if !hasFinding(fs, posture.RuleNodePort, "services/payments/api-public") || !hasFinding(fs, posture.RuleNoNetworkPolicy, "namespaces/payments") {
		t.Errorf("service/namespace findings missing: %v", fs)
	}
	if hasFinding(fs, posture.RuleNoNetworkPolicy, "namespaces/tooling") || hasFinding(fs, rbac.RuleWildcard, "") {
		t.Error("findings outside the namespace")
	}
	if rep.Summary.Count(security.SeverityCritical) < 2 || fs[0].Severity != security.SeverityCritical {
		t.Errorf("summary = %+v", rep.Summary)
	}
	all := e.SecurityOverview(AllNamespaces)
	if !hasFinding(all.Findings, rbac.RuleWildcard, "clusterrolebindings.rbac.authorization.k8s.io/deployer-admin") ||
		!hasFinding(all.Findings, posture.RuleNoNetworkPolicy, "namespaces/tooling") {
		t.Error("cluster overview misses RBAC or namespace findings")
	}
}

func TestSecurityForgetDeleted(t *testing.T) {
	env := secEnv(t, nil, nil)
	e := env.e
	waitList(t, e, Query{Kind: resource.Pods, Namespace: "payments"}, func(s Snapshot) bool { return s.Synced && len(s.Rows) == 2 && !hasPending(s) })
	st, _ := e.current()
	ss := e.sec(st)
	if !ss.waitIdle(5 * time.Second) {
		t.Fatal("workers not idle")
	}
	has := func(uid string) bool { ss.mu.Lock(); defer ss.mu.Unlock(); return ss.entries[types.UID(uid)] != nil }
	if !has("uid-standalone") {
		t.Fatal("standalone not evaluated")
	}
	before := ss.eval.Len()
	if err := env.clusters["alpha"].Kube.CoreV1().Pods("payments").Delete(t.Context(), "standalone", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	waitList(t, e, Query{Kind: resource.Pods, Namespace: "payments"}, func(s Snapshot) bool { return len(s.Rows) == 1 })
	ss.sweep()
	if has("uid-standalone") || ss.eval.Len() != before-1 {
		t.Fatalf("deleted pod still cached (eval %d → %d)", before, ss.eval.Len())
	}
}

// --- images --------------------------------------------------------------------

func vulnReport(name, kind, owner, container string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "aquasecurity.github.io/v1alpha1", "kind": "VulnerabilityReport",
		"metadata": map[string]any{
			"name": name, "namespace": "payments", "uid": "uid-" + name, "resourceVersion": "1",
			"labels": map[string]any{
				images.LabelResourceKind: kind, images.LabelResourceName: owner,
				images.LabelResourceNamespace: "payments", images.LabelContainerName: container,
			},
		},
		"report": map[string]any{
			"registry": map[string]any{"server": "index.docker.io"},
			"artifact": map[string]any{"repository": "library/busybox", "tag": "latest", "digest": testDigest},
			"vulnerabilities": []any{
				map[string]any{"vulnerabilityID": "CVE-2024-0001", "resource": "busybox", "installedVersion": "1.36", "fixedVersion": "1.37", "severity": "CRITICAL", "title": "t"},
				map[string]any{"vulnerabilityID": "CVE-2024-0002", "resource": "libc", "installedVersion": "1", "severity": "HIGH", "title": "t"},
			},
		},
	}}
}

func TestImageReportsTrivyOperator(t *testing.T) {
	crds := []clustertest.CRD{{GVR: images.OperatorGVR, Kind: "VulnerabilityReport", Namespaced: true}}
	cl := clustertest.NewCluster(secFixtures(), crds, vulnReport("replicaset-risky-rs-risky", "ReplicaSet", "risky-rs", "risky"))
	env := secEnv(t, nil, cl)
	e := env.e
	if got := e.Scanner(); got != images.SourceOperator {
		t.Fatalf("scanner = %q", got)
	}
	waitSynced(t, e, resource.Deployments, "payments")
	waitSynced(t, e, resource.ReplicaSets, "payments")
	waitSynced(t, e, resource.Pods, "payments")
	deploy := resource.Ref{Kind: "deployments.apps", Namespace: "payments", Name: "risky"}
	var reps []images.Report
	eventually(t, "operator reports", func() bool { reps = e.ImageReports(deploy); return len(reps) == 1 })
	if r := reps[0]; r.Source != images.SourceOperator || r.Image != "busybox:latest" || r.Container != "risky" || r.Counts[security.SeverityCritical] != 1 {
		t.Fatalf("report = %+v", r)
	}
	pod := resource.Ref{Kind: "pods", Namespace: "payments", Name: "risky-1"}
	if reps := e.ImageReports(pod); len(reps) != 1 {
		t.Fatalf("pod reports = %+v", reps)
	}
	scanned, err := e.ScanImages(t.Context(), deploy)
	if err != nil || len(scanned) != 1 {
		t.Fatalf("scan with operator = %+v %v", scanned, err)
	}
	eventually(t, "CVE finding", func() bool { return hasFinding(e.Findings(deploy), images.RuleVulnerableImage, "") })
	eventually(t, "CVE in overview", func() bool {
		return hasFinding(e.SecurityOverview("payments").Findings, images.RuleVulnerableImage, "deployments.apps/payments/risky")
	})
}

// fakeTrivy writes a shell script standing for trivy: it logs its
// arguments and prints the recorded fixture.
func fakeTrivy(t *testing.T) (bin, log string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake")
	}
	_, file, _, _ := runtime.Caller(0)
	fixture := filepath.Join(filepath.Dir(file), "..", "..", "..", "testdata", "security", "trivy", "alpine-3.18.0.json")
	dir := t.TempDir()
	log = filepath.Join(dir, "calls.log")
	bin = filepath.Join(dir, "trivy")
	script := fmt.Sprintf("#!/bin/sh\necho \"$@\" >> %q\nif [ \"$1\" = \"--version\" ]; then echo 'Version: 1.2.3'; exit 0; fi\ncat %q\n", log, fixture)
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

func TestScanImagesCLI(t *testing.T) {
	bin, log := fakeTrivy(t)
	cacheDir := t.TempDir()
	env := secEnv(t, func(o *Options) {
		o.Security.Trivy.Binary = bin
		o.Security.Trivy.CacheDir = cacheDir
	}, nil)
	e := env.e
	if got := e.Scanner(); got != "trivy" && got != "trivy 1.2.3" {
		t.Fatalf("scanner = %q", got)
	}
	eventually(t, "trivy version", func() bool { return e.Scanner() == "trivy 1.2.3" })
	waitSynced(t, e, resource.Pods, "payments")
	waitSynced(t, e, resource.Deployments, "payments")
	deploy := resource.Ref{Kind: "deployments.apps", Namespace: "payments", Name: "risky"}
	if reps := e.ImageReports(deploy); len(reps) != 0 {
		t.Fatalf("reports before any scan = %+v", reps)
	}
	reps, err := e.ScanImages(t.Context(), deploy)
	if err != nil || len(reps) != 1 {
		t.Fatalf("scan = %+v %v", reps, err)
	}
	r := reps[0]
	if r.Source != images.SourceCLI || r.Digest != testDigest || r.Container != "risky" || r.Counts[security.SeverityCritical] != 2 {
		t.Fatalf("report = %+v", r)
	}
	data, _ := os.ReadFile(log)
	if !strings.Contains(string(data), "image --format json --quiet --scanners vuln -- docker.io/library/busybox@"+testDigest) {
		t.Fatalf("trivy calls = %s", data)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, "sha256-"+strings.TrimPrefix(testDigest, "sha256:")+".json")); err != nil {
		t.Fatalf("no cache file: %v", err)
	}
	// The pod runs the same digest: served from cache, never rescanned.
	pod := resource.Ref{Kind: "pods", Namespace: "payments", Name: "risky-1"}
	if reps := e.ImageReports(pod); len(reps) != 1 || reps[0].Digest != testDigest {
		t.Fatalf("pod reports = %+v", reps)
	}
	if again, _ := os.ReadFile(log); strings.Count(string(again), "image ") != 1 {
		t.Fatalf("rescanned: %s", again)
	}
	if !hasFinding(e.Findings(deploy), images.RuleVulnerableImage, "") {
		t.Error("no CVE finding after scan")
	}
	if !hasFinding(e.SecurityOverview("payments").Findings, images.RuleVulnerableImage, "deployments.apps/payments/risky") {
		t.Error("no CVE finding in overview")
	}
	if _, err := e.ScanImages(t.Context(), resource.Ref{Kind: "services", Namespace: "payments", Name: "api"}); err == nil {
		t.Error("scanned a service")
	}
}

func TestScannerAbsent(t *testing.T) {
	env := secEnv(t, nil, nil)
	if got := env.e.Scanner(); got != "" {
		t.Fatalf("scanner = %q", got)
	}
	waitSynced(t, env.e, resource.Pods, "payments")
	_, err := env.e.ScanImages(t.Context(), resource.Ref{Kind: "pods", Namespace: "payments", Name: "risky-1"})
	if !errors.Is(err, ErrNoScanner) || !errors.Is(err, images.ErrScannerNotFound) {
		t.Fatalf("err = %v", err)
	}
	disabled := secEnv(t, func(o *Options) { o.Security.Trivy.Enabled = images.TrivyDisabled }, nil)
	if got := disabled.e.Scanner(); got != "" {
		t.Fatalf("disabled scanner = %q", got)
	}
}

func TestSecurityOptionsApplied(t *testing.T) {
	env := secEnv(t, func(o *Options) {
		o.Security.DisabledRules = []string{posture.RulePrivileged}
		o.Security.ExcludeNamespaces = []string{"tooling"}
		o.Security.AllowedRegistries = []string{"registry.example.com/"}
	}, nil)
	e := env.e
	waitSynced(t, e, resource.Deployments, "payments")
	fs := e.Findings(resource.Ref{Kind: "deployments.apps", Namespace: "payments", Name: "risky"})
	if hasFinding(fs, posture.RulePrivileged, "") || !hasFinding(fs, posture.RuleRegistry, "") {
		t.Fatalf("findings = %+v", fs)
	}
	waitSynced(t, e, resource.Namespaces, "")
	if fs := e.Findings(resource.Ref{Kind: "namespaces", Name: "tooling"}); len(fs) != 0 {
		t.Fatalf("excluded namespace findings = %+v", fs)
	}
}

// Rebuilding the RBAC analysis wakes up the lists of RBAC objects, not the
// analysis itself: nothing is evaluated again while nothing changes.
func TestSecurityAtRest(t *testing.T) {
	env := secEnv(t, nil, nil)
	e := env.e
	waitList(t, e, Query{Kind: resource.Pods, Namespace: "payments"}, func(s Snapshot) bool { return s.Synced && len(s.Rows) == 2 && !hasPending(s) })
	st, _ := e.current()
	ss, c := e.sec(st), st.sess.Cache()
	sa := resource.Ref{Kind: "serviceaccounts", Namespace: "tooling", Name: "deployer"}
	eventually(t, "the RBAC analysis", func() bool { return hasFinding(e.Findings(sa), rbac.RuleWildcard, "") })
	settled := func() uint64 {
		for {
			n := ss.epoch.Load()
			if time.Sleep(3 * depsDebounce); ss.epoch.Load() == n {
				return n
			}
			if t.Context().Err() != nil || n > 50 {
				t.Fatalf("evaluated again without end (%d times)", n)
			}
		}
	}
	before := settled()
	for _, k := range append([]resource.Kind{resource.ServiceAccounts, resource.NetworkPolicies}, rbacKinds...) {
		c.Notify(k)
	}
	if after := settled(); after != before {
		t.Errorf("redrawing evaluated everything again: %d, then %d", before, after)
	}
	np := &networkingv1.NetworkPolicy{ObjectMeta: smeta("payments", "deny", "uid-np-deny", nil)}
	if _, err := env.clusters["alpha"].Kube.NetworkingV1().NetworkPolicies("payments").Create(t.Context(), np, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a new policy to be noticed", func() bool { return ss.epoch.Load() > before })

	// The findings of one object changed: only that one is evaluated again.
	settled()
	if !ss.waitIdle(5 * time.Second) {
		t.Fatal("workers not idle")
	}
	before = ss.epoch.Load()
	ss.objectsChanged([]types.UID{"uid-standalone", "uid-unknown"})
	ss.mu.Lock()
	for uid, ent := range ss.entries {
		if ent.stale != (uid == "uid-standalone") {
			t.Errorf("%s: stale = %v", uid, ent.stale)
		}
	}
	ss.mu.Unlock()
	if ss.epoch.Load() != before {
		t.Error("everything is evaluated again")
	}
}
