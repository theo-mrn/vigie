package render

import (
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// links collects every link of a Details, as "kind/ns/name" strings.
func links(d Details) map[string]bool {
	out := map[string]bool{}
	for _, s := range d.Sections {
		for _, f := range s.Fields {
			if f.Link != nil {
				out[f.Link.String()] = true
			}
		}
	}
	return out
}

func section(d Details, title string) *Section {
	for i := range d.Sections {
		if d.Sections[i].Title == title {
			return &d.Sections[i]
		}
	}
	return nil
}

func field(s *Section, key string) *Field {
	if s == nil {
		return nil
	}
	for i := range s.Fields {
		if s.Fields[i].Key == key {
			return &s.Fields[i]
		}
	}
	return nil
}

func TestPodDetails(t *testing.T) {
	f := findFixture(t, loadFixtures(t, "pods.yaml"), "pods", "api-7f9c-x2")
	d := podRenderer{}.Details(f.Obj)
	wantLinks := []string{
		"namespaces/payments",
		"replicasets.apps/payments/api-7f9c",
		"nodes/worker-1",
		"serviceaccounts/payments/api",
		"secrets/payments/ghcr",
		"configmaps/payments/api-config",
		"secrets/payments/api-env",
		"secrets/payments/db",
		"persistentvolumeclaims/payments/data-api-0",
		"secrets/payments/api-tls",
		"configmaps/payments/kube-root-ca.crt",
	}
	got := links(d)
	for _, l := range wantLinks {
		if !got[l] {
			t.Errorf("missing link %s (have %v)", l, got)
		}
	}
	var titles []string
	for _, s := range d.Sections {
		titles = append(titles, s.Title)
	}
	wantTitles := "Metadata,Labels,Status,Conditions,Pod spec,Init container migrate,Sidecar container proxy,Container api,Volumes,Scheduling,Tolerations"
	if strings.Join(titles, ",") != wantTitles {
		t.Errorf("sections = %v", titles)
	}
	if st := field(section(d, "Status"), "Status"); st == nil || st.Value != "Running" || st.Health != HealthOK {
		t.Errorf("status field: %+v", st)
	}
	api := section(d, "Container api")
	checks := map[string]string{
		"Image":            "ghcr.io/acme/api:1.4.2",
		"Ports":            "http 8080/TCP",
		"Requests":         "cpu=100m, memory=128Mi",
		"Limits":           "memory=256Mi",
		"Liveness":         "http-get http://:8080/healthz delay=0s timeout=1s period=10s #success=1 #failure=3",
		"Readiness":        "tcp-socket :http delay=0s timeout=1s period=5s #success=1 #failure=3",
		"Security context": "allowPrivilegeEscalation=false readOnlyRootFilesystem=true drop=ALL",
		"Env DB_PASSWORD":  "secret db/password",
		"Env LOG_LEVEL":    "debug",
		"Env POD_IP":       "field status.podIP",
		"Restarts":         "4",
	}
	for k, want := range checks {
		if fl := field(api, k); fl == nil || fl.Value != want {
			t.Errorf("%s = %+v, want %q", k, fl, want)
		}
	}
	if fl := field(api, "Last state"); fl == nil || !strings.HasPrefix(fl.Value, "OOMKilled (exit code 137)") {
		t.Errorf("last state: %+v", fl)
	}
	if fl := field(api, "Security context"); fl.Health != HealthOK {
		t.Errorf("hardened security context should be OK, got %v", fl.Health)
	}
	if fl := field(section(d, "Metadata"), "Controlled by"); fl == nil || fl.Value != "ReplicaSet/api-7f9c" {
		t.Errorf("owner: %+v", fl)
	}
}

func TestSecretDetailsNeverShowValues(t *testing.T) {
	fx := loadFixtures(t, "config.yaml")
	db := findFixture(t, fx, "secrets", "db")
	d := secretRenderer{}.Details(db.Obj)
	data := section(d, "Data")
	if data == nil || len(data.Fields) != 3 {
		t.Fatalf("data section: %+v", data)
	}
	for _, f := range data.Fields {
		if !strings.HasPrefix(f.Value, MaskedValue) {
			t.Errorf("key %s not masked: %q", f.Key, f.Value)
		}
		if !f.SecretKey {
			t.Errorf("key %s not marked SecretKey", f.Key)
		}
	}
	for _, f := range section(d, "Spec").Fields {
		if f.SecretKey {
			t.Errorf("spec field %s must not be marked SecretKey", f.Key)
		}
	}
	if fl := field(data, "password"); fl.Value != MaskedValue+" (7 bytes)" {
		t.Errorf("password = %q", fl.Value)
	}
	for _, s := range d.Sections {
		for _, f := range s.Fields {
			for _, v := range secretValues {
				if strings.Contains(f.Value, v) || strings.Contains(f.Key, v) {
					t.Errorf("details leak %q in %s/%s", v, s.Title, f.Key)
				}
			}
		}
	}
	tok := secretRenderer{}.Details(findFixture(t, fx, "secrets", "api-token").Obj)
	if !links(tok)["serviceaccounts/payments/api"] {
		t.Errorf("service account token must link its SA")
	}
}

func TestWorkloadDetails(t *testing.T) {
	fx := loadFixtures(t, "workloads.yaml")
	d := deploymentRenderer{}.Details(findFixture(t, fx, "deployments.apps", "api").Obj)
	if section(d, "Annotations") == nil || field(section(d, "Annotations"), lastApplied) != nil {
		t.Errorf("last-applied must be hidden from annotations")
	}
	if fl := field(section(d, "Spec"), "Strategy"); fl == nil || fl.Value != "RollingUpdate (maxSurge=25%, maxUnavailable=25%)" {
		t.Errorf("strategy: %+v", fl)
	}
	if section(d, "Container api") == nil || section(d, "Container envoy") == nil {
		t.Errorf("template containers missing")
	}
	l := links(d)
	for _, want := range []string{"serviceaccounts/payments/api", "configmaps/payments/api-config", "secrets/payments/db"} {
		if !l[want] {
			t.Errorf("missing link %s", want)
		}
	}
	conds := section(d, "Conditions")
	if conds == nil || conds.Fields[0].Health != HealthOK {
		t.Errorf("conditions: %+v", conds)
	}
	stuck := deploymentRenderer{}.Details(findFixture(t, fx, "deployments.apps", "stuck").Obj)
	if fl := field(section(stuck, "Conditions"), "Progressing"); fl == nil || fl.Health != HealthBad ||
		fl.Value != "False (ProgressDeadlineExceeded)" {
		t.Errorf("stuck progressing: %+v", fl)
	}
	ds := daemonSetRenderer{}.Details(findFixture(t, fx, "daemonsets.apps", "node-exporter").Obj)
	if fl := field(section(ds, "Volumes"), "root"); fl == nil || fl.Health != HealthWarn {
		t.Errorf("hostPath volume must be flagged: %+v", fl)
	}
	if fl := field(section(ds, "Pod spec"), "Host network"); fl == nil || fl.Health != HealthWarn {
		t.Errorf("host network must be flagged: %+v", fl)
	}
	cj := cronJobRenderer{}.Details(findFixture(t, fx, "cronjobs.batch", "backup").Obj)
	if !links(cj)["jobs.batch/payments/backup-29000000"] {
		t.Errorf("active job link missing: %v", links(cj))
	}
	rs := replicaSetRenderer{}.Details(findFixture(t, fx, "replicasets.apps", "api-7f9c").Obj)
	if !links(rs)["deployments.apps/payments/api"] {
		t.Errorf("owner link missing")
	}
	job := jobRenderer{}.Details(findFixture(t, fx, "jobs.batch", "migrate").Obj)
	if fl := field(section(job, "Status"), "Duration"); fl == nil || fl.Value != "42s" {
		t.Errorf("job duration: %+v", fl)
	}
	if fl := field(section(job, "Conditions"), "Complete"); fl == nil || fl.Health != HealthDone {
		t.Errorf("job complete condition: %+v", fl)
	}
}

func TestOtherDetailsLinks(t *testing.T) {
	all := allFixtures(t)
	reg := NewRegistry()
	cases := []struct {
		kind, name string
		links      []string
	}{
		{"ingresses.networking.k8s.io", "api", []string{"services/payments/api", "secrets/payments/api-tls"}},
		{"endpoints", "api", []string{"pods/payments/api-7f9c-x2"}},
		{"serviceaccounts", "api", []string{"secrets/payments/api-token", "secrets/payments/ghcr"}},
		{"persistentvolumeclaims", "data-postgres-0", []string{"persistentvolumes/pvc-1234", "storageclasses.storage.k8s.io/fast"}},
		{"persistentvolumes", "pvc-1234", []string{"persistentvolumeclaims/payments/data-postgres-0", "storageclasses.storage.k8s.io/fast"}},
		{"events", "api-7f9c-x2.17a", []string{"pods/payments/api-7f9c-x2"}},
		{"events", "api.17b", []string{"deployments.apps/payments/api"}},
		{"events", "cp-1.17c", []string{"nodes/cp-1"}},
		{"events.events.k8s.io", "web.17d", []string{"pods/payments/web-1"}},
		{"rolebindings.rbac.authorization.k8s.io", "read-pods", []string{"roles.rbac.authorization.k8s.io/payments/pod-reader", "serviceaccounts/payments/api",
			resource.SubjectUser + "/jane", resource.SubjectGroup + "/devs"}},
		{"clusterrolebindings.rbac.authorization.k8s.io", "admins", []string{"clusterroles.rbac.authorization.k8s.io/cluster-admin", "serviceaccounts/argocd/argocd",
			resource.SubjectGroup + "/system:masters"}},
		{"statefulsets.apps", "postgres", []string{"services/payments/postgres"}},
	}
	for _, tc := range cases {
		f := findFixture(t, all, tc.kind, tc.name)
		l := links(reg.For(f.Kind).Details(f.Obj))
		for _, want := range tc.links {
			if !l[want] {
				t.Errorf("%s/%s: missing link %s (have %v)", tc.kind, tc.name, want, l)
			}
		}
	}
}

func TestDetailsHealth(t *testing.T) {
	all := allFixtures(t)
	reg := NewRegistry()
	// ClusterRole with wildcards is flagged.
	cr := findFixture(t, all, "clusterroles.rbac.authorization.k8s.io", "god-mode")
	rules := section(reg.For(cr.Kind).Details(cr.Obj), "Rules")
	if rules == nil || rules.Fields[0].Health != HealthBad || rules.Fields[0].Value != "* [*]" {
		t.Errorf("wildcard rule: %+v", rules)
	}
	if rules.Fields[1].Value != "urls: /healthz" {
		t.Errorf("non-resource rule: %+v", rules.Fields[1])
	}
	// cluster-admin binding is flagged.
	crb := findFixture(t, all, "clusterrolebindings.rbac.authorization.k8s.io", "admins")
	if fl := field(section(reg.For(crb.Kind).Details(crb.Obj), "Role"), "Role"); fl == nil || fl.Health != HealthWarn {
		t.Errorf("cluster-admin binding: %+v", fl)
	}
	// Node details.
	n := findFixture(t, all, "nodes", "cp-1")
	nd := reg.For(n.Kind).Details(n.Obj)
	if fl := field(section(nd, "Conditions"), "MemoryPressure"); fl == nil || fl.Health != HealthOK {
		t.Errorf("MemoryPressure False must be OK: %+v", fl)
	}
	if fl := field(section(nd, "Resources"), "cpu"); fl == nil || fl.Value != "3800m allocatable / 4 capacity" {
		t.Errorf("cpu: %+v", fl)
	}
	// CRD list details.
	crd := findFixture(t, all, resource.CRDs.ID(), "certificates.cert-manager.io")
	cd := reg.For(crd.Kind).Details(crd.Obj)
	if fl := field(section(cd, "Versions"), "v1beta1"); fl == nil || fl.Health != HealthWarn {
		t.Errorf("deprecated version: %+v", fl)
	}
	if fl := field(section(cd, "Conditions"), "Established"); fl == nil || fl.Health != HealthOK {
		t.Errorf("established: %+v", fl)
	}
	// Generic details for an unknown kind (unstructured).
	w := findFixture(t, all, "widgets.example.com", "w1")
	gd := reg.For(w.Kind).Details(w.Obj)
	if fl := field(section(gd, "Status"), "phase"); fl == nil || fl.Health != HealthOK {
		t.Errorf("generic status: %+v", gd.Sections)
	}
	if fl := field(section(gd, "Spec"), "replicas"); fl == nil || fl.Value != "3" {
		t.Errorf("generic spec: %+v", gd.Sections)
	}
}

func TestSubjectField(t *testing.T) {
	cases := []struct {
		name      string
		subject   rbacv1.Subject
		bindingNS string
		want      string // link as kind/ns/name, "" = no link
		value     string
	}{
		{"sa explicit ns", rbacv1.Subject{Kind: "ServiceAccount", Name: "api", Namespace: "payments"}, "", "serviceaccounts/payments/api", "payments/api"},
		{"sa defaults to binding ns", rbacv1.Subject{Kind: "ServiceAccount", Name: "api"}, "shop", "serviceaccounts/shop/api", "shop/api"},
		{"sa without any ns", rbacv1.Subject{Kind: "ServiceAccount", Name: "api"}, "", "", "api"},
		{"user", rbacv1.Subject{Kind: "User", Name: "jane"}, "shop", resource.SubjectUser + "/jane", "jane"},
		{"group", rbacv1.Subject{Kind: "Group", Name: "system:masters"}, "", resource.SubjectGroup + "/system:masters", "system:masters"},
		{"unknown kind", rbacv1.Subject{Kind: "Robot", Name: "r2"}, "", "", "r2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := subjectField(tc.subject, tc.bindingNS)
			got := ""
			if f.Link != nil {
				got = f.Link.String()
			}
			if got != tc.want || f.Value != tc.value || f.Key != tc.subject.Kind {
				t.Errorf("subjectField = %+v (link %q), want link %q value %q", f, got, tc.want, tc.value)
			}
		})
	}
}
