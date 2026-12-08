package engine

import (
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"
	metricsv1beta1 "k8s.io/metrics/pkg/apis/metrics/v1beta1"
	metricsclient "k8s.io/metrics/pkg/client/clientset/versioned"
	metricsfake "k8s.io/metrics/pkg/client/clientset/versioned/fake"

	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/cluster/clustertest"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// fakeMetrics serves PodMetrics and NodeMetrics from mutable usage tables,
// with a timestamp that advances on every request.
type fakeMetrics struct {
	mu        sync.Mutex
	pods      map[string]map[string]corev1.ResourceList // "ns/pod" → container → usage
	nodes     map[string]corev1.ResourceList
	tick      int
	podLists  atomic.Int32
	nodeLists atomic.Int32
	podErr    error
	nodeErr   error
	cs        *metricsfake.Clientset
}

func usage(cpu, mem string) corev1.ResourceList {
	return corev1.ResourceList{corev1.ResourceCPU: apiresource.MustParse(cpu), corev1.ResourceMemory: apiresource.MustParse(mem)}
}

func newFakeMetrics() *fakeMetrics {
	f := &fakeMetrics{pods: map[string]map[string]corev1.ResourceList{}, nodes: map[string]corev1.ResourceList{}}
	f.cs = metricsfake.NewSimpleClientset()
	f.cs.PrependReactor("list", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		f.podLists.Add(1)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.podErr != nil {
			return true, nil, f.podErr
		}
		f.tick++
		ts := metav1.NewTime(time.Date(2026, 1, 2, 0, 0, f.tick, 0, time.UTC))
		list := &metricsv1beta1.PodMetricsList{}
		for key, containers := range f.pods {
			ns, name := splitKey(key)
			if a.GetNamespace() != "" && a.GetNamespace() != ns {
				continue
			}
			pm := metricsv1beta1.PodMetrics{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Timestamp: ts}
			for c, u := range containers {
				pm.Containers = append(pm.Containers, metricsv1beta1.ContainerMetrics{Name: c, Usage: u})
			}
			list.Items = append(list.Items, pm)
		}
		return true, list, nil
	})
	f.cs.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		f.nodeLists.Add(1)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.nodeErr != nil {
			return true, nil, f.nodeErr
		}
		f.tick++
		ts := metav1.NewTime(time.Date(2026, 1, 2, 0, 0, f.tick, 0, time.UTC))
		list := &metricsv1beta1.NodeMetricsList{}
		for name, u := range f.nodes {
			list.Items = append(list.Items, metricsv1beta1.NodeMetrics{ObjectMeta: metav1.ObjectMeta{Name: name}, Timestamp: ts, Usage: u})
		}
		return true, list, nil
	})
	return f
}

func splitKey(key string) (string, string) {
	for i := range len(key) {
		if key[i] == '/' {
			return key[:i], key[i+1:]
		}
	}
	return "", key
}

func (f *fakeMetrics) setPod(ns, name string, containers map[string]corev1.ResourceList) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if containers == nil {
		delete(f.pods, ns+"/"+name)
		return
	}
	f.pods[ns+"/"+name] = containers
}

// setNodeErr makes node metrics lists fail. Reactors cannot be added once
// the poller runs (client-go's fake reads its chain without a lock).
func (f *fakeMetrics) setNodeErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nodeErr = err
}

func (f *fakeMetrics) setPodErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.podErr = err
}

// withMetricsAPI adds metrics.k8s.io to the fake discovery of a cluster.
func withMetricsAPI(c *clustertest.Cluster) *clustertest.Cluster {
	c.Discovery.Resources = append(c.Discovery.Resources, &metav1.APIResourceList{
		GroupVersion: metricsGroupVersion,
		APIResources: []metav1.APIResource{
			{Name: "pods", Kind: "PodMetrics", Namespaced: true, Verbs: metav1.Verbs{"get", "list"}},
			{Name: "nodes", Kind: "NodeMetrics", Verbs: metav1.Verbs{"get", "list"}},
		},
	})
	return c
}

func resPod(ns, name string, req, lim corev1.ResourceList) *corev1.Pod {
	p := podOn(ns, name, "n1", map[string]string{"app": name}, "")
	p.Spec.Containers[0].Resources = corev1.ResourceRequirements{Requests: req, Limits: lim}
	return p
}

func metricsFixtures() []runtime.Object {
	objs := fixtures()
	node := &corev1.Node{ObjectMeta: objMeta("", "n2", "uid-n2", nil, "")}
	node.Status.Allocatable = usage("4", "8Gi")
	return append(objs, node,
		resPod("shop", "web", usage("100m", "64Mi"), usage("200m", "100Mi")),
		resPod("shop", "nolimit", usage("100m", "64Mi"), nil),
		resPod("shop", "idle", nil, nil),
	)
}

type metricsEnv struct {
	*testEnv
	fm      *fakeMetrics
	clients atomic.Int32
}

func newMetricsEnv(t *testing.T, history int) *metricsEnv {
	t.Helper()
	me := &metricsEnv{fm: newFakeMetrics()}
	clusters := map[string]*clustertest.Cluster{"alpha": withMetricsAPI(newCluster(metricsFixtures()...)), "beta": newCluster()}
	me.testEnv = newEnv(t, func(o *Options) {
		o.Metrics = MetricsOptions{
			Interval: 20 * time.Millisecond, IdleTTL: time.Minute, History: history,
			ClientFactory: func(*cluster.Session) (metricsclient.Interface, error) {
				me.clients.Add(1)
				return me.fm.cs, nil
			},
		}
	}, clusters)
	me.fm.setPod("shop", "web", map[string]corev1.ResourceList{"app": usage("150m", "96Mi")})
	me.fm.setPod("shop", "nolimit", map[string]corev1.ResourceList{"app": usage("12m", "34Mi")})
	me.fm.nodes["n2"] = usage("3800m", "2Gi")
	return me
}

func colIndex(cols []render.Column, id string) int {
	return slices.IndexFunc(cols, func(c render.Column) bool { return c.ID == id })
}

func rowByName(t *testing.T, s Snapshot, name string) render.Row {
	t.Helper()
	for _, r := range s.Rows {
		if r.Name == name {
			return r
		}
	}
	t.Fatalf("no row %s in %v", name, names(s.Rows))
	return render.Row{}
}

// metricsReady reports whether the metrics columns are there and the
// scope was polled (no pending metrics cell left).
func metricsReady(s Snapshot) bool {
	i := colIndex(s.Columns, MetricsCPUColumnID)
	if !s.Synced || i < 0 || len(s.Rows) == 0 {
		return false
	}
	for _, r := range s.Rows {
		if r.Cells[i].Pending {
			return false
		}
	}
	return true
}

func TestMetricsPodColumns(t *testing.T) {
	me := newMetricsEnv(t, 0)
	q := Query{Kind: resource.Pods, Namespace: "shop"}
	s := waitList(t, me.e, q, metricsReady)

	// Placement: right after SEC, before the first wide column.
	sec, cpu := colIndex(s.Columns, SecurityColumnID), colIndex(s.Columns, MetricsCPUColumnID)
	if sec < 0 || cpu != sec+1 || s.Columns[cpu+1].ID != MetricsMemColumnID {
		t.Fatalf("columns = %+v", s.Columns)
	}
	for i, id := range []string{MetricsCPURequestColumnID, MetricsCPULimitColumnID, MetricsMemRequestColumnID, MetricsMemLimitColumnID} {
		c := s.Columns[cpu+2+i]
		if c.ID != id || !c.Wide {
			t.Fatalf("column %d = %+v", cpu+2+i, c)
		}
	}
	if s.Columns[cpu].Wide || s.Columns[cpu].Title != "CPU" || s.Columns[cpu+1].Title != "MEM" {
		t.Fatalf("CPU/MEM columns = %+v", s.Columns[cpu:cpu+2])
	}
	if !s.Columns[cpu+6].Wide && cpu+6 < len(s.Columns) {
		t.Fatalf("column after metrics must be wide: %+v", s.Columns[cpu+6])
	}

	type want struct {
		cells []string
		cpuH  render.Health
		memH  render.Health
	}
	cases := map[string]want{
		// 150m of 200m = 75%; 96Mi of 100Mi = 96% → OOM risk.
		"web": {[]string{"150m", "96Mi", "150", "75", "150", "96"}, render.HealthUnknown, render.HealthBad},
		// No limit: n/a.
		"nolimit": {[]string{"12m", "34Mi", "12", MetricsCellNA, "53", MetricsCellNA}, render.HealthUnknown, render.HealthUnknown},
		// No sample.
		"idle": {[]string{"-", "-", "-", "-", "-", "-"}, render.HealthUnknown, render.HealthUnknown},
	}
	for name, w := range cases {
		r := rowByName(t, s, name)
		if len(r.Cells) != len(s.Columns) {
			t.Fatalf("%s: %d cells for %d columns", name, len(r.Cells), len(s.Columns))
		}
		var got []string
		for _, c := range r.Cells[cpu : cpu+6] {
			got = append(got, c.Text)
		}
		if !slices.Equal(got, w.cells) {
			t.Errorf("%s: cells = %v, want %v", name, got, w.cells)
		}
		if r.Cells[cpu].Health != w.cpuH || r.Cells[cpu+1].Health != w.memH {
			t.Errorf("%s: health cpu=%v mem=%v", name, r.Cells[cpu].Health, r.Cells[cpu+1].Health)
		}
	}
	if h := rowByName(t, s, "web").Cells[cpu+5].Health; h != render.HealthBad {
		t.Errorf("%%MEM/L health = %v", h)
	}
	if a := rowByName(t, s, "idle").Cells[cpu].Attr; !a.Has(render.AttrMuted) {
		t.Errorf("no-sample cell must be muted")
	}

}

func TestMetricsWarnThreshold(t *testing.T) {
	cases := []struct {
		usage, limit int64
		want         render.Health
	}{
		{79, 100, render.HealthUnknown}, {80, 100, render.HealthWarn}, {94, 100, render.HealthWarn},
		{95, 100, render.HealthBad}, {150, 100, render.HealthBad}, {50, 0, render.HealthUnknown},
	}
	for _, c := range cases {
		if got := percentHealth(c.usage, c.limit); got != c.want {
			t.Errorf("percentHealth(%d, %d) = %v, want %v", c.usage, c.limit, got, c.want)
		}
	}
	if FormatCPU(12) != "12m" || FormatMemory(34<<20+5) != "34Mi" || FormatMemory(0) != "0Mi" {
		t.Error("formatting")
	}
	// Container-level OOM risk even when the pod total is fine.
	p := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{
		{Name: "a", Resources: corev1.ResourceRequirements{Limits: usage("1", "100Mi")}},
		{Name: "b", Resources: corev1.ResourceRequirements{Limits: usage("1", "1Gi")}},
	}}}
	r := podResources(p)
	cpuH, memH := r.health(Usage{CPUMilli: 100, MemoryBytes: 110 << 20},
		map[string]Usage{"a": {CPUMilli: 50, MemoryBytes: 99 << 20}, "b": {CPUMilli: 50, MemoryBytes: 11 << 20}})
	if cpuH != render.HealthUnknown || memH != render.HealthBad {
		t.Errorf("container health cpu=%v mem=%v", cpuH, memH)
	}
}

func TestMetricsNodeColumns(t *testing.T) {
	me := newMetricsEnv(t, 0)
	s := waitList(t, me.e, Query{Kind: resource.Nodes}, metricsReady)
	cpu := colIndex(s.Columns, MetricsCPUColumnID)
	if cpu < 0 || s.Columns[cpu+2].ID != MetricsCPULimitColumnID || s.Columns[cpu+3].ID != MetricsMemLimitColumnID ||
		s.Columns[cpu+2].Title != "%CPU" {
		t.Fatalf("columns = %+v", s.Columns)
	}
	r := rowByName(t, s, "n2")
	got := []string{r.Cells[cpu].Text, r.Cells[cpu+1].Text, r.Cells[cpu+2].Text, r.Cells[cpu+3].Text}
	if !slices.Equal(got, []string{"3800m", "2048Mi", "95", "25"}) {
		t.Fatalf("n2 cells = %v", got)
	}
	if r.Cells[cpu].Health != render.HealthBad || r.Cells[cpu+1].Health != render.HealthUnknown {
		t.Errorf("node health cpu=%v mem=%v", r.Cells[cpu].Health, r.Cells[cpu+1].Health)
	}
	if n1 := rowByName(t, s, "n1"); n1.Cells[cpu].Text != MetricsCellNone {
		t.Errorf("n1 has no sample: %+v", n1.Cells[cpu])
	}
	m, ok := me.e.Metrics(resource.Ref{Kind: resource.Nodes.ID(), Name: "n2"})
	if !ok || m.Current.CPUMilli != 3800 || m.CPULimitMilli != 4000 || m.MemLimitBytes != 8<<30 || m.CPURequestMilli != 0 {
		t.Fatalf("node metrics = %+v, %v", m, ok)
	}
}

func TestMetricsHistoryAndRef(t *testing.T) {
	me := newMetricsEnv(t, 3)
	ref := resource.Ref{Kind: resource.Pods.ID(), Namespace: "shop", Name: "web"}
	deadline := time.Now().Add(5 * time.Second)
	var m Metrics
	for time.Now().Before(deadline) {
		var ok bool
		if m, ok = me.e.Metrics(ref); ok && len(m.History) == 3 && me.fm.podLists.Load() > 5 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(m.History) != 3 {
		t.Fatalf("history = %+v", m.History)
	}
	for i := 1; i < len(m.History); i++ {
		if !m.History[i].Time.After(m.History[i-1].Time) {
			t.Fatalf("history not oldest first: %+v", m.History)
		}
	}
	if m.Current != m.History[2] || m.Current.CPUMilli != 150 || m.Current.MemoryBytes != 96<<20 {
		t.Fatalf("current = %+v", m.Current)
	}
	if m.Containers["app"].CPUMilli != 150 || m.CPURequestMilli != 100 || m.CPULimitMilli != 200 ||
		m.MemRequestBytes != 64<<20 || m.MemLimitBytes != 100<<20 {
		t.Fatalf("metrics = %+v", m)
	}
	// Metrics returns copies.
	m.History[0].CPUMilli = -1
	if m2, _ := me.e.Metrics(ref); m2.History[0].CPUMilli == -1 {
		t.Fatal("history must be copied")
	}
	if _, ok := me.e.Metrics(resource.Ref{Kind: resource.Pods.ID(), Namespace: "shop", Name: "idle"}); ok {
		t.Fatal("no sample: ok must be false")
	}
	if _, ok := me.e.Metrics(resource.Ref{Kind: resource.Services.ID(), Namespace: "shop", Name: "web"}); ok {
		t.Fatal("services have no metrics")
	}
	// A deleted pod is forgotten at the next poll.
	me.fm.setPod("shop", "web", nil)
	waitFor(t, func() bool { _, ok := me.e.Metrics(ref); return !ok })
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestMetricsPollingLifecycle(t *testing.T) {
	me := newMetricsEnv(t, 0)
	ms := me.e.metrics(me.e.active)
	// Nothing polls before metrics are displayed.
	me.e.List(Query{Kind: resource.ConfigMaps, Namespace: "shop"})
	time.Sleep(100 * time.Millisecond)
	if me.fm.podLists.Load() != 0 || me.fm.nodeLists.Load() != 0 || ms.isRunning() {
		t.Fatal("metrics polled without a pod or node list")
	}

	// A subscription keeps polling alive past the idle TTL and is notified.
	q := Query{Kind: resource.Pods, Namespace: "shop"}
	ch, unsub := me.e.Subscribe(q)
	waitList(t, me.e, q, metricsReady)
	if me.fm.nodeLists.Load() != 0 {
		t.Fatal("nodes polled while only pods are displayed")
	}
	drain(ch)
	n := me.fm.podLists.Load()
	me.fm.setPod("shop", "web", map[string]corev1.ResourceList{"app": usage("50m", "10Mi")})
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("no change notified after a poll")
	}
	waitFor(t, func() bool { return me.fm.podLists.Load() > n+2 })
	me.clk.Advance(2 * time.Minute)
	time.Sleep(60 * time.Millisecond)
	if !ms.isRunning() {
		t.Fatal("poller stopped while subscribed")
	}

	// Unsubscribed and idle: the poller stops and forgets every sample.
	unsub()
	me.clk.Advance(2 * time.Minute)
	waitFor(t, func() bool { return !ms.isRunning() })
	ms.mu.Lock()
	left := len(ms.series)
	ms.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d series kept after idle", left)
	}
	n = me.fm.podLists.Load()
	time.Sleep(100 * time.Millisecond)
	if me.fm.podLists.Load() != n {
		t.Fatal("polled while idle")
	}

	// A new List starts it again: the first cells are pending, or already
	// hold a fresh sample when the first poll beat the snapshot (no stale
	// series survives the idle stop, checked above).
	s := me.e.List(q)
	if i := colIndex(s.Columns, MetricsCPUColumnID); i < 0 {
		t.Fatalf("restart: no CPU column in %+v", s.Columns)
	} else if c := rowByName(t, s, "web").Cells[i]; !c.Pending && c.Text != "50m" {
		t.Fatalf("restart: web CPU cell = %+v", c)
	}
	waitList(t, me.e, q, metricsReady)
	if me.clients.Load() != 1 {
		t.Fatalf("metrics client built %d times", me.clients.Load())
	}
}

func drain(ch <-chan Change) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func TestMetricsNamespaceScopes(t *testing.T) {
	me := newMetricsEnv(t, 0)
	waitList(t, me.e, Query{Kind: resource.Pods, Namespace: "shop"}, metricsReady)
	all := waitList(t, me.e, Query{Kind: resource.Pods}, metricsReady)
	if i := colIndex(all.Columns, MetricsCPUColumnID); rowByName(t, all, "web").Cells[i].Text != "150m" {
		t.Fatal("all-namespaces list must show metrics")
	}
	// With an all-namespaces scope, a round is a single request.
	me.fm.podLists.Store(0)
	waitFor(t, func() bool { return me.fm.podLists.Load() >= 3 })
	ms := me.e.metrics(me.e.active)
	ms.mu.Lock()
	polls := ms.lastPolls
	ms.mu.Unlock()
	if polls != 1 {
		t.Fatalf("requests per round = %d", polls)
	}
}

func TestMetricsForbidden(t *testing.T) {
	me := newMetricsEnv(t, 0)
	me.fm.setPodErr(apierrors.NewForbidden(schema.GroupResource{Group: "metrics.k8s.io", Resource: "pods"}, "", errors.New("no")))
	q := Query{Kind: resource.Pods, Namespace: "shop"}
	me.e.List(q)
	waitFor(t, func() bool { return me.fm.podLists.Load() > 0 })
	s := waitList(t, me.e, q, func(s Snapshot) bool { return s.Synced && colIndex(s.Columns, MetricsCPUColumnID) < 0 })
	if len(s.Rows) == 0 {
		t.Fatal("rows expected")
	}
	if _, ok := me.e.Metrics(resource.Ref{Kind: resource.Pods.ID(), Namespace: "shop", Name: "web"}); ok {
		t.Fatal("forbidden: ok must be false")
	}
	// Other errors keep the columns (pending) and retry.
	me2 := newMetricsEnv(t, 0)
	me2.fm.setPodErr(apierrors.NewServiceUnavailable("metrics-server down"))
	me2.e.List(q)
	waitFor(t, func() bool { return me2.fm.podLists.Load() > 2 })
	s = me2.e.List(q)
	if i := colIndex(s.Columns, MetricsCPUColumnID); i < 0 || !rowByName(t, s, "web").Cells[i].Pending {
		t.Fatalf("unavailable metrics-server: columns %+v", s.Columns)
	}
	me2.fm.setPodErr(nil)
	waitList(t, me2.e, q, metricsReady)
}

func TestMetricsMissingAPI(t *testing.T) {
	var built atomic.Int32
	env := newEnv(t, func(o *Options) {
		o.Metrics.Interval = 10 * time.Millisecond
		o.Metrics.ClientFactory = func(*cluster.Session) (metricsclient.Interface, error) {
			built.Add(1)
			return nil, errors.New("unused")
		}
	}, nil)
	q := Query{Kind: resource.Pods, Namespace: "payments"}
	waitList(t, env.e, q, synced)
	time.Sleep(50 * time.Millisecond)
	s := env.e.List(q)
	if colIndex(s.Columns, MetricsCPUColumnID) >= 0 {
		t.Fatal("no metrics API: no metrics column")
	}
	if _, ok := env.e.Metrics(resource.Ref{Kind: resource.Pods.ID(), Namespace: "payments", Name: "api-1"}); ok {
		t.Fatal("no metrics API: ok must be false")
	}
	if built.Load() != 0 || env.e.metrics(env.e.active).isRunning() {
		t.Fatal("no metrics API: nothing must run")
	}
}

func TestMetricsClientError(t *testing.T) {
	clusters := map[string]*clustertest.Cluster{"alpha": withMetricsAPI(newCluster()), "beta": newCluster()}
	env := newEnv(t, func(o *Options) {
		o.Metrics.Interval = 10 * time.Millisecond
		o.Metrics.ClientFactory = func(*cluster.Session) (metricsclient.Interface, error) { return nil, errNoRESTConfig }
	}, clusters)
	q := Query{Kind: resource.Pods, Namespace: "payments"}
	// The client cannot be built: the columns go away.
	env.e.List(q)
	ms := env.e.metrics(env.e.active)
	waitFor(t, func() bool {
		ms.mu.Lock()
		defer ms.mu.Unlock()
		return ms.disc == metricsMissing
	})
	if s := env.e.List(q); colIndex(s.Columns, MetricsCPUColumnID) >= 0 || ms.isRunning() {
		t.Fatal("metrics client error: no column, no poller")
	}
}

func TestMetricsStopOnClose(t *testing.T) {
	me := newMetricsEnv(t, 0)
	q := Query{Kind: resource.Pods, Namespace: "shop"}
	_, unsub := me.e.Subscribe(q)
	defer unsub()
	waitList(t, me.e, q, metricsReady)
	me.e.Close() // goleak (TestMain) checks the poller is gone
	if _, ok := me.e.Metrics(resource.Ref{Kind: resource.Pods.ID(), Namespace: "shop", Name: "web"}); ok {
		t.Fatal("closed engine: ok must be false")
	}
}
