package engine

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"
	appsv1 "k8s.io/api/apps/v1"
	authv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/cluster/clustertest"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	// Pooled API connections live in client-go's process-wide transport
	// cache (integration tests); they are not per-session goroutines.
	goleak.VerifyTestMain(m,
		goleak.IgnoreAnyFunction("golang.org/x/net/http2.(*ClientConn).readLoop"),
		goleak.IgnoreAnyFunction("net/http.(*persistConn).readLoop"),
		goleak.IgnoreAnyFunction("net/http.(*persistConn).writeLoop"),
	)
}

const secretValue = "s3cr3t-do-not-show"

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func objMeta(ns, name, uid string, lbls map[string]string, owner types.UID) metav1.ObjectMeta {
	m := metav1.ObjectMeta{
		Namespace: ns, Name: name, UID: types.UID(uid), Labels: lbls, ResourceVersion: "1",
		CreationTimestamp: metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
		ManagedFields:     []metav1.ManagedFieldsEntry{{Manager: "kubectl"}},
	}
	if owner != "" {
		m.OwnerReferences = []metav1.OwnerReference{{UID: owner, Name: "owner", Kind: "X", APIVersion: "v1"}}
	}
	return m
}

func podOn(ns, name, node string, lbls map[string]string, owner types.UID) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: objMeta(ns, name, "uid-"+name, lbls, owner),
		Spec:       corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "app", Image: "nginx"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

func fixtures() []runtime.Object {
	api := map[string]string{"app": "api"}
	sel := &metav1.LabelSelector{MatchLabels: api}
	return []runtime.Object{
		&corev1.Namespace{ObjectMeta: objMeta("", "payments", "uid-ns-payments", nil, "")},
		&corev1.Namespace{ObjectMeta: objMeta("", "tooling", "uid-ns-tooling", nil, "")},
		&corev1.Node{ObjectMeta: objMeta("", "n1", "uid-n1", nil, "")},
		&appsv1.Deployment{ObjectMeta: objMeta("payments", "api", "uid-deploy-api", api, ""), Spec: appsv1.DeploymentSpec{Selector: sel}},
		&appsv1.ReplicaSet{ObjectMeta: objMeta("payments", "api-rs", "uid-rs", api, "uid-deploy-api"), Spec: appsv1.ReplicaSetSpec{Selector: sel}},
		podOn("payments", "api-1", "n1", api, "uid-rs"),
		podOn("payments", "api-2", "n1", api, "uid-rs"),
		podOn("payments", "api-3", "n2", api, "uid-rs"),
		podOn("payments", "db-0", "n2", map[string]string{"app": "db"}, "uid-sts"),
		podOn("tooling", "report-1-x", "n1", map[string]string{"job-name": "report-1"}, "uid-job-report-1"),
		&appsv1.StatefulSet{ObjectMeta: objMeta("payments", "db", "uid-sts", nil, ""), Spec: appsv1.StatefulSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "db"}},
		}},
		&corev1.Service{ObjectMeta: objMeta("payments", "api", "uid-svc-api", nil, ""), Spec: corev1.ServiceSpec{Selector: api}},
		&corev1.Service{ObjectMeta: objMeta("payments", "manual", "uid-svc-manual", nil, "")},
		&batchv1.CronJob{ObjectMeta: objMeta("tooling", "report", "uid-cj", nil, "")},
		&batchv1.Job{ObjectMeta: objMeta("tooling", "report-1", "uid-job-report-1", nil, "uid-cj")},
		&batchv1.Job{ObjectMeta: objMeta("tooling", "migrate", "uid-job-migrate", nil, "")},
		&corev1.Secret{
			ObjectMeta: func() metav1.ObjectMeta {
				m := objMeta("payments", "db-credentials", "uid-secret", nil, "")
				m.Annotations = map[string]string{corev1.LastAppliedConfigAnnotation: `{"stringData":{"password":"` + secretValue + `"}}`}
				return m
			}(),
			Data:       map[string][]byte{"password": []byte(secretValue), "username": []byte("admin")},
			StringData: map[string]string{"token": secretValue},
		},
		event("payments", "ev-old", "uid-api-1", "Pod", "api-1", time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC), "Scheduled"),
		event("payments", "ev-new", "uid-api-1", "Pod", "api-1", time.Date(2026, 1, 1, 2, 0, 0, 0, time.UTC), "BackOff"),
		event("payments", "ev-nouid", "", "Pod", "api-1", time.Date(2026, 1, 1, 1, 30, 0, 0, time.UTC), "Pulled"),
		event("payments", "ev-prev", "uid-previous-api-1", "Pod", "api-1", time.Date(2026, 1, 1, 0, 30, 0, 0, time.UTC), "Killing"),
		event("payments", "ev-other", "uid-api-2", "Pod", "api-2", time.Date(2026, 1, 1, 3, 0, 0, 0, time.UTC), "Started"),
	}
}

func event(ns, name, uid, kind, objName string, at time.Time, reason string) *corev1.Event {
	return &corev1.Event{
		ObjectMeta:     objMeta(ns, name, "uid-"+name, nil, ""),
		InvolvedObject: corev1.ObjectReference{Kind: kind, Namespace: ns, Name: objName, UID: types.UID(uid)},
		Reason:         reason, LastTimestamp: metav1.NewTime(at), Type: corev1.EventTypeNormal,
	}
}

var widgetGVR = schema.GroupVersionResource{Group: "vigie.test", Version: "v1", Resource: "widgets"}

func widgetCRD() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
		"metadata": map[string]any{"name": "widgets.vigie.test"},
		"spec": map[string]any{
			"group": "vigie.test",
			"versions": []any{map[string]any{
				"name": "v1",
				"additionalPrinterColumns": []any{
					map[string]any{"name": "Size", "type": "integer", "jsonPath": ".spec.size"},
					map[string]any{"name": "Color", "type": "string", "jsonPath": ".spec.color", "priority": int64(1)},
				},
			}},
		},
	}}
}

func widget(name string, size int64) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "vigie.test/v1", "kind": "Widget",
		"metadata": map[string]any{"name": name, "namespace": "payments", "uid": "uid-" + name, "resourceVersion": "1"},
		"spec":     map[string]any{"size": size, "color": "blue"},
	}}
}

func newCluster(objs ...runtime.Object) *clustertest.Cluster {
	if objs == nil {
		objs = fixtures()
	}
	crds := []clustertest.CRD{{GVR: widgetGVR, Kind: "Widget", Namespaced: true, ShortNames: []string{"wd"}}}
	return clustertest.NewCluster(objs, crds, widgetCRD(), widget("w1", 3), widget("w2", 5))
}

type testEnv struct {
	e        *engine
	clusters map[string]*clustertest.Cluster
	factory  *clustertest.Factory
	clk      *clock
}

func newEnv(t *testing.T, mutate func(*Options), clusters map[string]*clustertest.Cluster) *testEnv {
	t.Helper()
	if clusters == nil {
		clusters = map[string]*clustertest.Cluster{"alpha": newCluster(), "beta": newCluster()}
	}
	f := clustertest.NewFactory(clusters)
	clk := &clock{t: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)}
	opts := Options{
		Kubeconfig:    clustertest.WriteKubeconfig(t, "alpha", "beta"),
		ClientFactory: f.NewClients,
		Now:           clk.Now,
	}
	if mutate != nil {
		mutate(&opts)
	}
	eng, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(eng.Close)
	return &testEnv{e: eng.(*engine), clusters: clusters, factory: f, clk: clk}
}

// waitList polls List until cond holds.
func waitList(t *testing.T, e Engine, q Query, cond func(Snapshot) bool) Snapshot {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var s Snapshot
	for time.Now().Before(deadline) {
		s = e.List(q)
		if cond(s) {
			return s
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out; last snapshot: synced=%v forbidden=%v err=%v rows=%d", s.Synced, s.Forbidden, s.Err, len(s.Rows))
	return s
}

func synced(s Snapshot) bool { return s.Synced }

func names(rows []render.Row) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Name
	}
	return out
}

func TestSessionAndContexts(t *testing.T) {
	env := newEnv(t, func(o *Options) {
		o.ContextPolicy = func(name string) (map[string]string, bool, bool) {
			if name == "alpha" {
				return map[string]string{"env": "prod"}, true, false
			}
			return nil, false, false
		}
	}, nil)
	info, err := env.e.Session()
	if err != nil {
		t.Fatal(err)
	}
	if info.ID != 1 || info.Context != "alpha" || info.Cluster != "alpha-cluster" || info.User != "alpha-user" ||
		info.Namespace != "default" || info.Server != "https://alpha.invalid" || !info.Protected || info.Labels["env"] != "prod" {
		t.Fatalf("info = %+v", info)
	}
	ctxs, err := env.e.Contexts()
	if err != nil || len(ctxs) != 2 {
		t.Fatalf("contexts = %+v %v", ctxs, err)
	}
	if !ctxs[0].Active || !ctxs[0].Current || !ctxs[0].Protected || ctxs[1].Active {
		t.Fatalf("contexts = %+v", ctxs)
	}
}

func TestListFiltersAndOnDemand(t *testing.T) {
	env := newEnv(t, nil, nil)
	e := env.e
	c := e.mgr.Active().Cache()
	if c.IsRunning(resource.ConfigMaps, "") {
		t.Fatal("configmaps informer started before use")
	}
	s := waitList(t, e, Query{Kind: resource.Pods, Namespace: "payments"}, func(s Snapshot) bool { return s.Synced && len(s.Rows) == 4 })
	if s.SessionID != 1 || len(s.Columns) == 0 || s.Kind.ID() != "pods" || s.Err != nil || s.Forbidden {
		t.Fatalf("snapshot = %+v", s)
	}
	if !slices.Equal(names(s.Rows), []string{"api-1", "api-2", "api-3", "db-0"}) {
		t.Fatalf("rows = %v", names(s.Rows))
	}
	for _, r := range s.Rows {
		if len(r.Cells) != len(s.Columns) {
			t.Fatalf("row %s has %d cells for %d columns", r.Name, len(r.Cells), len(s.Columns))
		}
	}
	cases := []struct {
		q    Query
		want []string
	}{
		{Query{Kind: resource.Pods, Namespace: "payments", LabelSelector: "app=api"}, []string{"api-1", "api-2", "api-3"}},
		{Query{Kind: resource.Pods, Namespace: "payments", LabelSelector: "app!=api"}, []string{"db-0"}},
		{Query{Kind: resource.Pods, NodeName: "n1"}, []string{"api-1", "api-2", "report-1-x"}},
		{Query{Kind: resource.Pods, Namespace: "payments", OwnerUID: "uid-rs"}, []string{"api-1", "api-2", "api-3"}},
		{Query{Kind: resource.Pods, Namespace: "tooling"}, []string{"report-1-x"}},
	}
	for _, tc := range cases {
		got := names(e.List(tc.q).Rows)
		if !slices.Equal(got, tc.want) {
			t.Errorf("List(%+v) = %v, want %v", tc.q, got, tc.want)
		}
	}
	if s := e.List(Query{Kind: resource.Pods, LabelSelector: "app in ("}); s.Err == nil {
		t.Fatal("invalid selector accepted")
	}
	s = waitList(t, e, Query{Kind: resource.ConfigMaps, Namespace: "payments"}, synced)
	if !c.IsRunning(resource.ConfigMaps, "") {
		t.Fatal("configmaps informer not started on demand")
	}
	if s := e.List(Query{}); s.Err == nil {
		t.Fatal("empty kind accepted")
	}
}

func TestRowCacheReusesRenderedRows(t *testing.T) {
	env := newEnv(t, nil, nil)
	q := Query{Kind: resource.Pods, Namespace: "payments"}
	s1 := waitList(t, env.e, q, func(s Snapshot) bool { return s.Synced && len(s.Rows) == 4 && !hasPending(s) })
	s2 := env.e.List(q)
	if &s1.Rows[0].Cells[0] != &s2.Rows[0].Cells[0] {
		t.Fatal("unchanged object re-rendered")
	}
	kube := env.clusters["alpha"].Kube
	p, _ := kube.CoreV1().Pods("payments").Get(t.Context(), "api-1", metav1.GetOptions{})
	p.ResourceVersion = "2"
	p.Labels["extra"] = "yes"
	if _, err := kube.CoreV1().Pods("payments").Update(t.Context(), p, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	s3 := waitList(t, env.e, q, func(s Snapshot) bool { return s.Rows[0].Labels["extra"] == "yes" })
	if &s3.Rows[0].Cells[0] == &s1.Rows[0].Cells[0] {
		t.Fatal("changed object not re-rendered")
	}
}

func TestDrill(t *testing.T) {
	env := newEnv(t, nil, nil)
	e := env.e
	for _, k := range []resource.Kind{resource.Deployments, resource.StatefulSets, resource.Services, resource.CronJobs, resource.Jobs, resource.ReplicaSets} {
		waitList(t, e, Query{Kind: k}, synced)
	}
	waitList(t, e, Query{Kind: resource.Pods}, synced)
	cases := []struct {
		ref       resource.Ref
		title     string
		wantKind  string
		wantNames []string
	}{
		{resource.Ref{Kind: "deployments.apps", Namespace: "payments", Name: "api"}, "deploy/api", "pods", []string{"api-1", "api-2", "api-3"}},
		{resource.Ref{Kind: "statefulsets.apps", Namespace: "payments", Name: "db"}, "sts/db", "pods", []string{"db-0"}},
		{resource.Ref{Kind: "replicasets.apps", Namespace: "payments", Name: "api-rs"}, "rs/api-rs", "pods", []string{"api-1", "api-2", "api-3"}},
		{resource.Ref{Kind: "services", Namespace: "payments", Name: "api"}, "svc/api", "pods", []string{"api-1", "api-2", "api-3"}},
		{resource.Ref{Kind: "jobs.batch", Namespace: "tooling", Name: "report-1"}, "job/report-1", "pods", []string{"report-1-x"}},
		{resource.Ref{Kind: "cronjobs.batch", Namespace: "tooling", Name: "report"}, "cj/report", "jobs.batch", []string{"report-1"}},
		{resource.Ref{Kind: "nodes", Name: "n1"}, "no/n1", "pods", []string{"api-1", "api-2", "report-1-x"}},
		{resource.Ref{Kind: "namespaces", Name: "tooling"}, "ns/tooling", "pods", []string{"report-1-x"}},
	}
	for _, tc := range cases {
		q, ok := e.Drill(tc.ref)
		if !ok {
			t.Errorf("Drill(%s) not ok", tc.ref)
			continue
		}
		if q.Title != tc.title || q.Kind.ID() != tc.wantKind {
			t.Errorf("Drill(%s) = title %q kind %q", tc.ref, q.Title, q.Kind.ID())
		}
		got := names(waitList(t, e, q, synced).Rows)
		if !slices.Equal(got, tc.wantNames) {
			t.Errorf("Drill(%s) rows = %v, want %v", tc.ref, got, tc.wantNames)
		}
	}
	for _, ref := range []resource.Ref{
		{Kind: "services", Namespace: "payments", Name: "manual"},
		{Kind: "pods", Namespace: "payments", Name: "api-1"},
		{Kind: "deployments.apps", Namespace: "payments", Name: "missing"},
	} {
		if _, ok := e.Drill(ref); ok {
			t.Errorf("Drill(%s) should not be ok", ref)
		}
	}
}

func TestContainers(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	p := podOn("payments", "multi", "n1", nil, "")
	p.Spec.InitContainers = []corev1.Container{{Name: "setup", Image: "busybox"}, {Name: "proxy", Image: "envoy", RestartPolicy: &always}}
	p.Spec.Containers = []corev1.Container{{Name: "app", Image: "nginx", Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 80}}}, {Name: "worker", Image: "busybox"}}
	p.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debug", Image: "busybox"}}}
	started := metav1.NewTime(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	p.Status.InitContainerStatuses = []corev1.ContainerStatus{
		{Name: "setup", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Completed", StartedAt: started}}},
		{Name: "proxy", Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: started}}},
	}
	p.Status.ContainerStatuses = []corev1.ContainerStatus{
		{Name: "app", Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: started}}},
		{Name: "worker", RestartCount: 4, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 1}}},
	}
	objs := append(fixtures(), p)
	env := newEnv(t, nil, map[string]*clustertest.Cluster{"alpha": newCluster(objs...)})
	waitList(t, env.e, Query{Kind: resource.Pods}, synced)
	ref := resource.Ref{Kind: "pods", Namespace: "payments", Name: "multi", UID: "uid-multi"}
	s := env.e.Containers(ref)
	if s.Err != nil || s.Kind.ID() != "containers" || len(s.Columns) == 0 {
		t.Fatalf("snapshot = %+v", s)
	}
	type want struct {
		name, typ, state string
		health           render.Health
	}
	wants := []want{
		{"setup", "init", "Completed", render.HealthDone},
		{"proxy", "sidecar", "Running", render.HealthOK},
		{"app", "main", "Running", render.HealthOK},
		{"worker", "main", "CrashLoopBackOff", render.HealthBad},
		{"debug", "ephemeral", "Waiting", render.HealthWarn},
	}
	if len(s.Rows) != len(wants) {
		t.Fatalf("rows = %d", len(s.Rows))
	}
	for i, w := range wants {
		r := s.Rows[i]
		if r.Cells[0].Text != w.name || r.Cells[1].Text != w.typ || r.Cells[4].Text != w.state || r.Health != w.health {
			t.Errorf("row %d = %v / %v, want %+v", i, cellTexts(r), r.Health, w)
		}
		if len(r.Cells) != len(s.Columns) {
			t.Errorf("row %d: %d cells for %d columns", i, len(r.Cells), len(s.Columns))
		}
		pod, c, ok := resource.ParseContainerRef(r.Ref(s.Kind))
		if !ok || pod.Name != "multi" || pod.UID != "uid-multi" || c != w.name {
			t.Errorf("row %d ref = %+v", i, r.Ref(s.Kind))
		}
	}
	if s.Rows[2].Cells[6].Text != "http:80/TCP" || s.Rows[3].Cells[5].Text != "4" || s.Rows[3].Cells[7].Text != "Error (exit 1)" {
		t.Errorf("cells = %v / %v", cellTexts(s.Rows[2]), cellTexts(s.Rows[3]))
	}
	if s := env.e.Containers(resource.Ref{Kind: "deployments.apps", Name: "x"}); s.Err == nil {
		t.Error("containers of a non-pod accepted")
	}
}

func cellTexts(r render.Row) []string {
	out := make([]string, len(r.Cells))
	for i, c := range r.Cells {
		out[i] = c.Text
	}
	return out
}

func TestEvents(t *testing.T) {
	env := newEnv(t, nil, nil)
	waitList(t, env.e, Query{Kind: resource.Events}, synced)
	s := env.e.Events(resource.Ref{Kind: "pods", Namespace: "payments", Name: "api-1", UID: "uid-api-1"})
	if s.Err != nil || !s.Synced {
		t.Fatalf("snapshot = %+v", s)
	}
	// UID match, plus UID-less events matched by kind/namespace/name; an
	// event about a previous pod with the same name is excluded.
	if got := names(s.Rows); !slices.Equal(got, []string{"ev-new", "ev-nouid", "ev-old"}) {
		t.Fatalf("events by UID = %v", got)
	}
	s = env.e.Events(resource.Ref{Kind: "pods", Namespace: "payments", Name: "api-1"})
	if got := names(s.Rows); !slices.Equal(got, []string{"ev-new", "ev-nouid", "ev-old", "ev-prev"}) {
		t.Fatalf("events by name = %v", got)
	}
	if s := env.e.Events(resource.Ref{Kind: "deployments.apps", Namespace: "payments", Name: "api-1"}); len(s.Rows) != 0 {
		t.Fatalf("kind not checked: %v", names(s.Rows))
	}
}

func TestSecretValuesNeverLeak(t *testing.T) {
	env := newEnv(t, nil, nil)
	q := Query{Kind: resource.Secrets, Namespace: "payments"}
	s := waitList(t, env.e, q, func(s Snapshot) bool { return s.Synced && len(s.Rows) == 1 })
	ref := s.Rows[0].Ref(s.Kind)
	obj, err := env.e.mgr.Active().Cache().Get(resource.Secrets, "payments", "db-credentials")
	if err != nil {
		t.Fatal(err)
	}
	sec := obj.(*corev1.Secret)
	if len(sec.Data) != 2 || len(sec.Data["password"]) != 0 || sec.StringData != nil || len(sec.Annotations) != 0 {
		t.Fatalf("cached secret holds values: %+v", sec)
	}
	texts := []string{strings.Join(cellTexts(s.Rows[0]), " ")}
	y, err := env.e.YAML(ref)
	if err != nil {
		t.Fatal(err)
	}
	texts = append(texts, y)
	d, err := env.e.Describe(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(d, "password:") || !strings.Contains(d, "username:") {
		t.Fatalf("describe lost the keys:\n%s", d)
	}
	texts = append(texts, d)
	det, err := env.e.Details(ref)
	if err != nil {
		t.Fatal(err)
	}
	for _, sec := range det.Sections {
		for _, f := range sec.Fields {
			texts = append(texts, f.Key+"="+f.Value)
		}
	}
	for _, txt := range texts {
		if strings.Contains(txt, secretValue) || strings.Contains(txt, "YWRtaW4") || strings.Contains(txt, "admin") {
			t.Fatalf("secret value leaked in %q", txt)
		}
	}
}

func TestSubscribeAndSwitchContext(t *testing.T) {
	env := newEnv(t, nil, nil)
	e := env.e
	q := Query{Kind: resource.ConfigMaps, Namespace: "payments"}
	ch, unsub := e.Subscribe(q)
	waitList(t, e, q, synced)
	drainChanges(ch)
	kube := env.clusters["alpha"].Kube
	for i := range 20 {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "cm-" + string(rune('a'+i))}}
		if _, err := kube.CoreV1().ConfigMaps("payments").Create(t.Context(), cm, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case c := <-ch:
		if c.SessionID != 1 {
			t.Fatalf("change session = %d", c.SessionID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no change notification")
	}
	if len(ch) > 1 {
		t.Fatal("notifications not coalesced")
	}

	info, err := e.SwitchContext(t.Context(), "beta")
	if err != nil || info.ID != 2 || info.Context != "beta" {
		t.Fatalf("switch = %+v %v", info, err)
	}
	if s := e.List(Query{Kind: resource.Pods}); s.SessionID != 2 {
		t.Fatalf("snapshot session = %d", s.SessionID)
	}
	// The old subscription still reports its own (stale) session ID.
	if _, err := kube.CoreV1().ConfigMaps("payments").Create(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "late"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case c := <-ch:
		if c.SessionID != 1 {
			t.Fatalf("stale subscription session = %d", c.SessionID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("old session not kept warm")
	}
	info, err = e.SwitchContext(t.Context(), "alpha")
	if err != nil || info.ID != 3 {
		t.Fatalf("switch back = %+v %v", info, err)
	}
	if env.factory.Built("alpha") != 1 {
		t.Fatalf("warm session reconnected: %d", env.factory.Built("alpha"))
	}
	unsub()
	for range ch {
	}
	unsub() // idempotent

	ch2, _ := e.Subscribe(Query{Kind: resource.Pods})
	e.Close()
	for range ch2 {
	}
	if _, err := e.Session(); !errors.Is(err, ErrNoSession) {
		t.Fatalf("Session after Close = %v", err)
	}
}

func drainChanges(ch <-chan Change) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func TestInformerTTLRestartAndSubscription(t *testing.T) {
	env := newEnv(t, func(o *Options) { o.CacheIdleTTL = time.Minute }, nil)
	e := env.e
	c := e.mgr.Active().Cache()
	q := Query{Kind: resource.ConfigMaps, Namespace: "payments"}
	waitList(t, e, q, synced)
	waitList(t, e, Query{Kind: resource.Pods}, synced)

	env.clk.Advance(2 * time.Minute)
	c.Sweep()
	if c.IsRunning(resource.ConfigMaps, "") {
		t.Fatal("idle informer not stopped")
	}
	if !c.IsRunning(resource.Pods, "") {
		t.Fatal("pods must stay hot")
	}

	// A subscription restarts the informer and keeps it alive past the TTL.
	ch, unsub := e.Subscribe(q)
	defer unsub()
	waitList(t, e, q, synced)
	env.clk.Advance(time.Hour)
	c.Sweep()
	if !c.IsRunning(resource.ConfigMaps, "") {
		t.Fatal("subscribed informer stopped")
	}
	drainChanges(ch)
	if _, err := env.clusters["alpha"].Kube.CoreV1().ConfigMaps("payments").Create(t.Context(),
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "after"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("subscription lost")
	}
}

func TestForbiddenSnapshotAndNamespacesFallback(t *testing.T) {
	cl := newCluster()
	forbid := func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() == "" {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: a.GetResource().Resource}, "", errors.New("rbac"))
		}
		return false, nil, nil
	}
	cl.Kube.PrependReactor("list", "configmaps", forbid)
	cl.Kube.PrependReactor("list", "namespaces", forbid)
	env := newEnv(t, nil, map[string]*clustertest.Cluster{"alpha": cl})
	s := waitList(t, env.e, Query{Kind: resource.ConfigMaps}, func(s Snapshot) bool { return s.Forbidden })
	if s.Err != nil || len(s.Rows) != 0 {
		t.Fatalf("forbidden snapshot = %+v", s)
	}
	waitList(t, env.e, Query{Kind: resource.ConfigMaps, Namespace: "payments"}, func(s Snapshot) bool { return s.Synced && !s.Forbidden })
	deadline := time.Now().Add(5 * time.Second)
	for {
		ns, err := env.e.Namespaces()
		if err != nil {
			t.Fatal(err)
		}
		if slices.Equal(ns, []string{"default"}) && env.e.mgr.Active().Cache().Forbidden(resource.Namespaces, "") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("namespaces = %v", ns)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestNamespaces(t *testing.T) {
	env := newEnv(t, nil, nil)
	deadline := time.Now().Add(5 * time.Second)
	for {
		ns, err := env.e.Namespaces()
		if err == nil && slices.Equal(ns, []string{"payments", "tooling"}) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("namespaces = %v %v", ns, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestKindsPermissionFiltered(t *testing.T) {
	cl := newCluster()
	cl.Kube.PrependReactor("create", "selfsubjectrulesreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authv1.SelfSubjectRulesReview{Status: authv1.SubjectRulesReviewStatus{ResourceRules: []authv1.ResourceRule{
			{Verbs: []string{"list"}, APIGroups: []string{"", "apps"}, Resources: []string{"pods", "deployments"}},
		}}}, nil
	})
	cl.Kube.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		ra := a.(k8stesting.CreateAction).GetObject().(*authv1.SelfSubjectAccessReview).Spec.ResourceAttributes
		return true, &authv1.SelfSubjectAccessReview{Status: authv1.SubjectAccessReviewStatus{Allowed: ra.Resource == "nodes"}}, nil
	})
	env := newEnv(t, nil, map[string]*clustertest.Cluster{"alpha": cl})
	deadline := time.Now().Add(5 * time.Second)
	for {
		var ids []string
		for _, k := range env.e.Kinds() {
			ids = append(ids, k.ID())
		}
		if slices.Equal(ids, []string{"deployments.apps", "nodes", "pods"}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("kinds = %v", ids)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if k, ok := env.e.LookupKind("wd"); !ok || !k.CRD {
		t.Fatalf("LookupKind(wd) = %+v %v", k, ok)
	}
	if k, ok := env.e.LookupKind("deploy"); !ok || k.ID() != "deployments.apps" {
		t.Fatalf("LookupKind(deploy) = %+v", k)
	}
}

func TestCRDPrinterColumns(t *testing.T) {
	env := newEnv(t, nil, nil)
	k, ok := env.e.LookupKind("widgets")
	if !ok {
		t.Fatal("CRD kind not discovered")
	}
	q := Query{Kind: k, Namespace: "payments"}
	ch, unsub := env.e.Subscribe(q)
	defer unsub()
	s := waitList(t, env.e, q, func(s Snapshot) bool {
		return s.Synced && len(s.Rows) == 2 && slices.ContainsFunc(s.Columns, func(c render.Column) bool { return c.Title == "SIZE" || c.Title == "Size" })
	})
	if !slices.Equal(names(s.Rows), []string{"w1", "w2"}) {
		t.Fatalf("rows = %v", names(s.Rows))
	}
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("no notification")
	}
	cols := PrinterColumns(widgetCRD(), "v1")
	if len(cols) != 2 || cols[0].JSONPath != ".spec.size" || cols[1].Priority != 1 || cols[0].Type != "integer" {
		t.Fatalf("printer columns = %+v", cols)
	}
	if PrinterColumns(widgetCRD(), "v2") != nil {
		t.Fatal("unknown version has columns")
	}
	if _, err := env.e.YAML(resource.Ref{Kind: k.ID(), Namespace: "payments", Name: "w1"}); err != nil {
		t.Fatal(err)
	}
}

type fakeAction struct{ d action.Descriptor }

func (a fakeAction) Descriptor() action.Descriptor { return a.d }
func (fakeAction) Applies(resource.Kind) bool      { return true }
func (fakeAction) Preview(context.Context, action.Target) (action.Preview, error) {
	return action.Preview{}, nil
}
func (fakeAction) Run(context.Context, action.Target) (action.Result, error) {
	return action.Result{}, nil
}

type fakeRegistry struct{ actions []action.Action }

func (r *fakeRegistry) Register(a action.Action) error { r.actions = append(r.actions, a); return nil }
func (r *fakeRegistry) Unregister(string)              {}
func (r *fakeRegistry) Get(id string) (action.Action, bool) {
	for _, a := range r.actions {
		if a.Descriptor().ID == id {
			return a, true
		}
	}
	return nil, false
}
func (r *fakeRegistry) For(resource.Kind) []action.Action { return r.actions }

type fakeExecutor struct{ reg *fakeRegistry }

func (x fakeExecutor) Plan(_ context.Context, id string, t action.Target) (action.Plan, error) {
	a, ok := x.reg.Get(id)
	if !ok {
		return action.Plan{}, errors.New("unknown action")
	}
	return action.Plan{Action: a.Descriptor(), Target: t}, nil
}

func (fakeExecutor) Execute(context.Context, action.Plan) (action.Result, error) {
	return action.Result{Message: "done"}, nil
}

func TestActions(t *testing.T) {
	env := newEnv(t, nil, nil)
	if got := env.e.Actions(resource.Pods); got != nil {
		t.Fatalf("actions without registry = %v", got)
	}
	if _, err := env.e.Plan(t.Context(), "x", action.Target{}); !errors.Is(err, ErrNoActions) {
		t.Fatalf("Plan = %v", err)
	}
	if _, err := env.e.Execute(t.Context(), action.Plan{}); !errors.Is(err, ErrNoActions) {
		t.Fatalf("Execute = %v", err)
	}

	reg := &fakeRegistry{}
	_ = reg.Register(fakeAction{action.Descriptor{ID: "pod.delete", Writes: true, Destructive: true}})
	_ = reg.Register(fakeAction{action.Descriptor{ID: "pod.copy-name"}})
	ro := false
	var mu sync.Mutex
	env = newEnv(t, func(o *Options) {
		o.Actions, o.Executor = reg, fakeExecutor{reg}
		o.ContextPolicy = func(string) (map[string]string, bool, bool) { mu.Lock(); defer mu.Unlock(); return nil, false, ro }
	}, nil)
	if got := env.e.Actions(resource.Pods); len(got) != 2 {
		t.Fatalf("actions = %v", got)
	}
	p, err := env.e.Plan(t.Context(), "pod.delete", action.Target{})
	if err != nil || p.Target.Context != "alpha" || p.Blocked != "" {
		t.Fatalf("plan = %+v %v", p, err)
	}
	if res, err := env.e.Execute(t.Context(), p); err != nil || res.Message != "done" {
		t.Fatalf("execute = %+v %v", res, err)
	}
	mu.Lock()
	ro = true
	mu.Unlock()
	if got := env.e.Actions(resource.Pods); len(got) != 1 || got[0].ID != "pod.copy-name" {
		t.Fatalf("read-only actions = %v", got)
	}
	if p, _ := env.e.Plan(t.Context(), "pod.delete", action.Target{}); p.Blocked == "" {
		t.Fatal("write plan not blocked in read-only mode")
	}
	if _, err := env.e.Execute(t.Context(), p); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("execute in read-only = %v", err)
	}
	if info, _ := env.e.Session(); !info.ReadOnly {
		t.Fatal("session not read-only")
	}
}

func TestLazyAndUnreachable(t *testing.T) {
	f := clustertest.NewFactory(nil)
	eng, err := New(Options{Kubeconfig: clustertest.WriteKubeconfig(t, "alpha"), ClientFactory: f.NewClients, Lazy: true})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	if _, err := eng.Session(); !errors.Is(err, ErrNoSession) {
		t.Fatalf("lazy session = %v", err)
	}
	if s := eng.List(Query{Kind: resource.Pods}); !errors.Is(s.Err, ErrNoSession) {
		t.Fatalf("lazy list = %v", s.Err)
	}
	if len(eng.Kinds()) != len(resource.Builtins()) {
		t.Fatal("kinds without session")
	}
	if _, ok := eng.LookupKind("po"); !ok {
		t.Fatal("lookup without session")
	}
	if f.Built("alpha") != 0 {
		t.Fatal("lazy engine connected")
	}
	if _, err := eng.SwitchContext(t.Context(), "alpha"); err != nil {
		t.Fatal(err)
	}

	if _, err := New(Options{Kubeconfig: clustertest.WriteKubeconfig(t, "alpha"), Context: "nope", ClientFactory: f.NewClients}); err == nil {
		t.Fatal("unknown context accepted")
	}
}

func TestDescribeSecretStripsValues(t *testing.T) {
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "a", Labels: map[string]string{"a": "b"},
			Annotations: map[string]string{corev1.LastAppliedConfigAnnotation: secretValue}},
		Data: map[string][]byte{"k": []byte(secretValue)}, Type: corev1.SecretTypeOpaque,
	}
	out := DescribeSecret(sec)
	if strings.Contains(out, secretValue) || !strings.Contains(out, "k:") || !strings.Contains(out, "a=b") {
		t.Fatalf("describe:\n%s", out)
	}
	if string(sec.Data["k"]) != secretValue {
		t.Fatal("DescribeSecret mutated its input")
	}
}

// TestStartOffline: an unreachable initial context does not stop the
// engine with StartOffline; Session says why, and switching to a reachable
// context recovers.
func TestStartOffline(t *testing.T) {
	f := clustertest.NewFactory(nil)
	down := errors.New("connection refused")
	factory := func(cfg *rest.Config) (cluster.Clients, error) {
		if strings.Contains(cfg.Host, "alpha") {
			return cluster.Clients{}, down
		}
		return f.NewClients(cfg)
	}
	kc := clustertest.WriteKubeconfig(t, "alpha", "beta")
	if _, err := New(Options{Kubeconfig: kc, ClientFactory: factory}); err == nil {
		t.Fatal("unreachable initial context accepted without StartOffline")
	}
	eng, err := New(Options{Kubeconfig: kc, ClientFactory: factory, StartOffline: true})
	if err != nil {
		t.Fatalf("StartOffline: %v", err)
	}
	defer eng.Close()
	_, err = eng.Session()
	if !errors.Is(err, ErrNoSession) || !errors.Is(err, down) {
		t.Fatalf("Session = %v, want ErrNoSession wrapping the cause", err)
	}
	if cs, err := eng.Contexts(); err != nil || len(cs) != 2 {
		t.Fatalf("contexts without a session = %v, %v", cs, err)
	}
	if _, err := eng.SwitchContext(t.Context(), "beta"); err != nil {
		t.Fatal(err)
	}
	if s, err := eng.Session(); err != nil || s.Context != "beta" {
		t.Fatalf("after switching: %+v, %v", s, err)
	}
}
