package enginetest

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security/rbac"

	rbacv1 "k8s.io/api/rbac/v1"
)

// The showcase seed is a believable production cluster for the product's
// own screenshots (the preview frames of internal/tui/preview_test.go):
// a payments namespace with one crash-looping replica and an image that
// does not exist, a failing readiness probe, a nearly full volume. It names no real
// person or company: images come from a private registry, users are roles.
// Its problem report is worded the way the real detector words it.

// Context names of the showcase seed.
const (
	ShowcaseStaging = "staging-eu-west"
	ShowcaseProd    = "prod-eu-west"
)

// WithShowcase seeds the showcase cluster instead of the default seed.
func WithShowcase() Option { return func(c *config) { c.showcase = true } }

const showcaseRegistry = "registry.internal/"

func showcaseSeed(f *Fake, now time.Time) {
	f.AddContext(engine.ContextInfo{
		Name: ShowcaseStaging, Cluster: "staging-eu-west-1", User: "deployer", Namespace: "payments",
		Current: true, Labels: map[string]string{"env": "staging"},
	}, showcaseDataset(now, ShowcaseStaging))
	f.AddContext(engine.ContextInfo{
		Name: ShowcaseProd, Cluster: "prod-eu-west-1", User: "sre-oncall", Namespace: "payments",
		Labels: map[string]string{"env": "prod"}, Protected: true,
	}, showcaseDataset(now, ShowcaseProd))
	f.AddContext(engine.ContextInfo{
		Name: "prod-us-east", Cluster: "prod-us-east-1", User: "sre-oncall", Namespace: "payments",
		Labels: map[string]string{"env": "prod"}, Protected: true,
	}, nil)
	f.AddContext(engine.ContextInfo{
		Name: "kind-dev", Cluster: "kind-dev", User: "kind-dev", Namespace: "default",
		Labels: map[string]string{"env": "dev"},
	}, nil)
	f.AddContext(engine.ContextInfo{
		Name: "edge-lab", Cluster: "edge-lab", User: "lab-admin", Namespace: "default",
		Source: "/home/ops/.kube/lab.yaml",
	}, nil)
	f.AddContext(engine.ContextInfo{
		Name: "ci-runners", Cluster: "ci-runners", User: "ci", Namespace: "runners",
		Source: "/home/ops/.kube/configs/ci.kubeconfig", ReadOnly: true,
	}, nil)
}

// deployPodName is the name deployment() gives to the i-th pod (0-based).
func deployPodName(app string, i int) string {
	return app + "-" + suffix(app, 0, 9) + "-" + suffix(app, i+1, 5)
}

// showcaseImages are the vulnerability counts of the showcase images,
// indexed by severity like imageCounts.
var showcaseImages = map[string][5]int{
	showcaseRegistry + "payments/api:1.14.2":             {0, 1, 3, 5, 2},
	showcaseRegistry + "payments/worker:2.3.0":           {0, 0, 1, 1, 0},
	showcaseRegistry + "payments/fraud-scorer:2.8.0-rc1": {0, 0, 1, 2, 0},
	showcaseRegistry + "payments/notifier:0.9.3":         {0, 0, 0, 0, 0},
	showcaseRegistry + "payments/ledger:0.9.8":           {0, 1, 1, 0, 0},
	showcaseRegistry + "checkout/web:4.0.1":              {0, 0, 0, 0, 0},
	showcaseRegistry + "checkout/cart:4.0.1":             {0, 0, 1, 0, 0},
	showcaseRegistry + "data/etl:3.1.0":                  {0, 0, 0, 4, 0},
	"envoyproxy/envoy:v1.31.2":                           {0, 0, 2, 1, 0},
	"postgres:16.4":                                      {0, 1, 0, 0, 1},
	"redis:7.4-alpine":                                   {0, 0, 1, 0, 0},
	"quay.io/prometheus/prometheus:v3.1.0":               {0, 0, 1, 2, 0},
	"quay.io/prometheus/alertmanager:v0.27.0":            {0, 0, 0, 1, 0},
	"grafana/grafana:11.4.0":                             {0, 2, 2, 3, 1},
	"registry.k8s.io/coredns/coredns:v1.11.3":            {0, 0, 0, 0, 0},
	"quay.io/argoproj/argocd:v2.13.2":                    {0, 0, 1, 1, 0},
	"quay.io/jetstack/cert-manager-controller:v1.16.2":   {0, 0, 0, 0, 0},
}

func showcaseDataset(now time.Time, ctx string) *Dataset {
	s := newSeeder(now, ctx)
	ds := s.ds
	ds.GoModule = "git.internal/payments/api"
	ds.LogsEndAtCrash = true
	ds.Namespaces = []string{"argocd", "cert-manager", "checkout", "data", "kube-system", "monitoring", "payments"}
	nodes := []string{"pool-a-7k2pq", "pool-a-9xq4m", "pool-b-3mztw"}
	reg := showcaseRegistry
	run := func(age time.Duration, node, vulns string) podSpec {
		return podSpec{ready: 1, total: 1, status: "Running", health: render.HealthOK, restarts: "0", age: age, node: node, vulns: vulns}
	}

	// payments: the namespace the frames look at.
	api := []string{reg + "payments/api:1.14.2", "envoyproxy/envoy:v1.31.2"}
	s.deployment("payments", "api", 3, 12*day, api, []podSpec{
		{ready: 2, total: 2, status: "Running", health: render.HealthOK, restarts: "0", age: 3 * day, node: nodes[0], vulns: "C2 H5"},
		{ready: 2, total: 2, status: "Running", health: render.HealthOK, restarts: "1 (2d ago)", age: 3 * day, node: nodes[1], vulns: "C2 H5"},
		{ready: 1, total: 2, status: "CrashLoopBackOff", health: render.HealthBad, restarts: "37 (40s ago)", age: 3 * day, node: nodes[2], vulns: "C2 H5"},
	})
	s.deployment("payments", "worker", 2, 30*day, []string{reg + "payments/worker:2.3.0"}, []podSpec{
		run(55*minute, nodes[1], "H1"), run(55*minute, nodes[0], "H1"),
	})
	s.deployment("payments", "fraud-scorer", 1, 6*day, []string{reg + "payments/fraud-scorer:2.8.0-rc1"}, []podSpec{
		{ready: 0, total: 1, status: "ImagePullBackOff", health: render.HealthBad, restarts: "0", age: 7 * minute, node: nodes[0], vulns: "H2"},
	})
	s.deployment("payments", "notifier", 1, 40*day, []string{reg + "payments/notifier:0.9.3"}, []podSpec{run(9*day, nodes[0], "0")})
	s.deployment("payments", "ledger", 1, 90*day, []string{reg + "payments/ledger:0.9.8"}, []podSpec{
		{ready: 0, total: 1, status: "Running", health: render.HealthWarn, restarts: "0", age: 21 * day, node: nodes[1], vulns: "M1"},
	})
	s.statefulWithPods("payments", "postgres", "postgres:16.4", 40*day, []podSpec{run(40*day, nodes[0], "C1")})

	// The rest of the cluster.
	s.deployment("checkout", "web", 2, 8*day, []string{reg + "checkout/web:4.0.1"}, []podSpec{
		run(2*day, nodes[0], "0"), run(2*day, nodes[1], "0"),
	})
	s.deployment("checkout", "cart", 2, 8*day, []string{reg + "checkout/cart:4.0.1"}, []podSpec{
		run(2*day, nodes[1], "M1"),
		{ready: 0, total: 1, status: "Pending", health: render.HealthBad, restarts: "0", age: 12 * minute, vulns: "M1"},
	})
	s.statefulWithPods("checkout", "redis", "redis:7.4-alpine", 60*day, []podSpec{run(20*day, nodes[1], "M1")})
	s.deployment("data", "etl", 1, 15*day, []string{reg + "data/etl:3.1.0"}, []podSpec{
		{ready: 0, total: 1, status: "CrashLoopBackOff", health: render.HealthBad, restarts: "6 (2m ago)", age: 6 * hour, node: nodes[1], vulns: "H4"},
	})
	s.statefulWithPods("data", "analytics-db", "postgres:16.4", 120*day, []podSpec{run(30*day, nodes[2], "C1")})
	s.deployment("monitoring", "prometheus", 1, 120*day, []string{"quay.io/prometheus/prometheus:v3.1.0"}, []podSpec{run(40*day, nodes[2], "H2")})
	s.deployment("monitoring", "grafana", 1, 120*day, []string{"grafana/grafana:11.4.0"}, []podSpec{run(40*day, nodes[1], "C1 H3")})
	s.statefulWithPods("monitoring", "alertmanager", "quay.io/prometheus/alertmanager:v0.27.0", 60*day, []podSpec{
		run(60*day, nodes[0], "H1"),
		{ready: 0, total: 1, status: "Running", health: render.HealthWarn, restarts: "0", age: 25 * minute, node: nodes[2], vulns: "H1"},
	})
	s.deployment("argocd", "argocd-server", 1, 200*day, []string{"quay.io/argoproj/argocd:v2.13.2"}, []podSpec{run(30*day, nodes[0], "H1")})
	s.deployment("cert-manager", "cert-manager", 1, 200*day, []string{"quay.io/jetstack/cert-manager-controller:v1.16.2"}, []podSpec{run(30*day, nodes[1], "0")})
	s.deployment("kube-system", "coredns", 2, 200*day, []string{"registry.k8s.io/coredns/coredns:v1.11.3"}, []podSpec{
		run(200*day, nodes[0], "0"), run(200*day, nodes[1], "0"),
	})

	s.services([]svcSpec{
		{"payments", "api", "ClusterIP", "10.96.12.4", "<none>", "80/TCP,9090/TCP", 12 * day},
		{"payments", "ledger", "ClusterIP", "10.96.40.8", "<none>", "8080/TCP", 90 * day},
		{"payments", "postgres", "ClusterIP", "10.96.40.12", "<none>", "5432/TCP", 40 * day},
		{"checkout", "web", "LoadBalancer", "10.96.0.81", "203.0.113.24", "443:31443/TCP", 8 * day},
		{"checkout", "cart", "ClusterIP", "10.96.7.19", "<none>", "80/TCP", 8 * day},
		{"monitoring", "grafana", "ClusterIP", "10.96.3.3", "<none>", "3000/TCP", 120 * day},
		{"default", "kubernetes", "ClusterIP", "10.96.0.1", "<none>", "443/TCP", 200 * day},
		{"kube-system", "kube-dns", "ClusterIP", "10.96.0.10", "<none>", "53/UDP,53/TCP", 200 * day},
	})
	s.secrets([]secretSpec{
		{"payments", "db-credentials", "Opaque", 3, 12 * day},
		{"payments", "gateway-token", "Opaque", 1, 40 * day},
		{"payments", "api-tls", "kubernetes.io/tls", 2, 12 * day},
		{"payments", "registry-pull", "kubernetes.io/dockerconfigjson", 1, 90 * day},
		{"checkout", "registry-pull", "kubernetes.io/dockerconfigjson", 1, 8 * day},
		{"monitoring", "grafana-admin", "Opaque", 2, 120 * day},
	})
	s.configMaps([]secretSpec{
		{"payments", "api-config", "", 4, 12 * day},
		{"payments", "worker-config", "", 3, 30 * day},
		{"checkout", "web-config", "", 2, 8 * day},
		{"kube-system", "coredns", "", 1, 200 * day},
		{"monitoring", "prometheus-rules", "", 12, 120 * day},
	})
	s.nodes([]nodeSpec{
		{nodes[0], "Ready", render.HealthOK, "<none>", "10.0.1.17", 200 * day},
		{nodes[1], "Ready", render.HealthOK, "<none>", "10.0.2.41", 200 * day},
		{nodes[2], "Ready", render.HealthOK, "<none>", "10.0.3.12", 200 * day},
	})
	s.namespaces(200 * day)
	s.serviceAccounts()
	s.showcaseJobs()
	s.showcaseApplications()
	s.eventList()
	s.list(resource.PersistentVolumes, genericColumns()).Unsynced = true
	ds.RBAC = showcaseRBAC()
	ds.Rules = devRules
	s.bindings()
	s.security(ScannerTrivy)
	for key, fs := range ds.Findings {
		for i := range fs {
			fs[i].Detail = strings.ReplaceAll(fs[i].Detail, "ghcr.io/acme/", reg+"payments/")
			fs[i].Fix = strings.ReplaceAll(fs[i].Fix, "ghcr.io/acme/", reg+"payments/")
		}
		ds.Findings[key] = fs
	}
	for img, counts := range showcaseImages {
		ds.Images[img] = fakeReport(img, containerName(img), "trivy", counts, now.Add(-5*time.Hour))
	}
	for key, vals := range ds.Secrets {
		ns := strings.Split(key, "/")[1]
		vals["username"] = ns + "_app"
		vals["password"] = "q7Vh-" + suffix(key, 5, 6) + "-Tz" + suffix(key, 6, 4)
		vals["host"] = "postgres." + ns + ".svc.cluster.local"
	}
	s.metrics()
	s.cluster([]volumeClaim{
		{"data", "data-analytics-db-0", "analytics-db-0", 200 * gi, 93},
		{"monitoring", "prometheus-data", "prometheus", 100 * gi, 71},
		{"payments", "data-postgres-0", "postgres-0", 50 * gi, 64},
		{"payments", "ledger-journal", "ledger", 20 * gi, 46},
		{"checkout", "redis-data", "redis-0", 10 * gi, 31},
		{"monitoring", "grafana-storage", "grafana", 5 * gi, 24},
	})
	// The third node's disk fills up, below the 85% warning threshold.
	ds.cluster.disks[2].pct = 82
	ds.Problems = s.showcaseProblems()
	return ds
}

// statefulWithPods adds a StatefulSet and its ordinal pods.
func (s *seeder) statefulWithPods(ns, name, img string, age time.Duration, pods []podSpec) {
	ready := 0
	for _, p := range pods {
		if p.ready == p.total && p.health == render.HealthOK {
			ready++
		}
	}
	h := healthForReady(ready, len(pods))
	s.statefulSet(ns, name, itoa(ready)+"/"+itoa(len(pods)), h, age, img)
	owner := uidFor(s.ctx, resource.StatefulSets.ID(), ns, name)
	for i, p := range pods {
		p.app = name
		p.images = []string{img}
		pod := name + "-" + itoa(i)
		s.pod(ns, pod, p, owner)
		// pod() links its owner as a Deployment: say what it is.
		l := s.ds.Lists[resource.Pods.ID()]
		o := l.Objects[len(l.Objects)-1]
		for si := range o.Details.Sections {
			for fi := range o.Details.Sections[si].Fields {
				fl := &o.Details.Sections[si].Fields[fi]
				if fl.Key == "Controlled By" {
					fl.Value = "StatefulSet/" + name
					fl.Link = &resource.Ref{Kind: resource.StatefulSets.ID(), Namespace: ns, Name: name, UID: owner}
				}
			}
		}
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func (s *seeder) showcaseJobs() {
	cj := s.list(resource.CronJobs, cronJobColumns())
	r := s.row(resource.CronJobs, "payments", "pg-backup", 60*day, map[string]string{"app": "pg-backup"}, render.HealthUnknown,
		render.Text("pg-backup"), render.Cell{Text: "0 3 * * *", Attr: render.AttrCode}, render.Text("False"), render.Text("9h"), render.Text(""))
	cj.Objects = append(cj.Objects, &Object{Row: r})
	jl := s.list(resource.Jobs, jobColumns())
	for _, spec := range []struct {
		ns, name, comp, status, img string
		h                           render.Health
		age                         time.Duration
		owned                       bool
	}{
		{"payments", "pg-backup-29012345", "1/1", "Complete", "postgres:16.4", render.HealthDone, 9 * hour, true},
		{"payments", "pg-backup-29010905", "1/1", "Complete", "postgres:16.4", render.HealthDone, 33 * hour, true},
		{"data", "migrate-v15", "0/1", "Failed", showcaseRegistry + "data/migrate:15.0.0", render.HealthBad, 41 * minute, false},
	} {
		owner := r.UID
		if !spec.owned {
			owner = ""
		}
		jr := s.row(resource.Jobs, spec.ns, spec.name, spec.age, map[string]string{"app": strings.Split(spec.name, "-")[0]}, spec.h,
			render.Text(spec.name), render.Cell{Text: spec.comp, Health: spec.h}, render.Cell{Text: spec.status, Health: spec.h},
			render.Text("42s"), render.Cell{Text: spec.img, Attr: render.AttrCode}, render.Text(""))
		jl.Objects = append(jl.Objects, &Object{Row: jr, Owner: owner})
	}
}

func (s *seeder) showcaseApplications() {
	l := s.list(ApplicationKind, appColumns())
	for _, a := range []struct {
		name, sync, health string
		sh, hh             render.Health
	}{
		{"payments", "Synced", "Healthy", render.HealthOK, render.HealthOK},
		{"checkout", "OutOfSync", "Degraded", render.HealthWarn, render.HealthBad},
		{"data", "Synced", "Healthy", render.HealthOK, render.HealthOK},
		{"monitoring", "Synced", "Healthy", render.HealthOK, render.HealthOK},
	} {
		r := s.row(ApplicationKind, "argocd", a.name, 45*day, map[string]string{"team": a.name}, a.hh,
			render.Text(a.name), render.Cell{Text: a.sync, Health: a.sh}, render.Cell{Text: a.health, Health: a.hh},
			render.Cell{Text: suffix(a.name, 9, 7), Attr: render.AttrCode}, render.Text(""))
		l.Objects = append(l.Objects, &Object{Row: r})
	}
}

// showcaseRBAC is the RBAC of the showcase cluster: a CI pipeline with
// cluster-admin (the finding worth showing), on-call SREs, team groups.
func showcaseRBAC() rbac.Snapshot {
	snap := devRBAC()
	snap.ClusterRoleBindings = []*rbacv1.ClusterRoleBinding{
		{ObjectMeta: meta("", "ci-deployer-admin"), RoleRef: clusterRoleRef("cluster-admin"), Subjects: []rbacv1.Subject{sa("kube-system", "ci-deployer")}},
		{ObjectMeta: meta("", "sre-admin"), RoleRef: clusterRoleRef("cluster-admin"), Subjects: []rbacv1.Subject{group("sre")}},
		{ObjectMeta: meta("", "oncall-view"), RoleRef: clusterRoleRef("view"), Subjects: []rbacv1.Subject{group("oncall")}},
		{ObjectMeta: meta("", "prometheus-node-proxy"), RoleRef: clusterRoleRef("node-proxy"), Subjects: []rbacv1.Subject{sa("monitoring", "prometheus")}},
	}
	snap.RoleBindings = []*rbacv1.RoleBinding{
		{ObjectMeta: meta("payments", "api-secrets"), RoleRef: roleRef("secret-reader"), Subjects: []rbacv1.Subject{sa("payments", "api")}},
		{ObjectMeta: meta("payments", "devs-edit"), RoleRef: clusterRoleRef("edit"), Subjects: []rbacv1.Subject{group("payments-devs"), user("deployer")}},
		{ObjectMeta: meta("checkout", "devs-edit"), RoleRef: clusterRoleRef("edit"), Subjects: []rbacv1.Subject{group("checkout-devs")}},
		{ObjectMeta: meta("monitoring", "grafana-config"), RoleRef: roleRef("grafana-config"), Subjects: []rbacv1.Subject{sa("monitoring", "grafana")}},
		{ObjectMeta: meta("payments", "worker-view"), RoleRef: clusterRoleRef("view"), Subjects: []rbacv1.Subject{sa("payments", "worker")}},
	}
	return snap
}

// showcaseProblems is what the real detector reports on this cluster.
func (s *seeder) showcaseProblems() []problems.Problem {
	ref := func(k resource.Kind, ns, name string) resource.Ref {
		return resource.Ref{Kind: k.ID(), Namespace: ns, Name: name, UID: uidFor(s.ctx, k.ID(), ns, name)}
	}
	owner := func(k resource.Kind, ns, name string) *resource.Ref {
		r := ref(k, ns, name)
		return &r
	}
	ago := func(d time.Duration) time.Time { return s.now.Add(-d) }
	return []problems.Problem{
		{Ref: ref(resource.Pods, "payments", deployPodName("api", 2)), Severity: problems.Critical, Status: "CrashLoopBackOff",
			Message: "api: last exit: Error (exit 2) · 37 restarts", Since: ago(3*hour + 12*minute),
			Owner: owner(resource.Deployments, "payments", "api"), Restarts: 37},
		{Ref: ref(resource.Pods, "payments", deployPodName("fraud-scorer", 0)), Severity: problems.Critical, Status: "ImagePullBackOff",
			Message: `Back-off pulling image "` + showcaseRegistry + `payments/fraud-scorer:2.8.0-rc1"`, Since: ago(7 * minute),
			Owner: owner(resource.Deployments, "payments", "fraud-scorer")},
		{Ref: ref(resource.Pods, "payments", deployPodName("ledger", 0)), Severity: problems.Warning, Status: "NotReady",
			Message: "Readiness probe failed: HTTP probe failed with statuscode: 503", Since: ago(4 * minute),
			Owner: owner(resource.Deployments, "payments", "ledger")},
		{Ref: ref(resource.Pods, "checkout", deployPodName("cart", 1)), Severity: problems.Critical, Status: "Unschedulable",
			Message: "0/3 nodes are available: 3 Insufficient cpu.", Since: ago(12 * minute),
			Owner: owner(resource.Deployments, "checkout", "cart")},
		{Ref: ref(resource.Pods, "data", deployPodName("etl", 0)), Severity: problems.Critical, Status: "CrashLoopBackOff",
			Message: "last exit: OOMKilled (exit 137) · 6 restarts", Since: ago(41 * minute),
			Owner: owner(resource.Deployments, "data", "etl"), Restarts: 6},
		{Ref: ref(resource.Jobs, "data", "migrate-v15"), Severity: problems.Critical, Status: "BackoffLimitExceeded",
			Message: "Job has reached the specified backoff limit", Since: ago(38 * minute)},
		{Ref: ref(resource.PersistentVolumeClaims, "data", "data-analytics-db-0"), Severity: problems.Warning, Status: "Volume 93%",
			Message: "186Gi of 200Gi used"},
		{Ref: ref(ApplicationKind, "argocd", "checkout"), Severity: problems.Critical, Status: "SyncFailed",
			Message: "one or more synchronization tasks completed unsuccessfully", Since: ago(18 * minute)},
		{Ref: ref(resource.Pods, "monitoring", "alertmanager-1"), Severity: problems.Warning, Status: "NotReady",
			Message: "Readiness probe failed: HTTP probe failed with statuscode: 503", Since: ago(25 * minute),
			Owner: owner(resource.StatefulSets, "monitoring", "alertmanager")},
	}
}

// showcasePlan words the previews of delete and rollout restart like the
// real actions do (internal/core/action/builtin), consequences included.
func (f *Fake) showcasePlan(_ context.Context, d action.Descriptor, t action.Target, s engine.SessionInfo) (action.Plan, error) {
	p := f.defaultPlan(d, t, s)
	if len(t.Refs) != 1 {
		return p, nil
	}
	r := t.Refs[0]
	kind := strings.ToLower(t.Kind.Singular)
	if kind == "" {
		kind = strings.ToLower(t.Kind.GVK.Kind)
	}
	label := refName(r)
	switch d.ID {
	case ActionDelete:
		line := "  • " + label
		if c := f.deleteConsequence(t.Kind, r); c != "" {
			line += ": " + c
		}
		p.Preview.Summary = fmt.Sprintf("Delete %s %s (context %s):\n%s\n", kind, label, s.Context, line) +
			"Dependents are deleted in the background by the garbage collector.\nThis cannot be undone."
	case ActionRestart:
		p.Preview.Summary = fmt.Sprintf("Rollout restart %s %s (context %s):\n  • %s: %s replicas, strategy RollingUpdate\n",
			kind, label, s.Context, label, desiredReplicasOf(f, r)) +
			"Pods are replaced following each workload's update strategy."
	}
	return p, nil
}

func (f *Fake) deleteConsequence(k resource.Kind, r resource.Ref) string {
	if k.ID() != resource.Pods.ID() {
		return ""
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	o := f.findLocked(r)
	if o == nil {
		return ""
	}
	for _, sec := range o.Details.Sections {
		for _, fl := range sec.Fields {
			if fl.Key != "Controlled By" {
				continue
			}
			kind, name, _ := strings.Cut(fl.Value, "/")
			if kind == "StatefulSet" {
				return "managed by StatefulSet " + name + ": it will be recreated with the same name"
			}
			rs := name + "-" + suffix(name, 0, 9)
			return fmt.Sprintf("managed by ReplicaSet %s (Deployment %s): a replacement pod will be created", rs, name)
		}
	}
	return "not managed by a controller: it will NOT be recreated"
}

func desiredReplicasOf(f *Fake, r resource.Ref) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if o := f.findLocked(r); o != nil {
		return desiredReplicas(o.Row)
	}
	return "1"
}

// showcaseExecute is the default executor with the real result messages.
func (f *Fake) showcaseExecute(_ context.Context, p action.Plan) (action.Result, error) {
	res, err := f.defaultExecute(p)
	if err == nil && p.Action.ID == ActionRestart && len(p.Target.Refs) == 1 {
		res.Message = fmt.Sprintf("Restarted %s %s", strings.ToLower(p.Target.Kind.GVK.Kind), refName(p.Target.Refs[0]))
	}
	return res, err
}
