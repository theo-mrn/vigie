package enginetest

import (
	"fmt"
	"hash/fnv"
	"slices"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Context names of the default seed.
const (
	ContextDev     = "kind-vigie"
	ContextStaging = "staging"
	ContextProd    = "prod-eu"
)

// ApplicationKind is the CRD kind of the default seed (Argo CD Applications).
var ApplicationKind = resource.Kind{
	GVR:        schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"},
	GVK:        schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "Application"},
	Namespaced: true,
	Aliases:    []string{"app", "apps"},
	Verbs:      []string{"get", "list", "watch", "patch", "delete"},
	Singular:   "application",
	CRD:        true,
}

const (
	minute = time.Minute
	hour   = time.Hour
	day    = 24 * time.Hour
)

func seed(f *Fake, now time.Time) {
	f.AddContext(engine.ContextInfo{
		Name: ContextDev, Cluster: "kind-vigie", User: "kind-vigie", Namespace: "default",
		Current: true, Labels: map[string]string{"env": "dev"},
	}, devDataset(now, ScannerTrivy))
	f.AddContext(engine.ContextInfo{
		Name: ContextStaging, Cluster: "gke-staging-eu", User: "theo@staging", Namespace: "checkout",
		Labels: map[string]string{"env": "staging"},
	}, devDataset(now.Add(-2*hour), ScannerOperator))
	f.AddContext(engine.ContextInfo{
		Name: ContextProd, Cluster: "eks-prod-eu", User: "sre@prod", Namespace: "payments",
		Labels: map[string]string{"env": "prod"}, Protected: true,
	}, prodDataset(now))
}

type seeder struct {
	now time.Time
	ds  *Dataset
	ctx string
}

func newSeeder(now time.Time, ctx string) *seeder {
	ds := NewDataset()
	ds.Kinds = append(ds.Kinds, ApplicationKind)
	ds.Actions = DefaultActions()
	return &seeder{now: now, ds: ds, ctx: ctx}
}

func uidFor(parts ...string) types.UID {
	h := fnv.New128a()
	_, _ = h.Write([]byte(strings.Join(parts, "/")))
	b := h.Sum(nil)
	return types.UID(fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]))
}

func (s *seeder) list(k resource.Kind, cols []render.Column) *List {
	l := s.ds.Lists[k.ID()]
	if l == nil {
		l = &List{Columns: cols}
		s.ds.Lists[k.ID()] = l
	}
	return l
}

func (s *seeder) row(k resource.Kind, ns, name string, age time.Duration, labels map[string]string, h render.Health, cells ...render.Cell) render.Row {
	return render.Row{
		UID: uidFor(s.ctx, k.ID(), ns, name), Namespace: ns, Name: name,
		ResourceVersion: fmt.Sprintf("%d", 1000+len(name)*7), Created: s.now.Add(-age),
		Labels: labels, Cells: cells, Health: h,
	}
}

func ev(now time.Time, ago time.Duration, typ, reason string, count int, msg string) render.Row {
	h := render.HealthUnknown
	if typ == "Warning" {
		h = render.HealthWarn
	}
	return render.Row{
		UID: uidFor("event", reason, msg, ago.String()), Name: reason, Created: now.Add(-ago), Health: h,
		Cells: []render.Cell{
			render.Text(""), {Text: typ, Health: h}, {Text: reason, Attr: render.AttrEmphasis},
			render.Text(fmt.Sprintf("%d", count)), render.Text(msg),
		},
	}
}

// ---- workloads -----------------------------------------------------------

type podSpec struct {
	app      string
	ready    int
	total    int
	status   string
	health   render.Health
	restarts string
	age      time.Duration
	node     string
	vulns    string // "" = pending (async plugin column)
	images   []string
}

func (s *seeder) deployment(ns, name string, replicas int, age time.Duration, images []string, pods []podSpec) {
	ready := 0
	for _, p := range pods {
		if p.ready == p.total && p.health == render.HealthOK {
			ready++
		}
	}
	labels := map[string]string{"app": name, "app.kubernetes.io/part-of": ns}
	h := healthForReady(ready, replicas)
	r := s.row(resource.Deployments, ns, name, age, labels, h,
		render.Text(name), render.Cell{Text: fmt.Sprintf("%d/%d", ready, replicas), Health: h},
		render.Text(fmt.Sprintf("%d", replicas)), render.Text(fmt.Sprintf("%d", ready)),
		render.Text(containerNames(images)), render.Cell{Text: strings.Join(images, ","), Attr: render.AttrCode},
		render.Cell{Text: "app=" + name, Attr: render.AttrCode}, render.Text(""))
	d := &Object{Row: r}
	d.Details = render.Details{Sections: []render.Section{
		{Title: "Metadata", Fields: []render.Field{
			{Key: "Name", Value: name, Attr: render.AttrEmphasis},
			{Key: "Namespace", Value: ns, Link: &resource.Ref{Kind: resource.Namespaces.ID(), Name: ns}},
			{Key: "Labels", Value: labelString(labels), Attr: render.AttrCode},
		}},
		{Title: "Rollout", Fields: []render.Field{
			{Key: "Replicas", Value: fmt.Sprintf("%d desired · %d ready · %d available", replicas, ready, ready), Health: h},
			{Key: "Strategy", Value: "RollingUpdate (25% max unavailable, 25% max surge)"},
			{Key: "Selector", Value: "app=" + name, Attr: render.AttrCode},
		}},
		{Title: "Containers", Fields: imageFields(images)},
	}}
	d.YAML = deploymentYAML(ns, name, replicas, images, labels, r)
	if ready < replicas {
		d.Events = []render.Row{ev(s.now, 3*minute, "Warning", "ProgressDeadline", 1, fmt.Sprintf("Deployment %q has %d unavailable replica(s)", name, replicas-ready))}
	} else {
		d.Events = []render.Row{ev(s.now, age-minute, "Normal", "ScalingReplicaSet", 1, fmt.Sprintf("Scaled up replica set %s-%s to %d", name, suffix(name, 0, 9), replicas))}
	}
	s.list(resource.Deployments, deploymentColumns()).Objects = append(s.list(resource.Deployments, deploymentColumns()).Objects, d)
	for i, p := range pods {
		p.app = name
		if len(p.images) == 0 {
			p.images = images
		}
		s.pod(ns, fmt.Sprintf("%s-%s-%s", name, suffix(name, 0, 9), suffix(name, i+1, 5)), p, d.Row.UID)
	}
}

func containerNames(images []string) string {
	names := make([]string, len(images))
	for i, img := range images {
		names[i] = containerName(img)
	}
	return strings.Join(names, ",")
}

func containerName(img string) string {
	n := img
	if i := strings.LastIndex(n, "/"); i >= 0 {
		n = n[i+1:]
	}
	if i := strings.Index(n, ":"); i >= 0 {
		n = n[:i]
	}
	return n
}

func imageFields(images []string) []render.Field {
	out := make([]render.Field, len(images))
	for i, img := range images {
		out[i] = render.Field{Key: containerName(img), Value: img, Attr: render.AttrCode}
	}
	return out
}

func labelString(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k, v := range labels {
		keys = append(keys, k+"="+v)
	}
	sort.Strings(keys)
	return strings.Join(keys, ", ")
}

func (s *seeder) pod(ns, name string, p podSpec, owner types.UID) {
	if p.app == "" {
		p.app = strings.Split(name, "-")[0]
	}
	if len(p.images) == 0 {
		p.images = []string{p.app + ":stable"}
	}
	labels := map[string]string{"app": p.app, "pod-template-hash": suffix(p.app, 0, 9)}
	ip := podIP(name)
	if p.status == "Pending" {
		ip = "<none>"
	}
	node := p.node
	if node == "" {
		node = "<none>"
	}
	vulns := render.Cell{Pending: true}
	if p.vulns != "" {
		vulns = render.Cell{Text: p.vulns}
		if strings.HasPrefix(p.vulns, "C") {
			vulns.Health = render.HealthBad
		}
	}
	restartsH := render.HealthUnknown
	if p.restarts != "0" && p.restarts != "" {
		restartsH = render.HealthWarn
	}
	restarts := restartsCell(s.now, p.restarts, restartsH)
	r := s.row(resource.Pods, ns, name, p.age, labels, p.health,
		render.Text(name),
		render.Cell{Text: fmt.Sprintf("%d/%d", p.ready, p.total), Health: healthForReady(p.ready, p.total)},
		render.Cell{Text: p.status, Health: p.health},
		restarts,
		render.Cell{Text: ip, Attr: render.AttrCode},
		render.Cell{Text: node, Attr: render.AttrMuted},
		vulns,
		render.Text(""),
	)
	o := &Object{Row: r, Owner: owner, Node: p.node}
	saRef := &resource.Ref{Kind: resource.ServiceAccounts.ID(), Namespace: ns, Name: p.app}
	meta := []render.Field{
		{Key: "Name", Value: name, Attr: render.AttrEmphasis},
		{Key: "Namespace", Value: ns, Link: &resource.Ref{Kind: resource.Namespaces.ID(), Name: ns}},
		{Key: "Labels", Value: labelString(labels), Attr: render.AttrCode},
	}
	if owner != "" {
		meta = append(meta, render.Field{Key: "Controlled By", Value: "Deployment/" + p.app,
			Link: &resource.Ref{Kind: resource.Deployments.ID(), Namespace: ns, Name: p.app, UID: owner}})
	}
	meta = append(meta, render.Field{Key: "Service Account", Value: p.app, Link: saRef})
	if p.node != "" {
		meta = append(meta, render.Field{Key: "Node", Value: p.node, Link: &resource.Ref{Kind: resource.Nodes.ID(), Name: p.node}})
	}
	qos := "Burstable"
	if p.app == "coredns" {
		qos = "Guaranteed"
	}
	readyCond := render.Field{Key: "Ready", Value: "True", Health: render.HealthOK}
	if p.ready < p.total {
		readyCond = render.Field{Key: "Ready", Value: "False", Health: render.HealthBad}
	}
	o.Details = render.Details{Sections: []render.Section{
		{Title: "Metadata", Fields: meta},
		{Title: "Status", Fields: []render.Field{
			{Key: "Phase", Value: p.status, Health: p.health, Attr: render.AttrEmphasis},
			{Key: "Pod IP", Value: ip, Attr: render.AttrCode},
			{Key: "QoS Class", Value: qos},
			{Key: "Restarts", Value: p.restarts},
		}},
		{Title: "Containers", Fields: imageFields(p.images)},
		{Title: "Conditions", Fields: []render.Field{
			{Key: "PodScheduled", Value: boolStr(p.node != ""), Health: boolHealth(p.node != "")},
			{Key: "Initialized", Value: boolStr(!strings.HasPrefix(p.status, "Init")), Health: boolHealth(!strings.HasPrefix(p.status, "Init"))},
			readyCond,
		}},
	}}
	o.YAML = podYAML(ns, name, p, labels, ip, r)
	o.Events = podEvents(s.now, name, p)
	for i, img := range p.images {
		state := render.Cell{Text: "Running", Health: render.HealthOK}
		ready := "true"
		if i == 0 && p.health != render.HealthOK {
			state = render.Cell{Text: p.status, Health: p.health}
			ready = "false"
		}
		restarts := "0"
		if i == 0 {
			restarts = p.restarts
		}
		ports := "8080/TCP"
		if containerName(img) == "envoy" {
			ports = "9901/TCP"
		}
		o.Containers = append(o.Containers, render.Row{
			UID: uidFor(string(r.UID), "container", img), Namespace: ns, Name: containerName(img),
			Created: r.Created, Health: state.Health,
			Cells: []render.Cell{
				{Text: containerName(img), Attr: render.AttrEmphasis}, {Text: "app", Attr: render.AttrMuted},
				{Text: img, Attr: render.AttrCode}, render.Text(ready), state, render.Text(restarts),
				render.Text(ports), render.Text(""),
			},
		})
	}
	if p.app == "api" {
		o.Containers = append([]render.Row{{
			UID: uidFor(string(r.UID), "init", "migrate"), Namespace: ns, Name: "migrate", Created: r.Created, Health: render.HealthDone,
			Cells: []render.Cell{{Text: "migrate", Attr: render.AttrEmphasis}, {Text: "init", Attr: render.AttrMuted},
				{Text: strings.Replace(p.images[0], "/api:", "/api-migrate:", 1), Attr: render.AttrCode}, render.Text("false"),
				{Text: "Completed", Health: render.HealthDone}, render.Text("0"), render.Text(""), render.Text("")},
		}}, o.Containers...)
	}
	l := s.list(resource.Pods, PodColumns())
	l.Objects = append(l.Objects, o)
}

// restartsCell turns "37 (40s ago)" into a time-relative cell, like the
// pod renderer does (ADR 0004).
func restartsCell(now time.Time, text string, h render.Health) render.Cell {
	c := render.Cell{Text: text, Health: h}
	n, rest, ok := strings.Cut(text, " (")
	if !ok {
		return c
	}
	ago := strings.TrimSuffix(rest, " ago)")
	d, err := time.ParseDuration(ago)
	if days, found := strings.CutSuffix(ago, "d"); found {
		var nd int
		_, err = fmt.Sscanf(days, "%d", &nd)
		d = time.Duration(nd) * day
	}
	if err != nil {
		return c
	}
	c.Time = now.Add(-d)
	c.Template = n + " (" + render.AgePlaceholder + " ago)"
	return c
}

func boolStr(b bool) string {
	if b {
		return "True"
	}
	return "False"
}

func boolHealth(b bool) render.Health {
	if b {
		return render.HealthOK
	}
	return render.HealthBad
}

func podIP(name string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	v := h.Sum32()
	return fmt.Sprintf("10.244.%d.%d", v%4, 2+v%250)
}

func podEvents(now time.Time, name string, p podSpec) []render.Row {
	c := containerName(p.images[0])
	switch p.status {
	case "CrashLoopBackOff":
		return []render.Row{
			ev(now, 40*time.Second, "Warning", "BackOff", 214, fmt.Sprintf("Back-off restarting failed container %s in pod %s", c, name)),
			ev(now, 6*minute, "Normal", "Pulled", 37, fmt.Sprintf("Container image %q already present on machine", p.images[0])),
			ev(now, 6*minute, "Warning", "Unhealthy", 12, "Liveness probe failed: HTTP probe failed with statuscode: 503"),
		}
	case "Pending":
		return []render.Row{ev(now, 2*minute, "Warning", "FailedScheduling", 9, "0/3 nodes are available: 3 Insufficient cpu. preemption: 0/3 nodes are available.")}
	case "ImagePullBackOff":
		return []render.Row{
			ev(now, minute, "Warning", "Failed", 6, fmt.Sprintf("Failed to pull image %q: not found", p.images[0])),
			ev(now, minute, "Normal", "BackOff", 18, fmt.Sprintf("Back-off pulling image %q", p.images[0])),
		}
	case "OOMKilled":
		return []render.Row{ev(now, 4*minute, "Warning", "OOMKilling", 3, "Memory cgroup out of memory: Killed process 4127 (python)")}
	case "ContainerCreating":
		return []render.Row{ev(now, 20*time.Second, "Normal", "Pulling", 1, fmt.Sprintf("Pulling image %q", p.images[0]))}
	}
	return []render.Row{
		ev(now, p.age-30*time.Second, "Normal", "Started", 1, "Started container "+c),
		ev(now, p.age-25*time.Second, "Normal", "Created", 1, "Created container "+c),
		ev(now, p.age-20*time.Second, "Normal", "Scheduled", 1, fmt.Sprintf("Successfully assigned %s to %s", name, p.node)),
	}
}

func podYAML(ns, name string, p podSpec, labels map[string]string, ip string, r render.Row) string {
	var b strings.Builder
	b.WriteString("apiVersion: v1\nkind: Pod\nmetadata:\n")
	fmt.Fprintf(&b, "  name: %s\n  namespace: %s\n  uid: %s\n  resourceVersion: \"%s\"\n", name, ns, r.UID, r.ResourceVersion)
	fmt.Fprintf(&b, "  creationTimestamp: \"%s\"\n", r.Created.UTC().Format(time.RFC3339))
	b.WriteString("  labels:\n")
	fmt.Fprintf(&b, "    app: %s\n    pod-template-hash: %s\n", labels["app"], labels["pod-template-hash"])
	b.WriteString("  annotations:\n    prometheus.io/scrape: \"true\"\n    prometheus.io/port: \"9090\"\n")
	b.WriteString("  ownerReferences:\n  - apiVersion: apps/v1\n    kind: ReplicaSet\n")
	fmt.Fprintf(&b, "    name: %s-%s\n    controller: true\n", p.app, suffix(p.app, 0, 9))
	b.WriteString("spec:\n")
	fmt.Fprintf(&b, "  serviceAccountName: %s\n", p.app)
	if p.node != "" {
		fmt.Fprintf(&b, "  nodeName: %s\n", p.node)
	}
	b.WriteString("  securityContext:\n    runAsNonRoot: true\n    seccompProfile:\n      type: RuntimeDefault\n")
	b.WriteString("  containers:\n")
	for _, img := range p.images {
		fmt.Fprintf(&b, "  - name: %s\n    image: %s\n", containerName(img), img)
		b.WriteString("    ports:\n    - containerPort: 8080\n      protocol: TCP\n")
		b.WriteString("    env:\n    - name: LOG_LEVEL\n      value: info\n    - name: DB_PASSWORD\n      valueFrom:\n        secretKeyRef:\n          name: db-credentials\n          key: password\n")
		b.WriteString("    resources:\n      requests:\n        cpu: 100m\n        memory: 128Mi\n      limits:\n        cpu: 500m\n        memory: 256Mi\n")
		b.WriteString("    livenessProbe:\n      httpGet:\n        path: /healthz\n        port: 8080\n      periodSeconds: 10\n")
	}
	b.WriteString("status:\n")
	fmt.Fprintf(&b, "  phase: %s\n  podIP: %s\n", phaseOf(p.status), ip)
	b.WriteString("  conditions:\n")
	fmt.Fprintf(&b, "  - type: Ready\n    status: \"%s\"\n", boolStr(p.ready == p.total))
	b.WriteString("  containerStatuses:\n")
	fmt.Fprintf(&b, "  - name: %s\n    ready: %t\n    restartCount: %s\n", containerName(p.images[0]), p.ready == p.total, strings.Fields(p.restarts + " 0")[0])
	return b.String()
}

func phaseOf(status string) string {
	switch status {
	case "Running", "CrashLoopBackOff", "OOMKilled", "Terminating":
		return "Running"
	case "Completed":
		return "Succeeded"
	case "Error":
		return "Failed"
	}
	return "Pending"
}

func deploymentYAML(ns, name string, replicas int, images []string, labels map[string]string, r render.Row) string {
	var b strings.Builder
	b.WriteString("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n")
	fmt.Fprintf(&b, "  name: %s\n  namespace: %s\n  uid: %s\n  generation: 4\n", name, ns, r.UID)
	b.WriteString("  labels:\n")
	fmt.Fprintf(&b, "    app: %s\n    app.kubernetes.io/part-of: %s\n", name, labels["app.kubernetes.io/part-of"])
	fmt.Fprintf(&b, "spec:\n  replicas: %d\n  revisionHistoryLimit: 10\n  selector:\n    matchLabels:\n      app: %s\n", replicas, name)
	b.WriteString("  strategy:\n    type: RollingUpdate\n    rollingUpdate:\n      maxSurge: 25%\n      maxUnavailable: 25%\n")
	fmt.Fprintf(&b, "  template:\n    metadata:\n      labels:\n        app: %s\n    spec:\n      containers:\n", name)
	for _, img := range images {
		fmt.Fprintf(&b, "      - name: %s\n        image: %s\n", containerName(img), img)
	}
	return b.String()
}

// ---- datasets --------------------------------------------------------------

func devDataset(now time.Time, scanner string) *Dataset {
	s := newSeeder(now, ContextDev)
	s.ds.Namespaces = []string{"checkout", "data", "default", "kube-system", "monitoring", "payments"}
	nodes := []string{"kind-control-plane", "kind-worker", "kind-worker2"}

	run := func(age time.Duration, node, vulns string) podSpec {
		return podSpec{ready: 1, total: 1, status: "Running", health: render.HealthOK, restarts: "0", age: age, node: node, vulns: vulns}
	}

	api := []string{"ghcr.io/acme/api:1.14.2", "envoyproxy/envoy:v1.31.2"}
	s.deployment("payments", "api", 3, 12*day, api, []podSpec{
		{ready: 2, total: 2, status: "Running", health: render.HealthOK, restarts: "0", age: 3 * day, node: nodes[1], vulns: "C2 H5"},
		{ready: 1, total: 2, status: "CrashLoopBackOff", health: render.HealthBad, restarts: "37 (40s ago)", age: 3 * day, node: nodes[2], vulns: "C2 H5"},
		{ready: 2, total: 2, status: "Running", health: render.HealthOK, restarts: "1 (2d ago)", age: 3 * day, node: nodes[1]},
	})
	s.deployment("payments", "worker", 2, 30*day, []string{"ghcr.io/acme/worker:2.3.0"}, []podSpec{
		run(55*minute, nodes[2], "H1"), run(55*minute, nodes[1], "H1"),
	})
	s.deployment("payments", "ledger", 1, 90*day, []string{"ghcr.io/acme/ledger:0.9.8"}, []podSpec{
		{ready: 0, total: 1, status: "Terminating", health: render.HealthWarn, restarts: "0", age: 21 * day, node: nodes[1], vulns: "0"},
	})
	s.deployment("checkout", "web", 2, 8*day, []string{"ghcr.io/acme/web:4.0.1"}, []podSpec{
		run(2*day, nodes[1], "0"), run(2*day, nodes[2], "0"),
	})
	s.deployment("checkout", "cart", 2, 8*day, []string{"ghcr.io/acme/cart:4.0.1"}, []podSpec{
		{ready: 0, total: 1, status: "Pending", health: render.HealthWarn, restarts: "0", age: 2 * minute},
		{ready: 0, total: 1, status: "ImagePullBackOff", health: render.HealthBad, restarts: "0", age: 7 * minute, node: nodes[2], images: []string{"ghcr.io/acme/cart:4.0.2-rc1"}},
	})
	s.deployment("checkout", "search", 1, 8*day, []string{"ghcr.io/acme/search:1.2.0"}, []podSpec{
		{ready: 0, total: 1, status: "ContainerCreating", health: render.HealthWarn, restarts: "0", age: 20 * time.Second, node: nodes[1]},
	})
	s.deployment("monitoring", "prometheus", 1, 120*day, []string{"quay.io/prometheus/prometheus:v3.1.0"}, []podSpec{run(40*day, nodes[2], "H2")})
	s.deployment("monitoring", "grafana", 1, 120*day, []string{"grafana/grafana:11.4.0"}, []podSpec{run(40*day, nodes[1], "C1 H3")})
	s.deployment("kube-system", "coredns", 2, 200*day, []string{"registry.k8s.io/coredns/coredns:v1.11.3"}, []podSpec{
		run(200*day, nodes[0], "0"), run(200*day, nodes[0], "0"),
	})
	s.deployment("default", "nginx", 1, 5*hour, []string{"nginx:1.27-alpine"}, []podSpec{run(5*hour, nodes[1], "H1")})
	s.deployment("data", "etl", 1, 15*day, []string{"ghcr.io/acme/etl:3.1.0"}, []podSpec{
		{ready: 0, total: 1, status: "OOMKilled", health: render.HealthBad, restarts: "3 (4m ago)", age: 6 * hour, node: nodes[2], vulns: "H4"},
	})
	s.deployment("data", "loader", 1, 15*day, []string{"ghcr.io/acme/loader:3.1.0"}, []podSpec{
		{ready: 0, total: 1, status: "Init:0/1", health: render.HealthWarn, restarts: "0", age: 50 * time.Second, node: nodes[1]},
	})
	// Bare pods (no controller).
	s.pod("data", "postgres-0", run(15*day, nodes[2], "C1"), "")
	s.pod("data", "backup-29012345-q7k2p", podSpec{ready: 0, total: 1, status: "Completed", health: render.HealthDone, restarts: "0", age: 9 * hour, node: nodes[1], vulns: "0", images: []string{"ghcr.io/acme/backup:1.0.0"}}, "")
	s.pod("data", "migrate-v14-x8c2d", podSpec{ready: 0, total: 1, status: "Error", health: render.HealthBad, restarts: "0", age: 26 * hour, node: nodes[2], vulns: "0", images: []string{"ghcr.io/acme/api-migrate:1.14.2"}}, "")
	s.pod("kube-system", "kube-proxy-9z7wq", run(200*day, nodes[0], "0"), "")
	s.pod("default", "debug-shell", podSpec{ready: 0, total: 1, status: "Unknown", health: render.HealthUnknown, restarts: "0", age: 3 * day, node: nodes[2], vulns: "", images: []string{"busybox:1.36"}}, "")

	s.statefulSet("data", "postgres", "1/1", render.HealthOK, 15*day, "postgres:16.4")
	s.statefulSet("monitoring", "alertmanager", "1/2", render.HealthWarn, 60*day, "quay.io/prometheus/alertmanager:v0.27.0")
	s.services([]svcSpec{
		{"payments", "api", "ClusterIP", "10.96.12.4", "<none>", "80/TCP,9090/TCP", 12 * day},
		{"payments", "ledger", "ClusterIP", "10.96.40.8", "<none>", "5432/TCP", 90 * day},
		{"checkout", "web", "LoadBalancer", "10.96.0.81", "203.0.113.24", "443:31443/TCP", 8 * day},
		{"checkout", "cart", "ClusterIP", "10.96.7.19", "<none>", "80/TCP", 8 * day},
		{"monitoring", "grafana", "NodePort", "10.96.3.3", "<none>", "3000:30300/TCP", 120 * day},
		{"default", "kubernetes", "ClusterIP", "10.96.0.1", "<none>", "443/TCP", 200 * day},
		{"kube-system", "kube-dns", "ClusterIP", "10.96.0.10", "<none>", "53/UDP,53/TCP", 200 * day},
	})
	s.secrets([]secretSpec{
		{"payments", "db-credentials", "Opaque", 3, 12 * day},
		{"payments", "stripe-api-key", "Opaque", 1, 40 * day},
		{"payments", "api-tls", "kubernetes.io/tls", 2, 12 * day},
		{"checkout", "registry-pull", "kubernetes.io/dockerconfigjson", 1, 8 * day},
		{"monitoring", "grafana-admin", "Opaque", 2, 120 * day},
		{"default", "default-token-x9k2", "kubernetes.io/service-account-token", 3, 200 * day},
	})
	s.configMaps([]secretSpec{
		{"payments", "api-config", "", 4, 12 * day},
		{"checkout", "web-config", "", 2, 8 * day},
		{"kube-system", "coredns", "", 1, 200 * day},
		{"monitoring", "prometheus-rules", "", 12, 120 * day},
	})
	s.nodes([]nodeSpec{
		{nodes[0], "Ready", render.HealthOK, "control-plane", "172.18.0.2", 200 * day},
		{nodes[1], "Ready", render.HealthOK, "<none>", "172.18.0.3", 200 * day},
		{nodes[2], "Ready,SchedulingDisabled", render.HealthWarn, "<none>", "172.18.0.4", 200 * day},
	})
	s.namespaces(200 * day)
	s.serviceAccounts()
	s.jobs()
	s.applications()
	s.eventList()
	s.list(resource.ClusterRoles, genericColumns()).Forbidden = true
	s.list(resource.PersistentVolumes, genericColumns()).Unsynced = true
	s.ds.RBAC = devRBAC()
	s.ds.Rules = devRules
	s.bindings()
	s.security(scanner)
	s.metrics()
	s.cluster(devVolumes)
	return s.ds
}

func prodDataset(now time.Time) *Dataset {
	s := newSeeder(now, ContextProd)
	s.ds.Namespaces = []string{"kube-system", "payments"}
	nodes := []string{"ip-10-0-1-17.eu-west-1.compute.internal", "ip-10-0-2-41.eu-west-1.compute.internal"}
	run := func(age time.Duration, node string) podSpec {
		return podSpec{ready: 2, total: 2, status: "Running", health: render.HealthOK, restarts: "0", age: age, node: node, vulns: "0"}
	}
	api := []string{"123456789.dkr.ecr.eu-west-1.amazonaws.com/api:1.14.1", "envoyproxy/envoy:v1.31.2"}
	s.deployment("payments", "api", 4, 300*day, api, []podSpec{run(6*day, nodes[0]), run(6*day, nodes[1]), run(6*day, nodes[0]), run(6*day, nodes[1])})
	s.deployment("payments", "ledger", 2, 300*day, []string{"123456789.dkr.ecr.eu-west-1.amazonaws.com/ledger:0.9.8"}, []podSpec{
		{ready: 1, total: 1, status: "Running", health: render.HealthOK, restarts: "0", age: 30 * day, node: nodes[0], vulns: "0"},
		{ready: 1, total: 1, status: "Running", health: render.HealthOK, restarts: "2 (9d ago)", age: 30 * day, node: nodes[1], vulns: "0"},
	})
	s.services([]svcSpec{{"payments", "api", "ClusterIP", "172.20.4.10", "<none>", "80/TCP", 300 * day}})
	s.nodes([]nodeSpec{
		{nodes[0], "Ready", render.HealthOK, "<none>", "10.0.1.17", 40 * day},
		{nodes[1], "Ready", render.HealthOK, "<none>", "10.0.2.41", 40 * day},
	})
	s.namespaces(300 * day)
	s.serviceAccounts()
	s.list(resource.Secrets, secretColumns()).Forbidden = true
	s.list(resource.ClusterRoles, genericColumns()).Forbidden = true
	s.eventList()
	s.ds.RBACErr = ErrRBACForbidden
	s.ds.Rules = prodRules
	s.security("")
	s.metrics()
	s.cluster(prodVolumes)
	return s.ds
}

type svcSpec struct {
	ns, name, typ, cip, eip, ports string
	age                            time.Duration
}

func (s *seeder) services(specs []svcSpec) {
	l := s.list(resource.Services, serviceColumns())
	for _, sp := range specs {
		eip := render.Cell{Text: sp.eip, Attr: render.AttrCode}
		if sp.eip == "<none>" {
			eip = render.Cell{Text: sp.eip, Attr: render.AttrMuted}
		}
		labels := map[string]string{"app": sp.name}
		r := s.row(resource.Services, sp.ns, sp.name, sp.age, labels, render.HealthUnknown,
			render.Text(sp.name), render.Text(sp.typ), render.Cell{Text: sp.cip, Attr: render.AttrCode}, eip,
			render.Text(sp.ports), render.Cell{Text: "app=" + sp.name, Attr: render.AttrCode}, render.Text(""))
		o := &Object{Row: r, Details: render.Details{Sections: []render.Section{
			{Title: "Service", Fields: []render.Field{
				{Key: "Type", Value: sp.typ}, {Key: "Cluster IP", Value: sp.cip, Attr: render.AttrCode},
				{Key: "External IP", Value: sp.eip, Attr: render.AttrCode}, {Key: "Ports", Value: sp.ports},
				{Key: "Selector", Value: "app=" + sp.name, Attr: render.AttrCode},
			}},
		}}}
		l.Objects = append(l.Objects, o)
	}
}

type secretSpec struct {
	ns, name, typ string
	n             int
	age           time.Duration
}

func (s *seeder) secrets(specs []secretSpec) {
	l := s.list(resource.Secrets, secretColumns())
	for _, sp := range specs {
		r := s.row(resource.Secrets, sp.ns, sp.name, sp.age, nil, render.HealthUnknown,
			render.Text(sp.name), render.Cell{Text: sp.typ, Attr: render.AttrMuted}, render.Text(fmt.Sprintf("%d", sp.n)), render.Text(""))
		keys := []string{"username", "password", "host"}[:min(sp.n, 3)]
		if sp.typ == "kubernetes.io/tls" {
			keys = []string{"tls.crt", "tls.key"}
		}
		var fields []render.Field
		var y strings.Builder
		fmt.Fprintf(&y, "apiVersion: v1\nkind: Secret\nmetadata:\n  name: %s\n  namespace: %s\ntype: %s\ndata:\n", sp.name, sp.ns, sp.typ)
		for _, k := range keys {
			fields = append(fields, render.Field{Key: k, Value: render.MaskedValue, Attr: render.AttrMuted, SecretKey: true})
			fmt.Fprintf(&y, "  %s: %s\n", k, render.MaskedValue)
		}
		l.Objects = append(l.Objects, &Object{Row: r, YAML: y.String(), Details: render.Details{Sections: []render.Section{
			{Title: "Secret", Fields: []render.Field{{Key: "Type", Value: sp.typ}, {Key: "Keys", Value: fmt.Sprintf("%d", len(keys))}}},
			{Title: "Data", Fields: fields},
		}}})
	}
}

func (s *seeder) configMaps(specs []secretSpec) {
	l := s.list(resource.ConfigMaps, configMapColumns())
	for _, sp := range specs {
		r := s.row(resource.ConfigMaps, sp.ns, sp.name, sp.age, nil, render.HealthUnknown,
			render.Text(sp.name), render.Text(fmt.Sprintf("%d", sp.n)), render.Text(""))
		l.Objects = append(l.Objects, &Object{Row: r})
	}
}

type nodeSpec struct {
	name, status string
	h            render.Health
	roles, ip    string
	age          time.Duration
}

func (s *seeder) nodes(specs []nodeSpec) {
	l := s.list(resource.Nodes, nodeColumns())
	for _, sp := range specs {
		r := s.row(resource.Nodes, "", sp.name, sp.age, map[string]string{"kubernetes.io/hostname": sp.name}, sp.h,
			render.Text(sp.name), render.Cell{Text: sp.status, Health: sp.h}, render.Text(sp.roles), render.Text("v1.34.1"),
			render.Cell{Text: sp.ip, Attr: render.AttrCode}, render.Text("Debian GNU/Linux 12 (bookworm)"), render.Text(""))
		l.Objects = append(l.Objects, &Object{Row: r, Details: render.Details{Sections: []render.Section{
			{Title: "Node", Fields: []render.Field{
				{Key: "Status", Value: sp.status, Health: sp.h}, {Key: "Roles", Value: sp.roles},
				{Key: "Kubelet", Value: "v1.34.1"}, {Key: "Internal IP", Value: sp.ip, Attr: render.AttrCode},
				{Key: "Capacity", Value: "8 CPU · 16Gi memory · 110 pods"},
			}},
		}}})
	}
}

func (s *seeder) namespaces(age time.Duration) {
	l := s.list(resource.Namespaces, namespaceColumns())
	for _, ns := range s.ds.Namespaces {
		r := s.row(resource.Namespaces, "", ns, age, map[string]string{"kubernetes.io/metadata.name": ns}, render.HealthOK,
			render.Text(ns), render.Cell{Text: "Active", Health: render.HealthOK}, render.Text(""))
		l.Objects = append(l.Objects, &Object{Row: r})
	}
}

func (s *seeder) serviceAccounts() {
	l := s.list(resource.ServiceAccounts, serviceAccountColumns())
	seen := map[string]bool{}
	if slices.Contains(s.ds.Namespaces, "kube-system") && s.ctx != ContextProd {
		r := s.row(resource.ServiceAccounts, "kube-system", "ci-deployer", 180*day, nil, render.HealthUnknown,
			render.Text("ci-deployer"), render.Text("1"), render.Text(""))
		l.Objects = append(l.Objects, &Object{Row: r, Details: render.Details{Sections: []render.Section{
			{Title: "ServiceAccount", Fields: []render.Field{
				{Key: "Name", Value: "ci-deployer", Attr: render.AttrEmphasis},
				{Key: "Automount token", Value: "true", Health: render.HealthWarn},
				{Key: "Used by", Value: "GitHub Actions (OIDC)"},
			}},
		}}})
	}
	for _, o := range s.ds.Lists[resource.Deployments.ID()].Objects {
		key := o.Row.Namespace + "/" + o.Row.Name
		if seen[key] {
			continue
		}
		seen[key] = true
		r := s.row(resource.ServiceAccounts, o.Row.Namespace, o.Row.Name, 0, nil, render.HealthUnknown,
			render.Text(o.Row.Name), render.Text("0"), render.Text(""))
		r.Created = o.Row.Created
		l.Objects = append(l.Objects, &Object{Row: r, Details: render.Details{Sections: []render.Section{
			{Title: "ServiceAccount", Fields: []render.Field{
				{Key: "Name", Value: o.Row.Name, Attr: render.AttrEmphasis},
				{Key: "Automount token", Value: "false", Health: render.HealthOK},
			}},
		}}})
	}
}

func (s *seeder) statefulSet(ns, name, ready string, h render.Health, age time.Duration, img string) {
	l := s.list(resource.StatefulSets, statefulSetColumns())
	r := s.row(resource.StatefulSets, ns, name, age, map[string]string{"app": name}, h,
		render.Text(name), render.Cell{Text: ready, Health: h}, render.Cell{Text: img, Attr: render.AttrCode}, render.Text(""))
	l.Objects = append(l.Objects, &Object{Row: r})
}

func (s *seeder) jobs() {
	cj := s.list(resource.CronJobs, cronJobColumns())
	r := s.row(resource.CronJobs, "data", "backup", 60*day, map[string]string{"app": "backup"}, render.HealthUnknown,
		render.Text("backup"), render.Cell{Text: "0 3 * * *", Attr: render.AttrCode}, render.Text("False"), render.Text("9h"), render.Text(""))
	cj.Objects = append(cj.Objects, &Object{Row: r})
	jl := s.list(resource.Jobs, jobColumns())
	for i, spec := range []struct {
		name, comp, status string
		h                  render.Health
		age                time.Duration
	}{
		{"backup-29012345", "1/1", "Complete", render.HealthDone, 9 * hour},
		{"backup-29010905", "1/1", "Complete", render.HealthDone, 33 * hour},
		{"migrate-v14", "0/1", "Failed", render.HealthBad, 26 * hour},
	} {
		owner := types.UID("")
		if i < 2 {
			owner = r.UID
		}
		jr := s.row(resource.Jobs, "data", spec.name, spec.age, map[string]string{"app": strings.Split(spec.name, "-")[0]}, spec.h,
			render.Text(spec.name), render.Cell{Text: spec.comp, Health: spec.h}, render.Cell{Text: spec.status, Health: spec.h},
			render.Text("42s"), render.Cell{Text: "ghcr.io/acme/backup:1.0.0", Attr: render.AttrCode}, render.Text(""))
		jl.Objects = append(jl.Objects, &Object{Row: jr, Owner: owner})
	}
}

func (s *seeder) applications() {
	l := s.list(ApplicationKind, appColumns())
	for _, a := range []struct {
		name, sync, health string
		sh, hh             render.Health
	}{
		{"payments", "Synced", "Healthy", render.HealthOK, render.HealthOK},
		{"checkout", "OutOfSync", "Progressing", render.HealthWarn, render.HealthWarn},
		{"monitoring", "Synced", "Degraded", render.HealthOK, render.HealthBad},
	} {
		r := s.row(ApplicationKind, "argocd", a.name, 45*day, map[string]string{"team": a.name}, a.hh,
			render.Text(a.name), render.Cell{Text: a.sync, Health: a.sh}, render.Cell{Text: a.health, Health: a.hh},
			render.Cell{Text: suffix(a.name, 9, 7), Attr: render.AttrCode}, render.Text(""))
		l.Objects = append(l.Objects, &Object{Row: r})
	}
}

func (s *seeder) eventList() {
	l := s.list(resource.Events, eventListColumns())
	for _, kindID := range []string{resource.Pods.ID(), resource.Deployments.ID()} {
		src := s.ds.Lists[kindID]
		if src == nil {
			continue
		}
		short := "pod/"
		if kindID != resource.Pods.ID() {
			short = "deploy/"
		}
		for _, o := range src.Objects {
			for _, e := range o.Events {
				if e.Cells[1].Text != "Warning" && kindID != resource.Pods.ID() {
					continue
				}
				r := render.Row{
					UID: uidFor(string(e.UID), o.Row.Name), Namespace: o.Row.Namespace, Name: o.Row.Name + "." + suffix(e.Name, 1, 8),
					Created: e.Created, Health: e.Health,
					Cells: []render.Cell{render.Text(""), e.Cells[1], e.Cells[2], {Text: short + o.Row.Name, Attr: render.AttrMuted}, e.Cells[4]},
				}
				l.Objects = append(l.Objects, &Object{Row: r})
			}
		}
	}
	sort.SliceStable(l.Objects, func(i, j int) bool { return l.Objects[i].Row.Created.After(l.Objects[j].Row.Created) })
}
