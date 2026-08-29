package engine

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"
	metricsclient "k8s.io/metrics/pkg/client/clientset/versioned"

	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/cluster/clustertest"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

const gib = int64(1) << 30

// fakeVolume is one claim volume of a fake kubelet summary.
type fakeVolume struct {
	pod, ns, pvc   string
	used, capacity int64
	notClaim       bool // an emptyDir: no pvcRef
}

// fakeNodeStats is what the fake kubelet of a node reports.
type fakeNodeStats struct {
	fsUsed, fsCap   int64
	imageUsed       int64
	imageCap        int64
	volumes         []fakeVolume
	err             error
	noFS            bool
	dropRuntimeInfo bool
}

// fakeStats serves kubelet summaries from a mutable table, with a
// timestamp that advances on every request.
type fakeStats struct {
	mu    sync.Mutex
	nodes map[string]*fakeNodeStats
	tick  int
	calls atomic.Int32
	byCtx map[string]int // calls by session context
}

func newFakeStats() *fakeStats {
	return &fakeStats{nodes: map[string]*fakeNodeStats{}, byCtx: map[string]int{}}
}

// callsFor counts the requests made for the sessions of a context.
func (f *fakeStats) callsFor(ctx string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.byCtx[ctx]
}

func (f *fakeStats) set(node string, s *fakeNodeStats) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nodes[node] = s
}

func (f *fakeStats) setErr(node string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.nodes[node]; s != nil {
		s.err = err
	}
}

// fetch implements StatsFetcher.
func (f *fakeStats) fetch(_ context.Context, sess *cluster.Session, node string) ([]byte, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byCtx[sess.Context]++
	s := f.nodes[node]
	if s == nil {
		return nil, apierrors.NewServiceUnavailable("no kubelet")
	}
	if s.err != nil {
		return nil, s.err
	}
	f.tick++
	ts := metav1.NewTime(time.Date(2026, 1, 2, 0, 0, f.tick, 0, time.UTC))
	var sum statsSummary
	if !s.noFS {
		sum.Node.FS = &statsFS{Time: ts, UsedBytes: s.fsUsed, CapacityBytes: s.fsCap, AvailableBytes: s.fsCap - s.fsUsed,
			Inodes: 1000, InodesUsed: 10}
	}
	if !s.dropRuntimeInfo {
		sum.Node.Runtime = &statsRuntime{ImageFS: &statsFS{Time: ts, UsedBytes: s.imageUsed, CapacityBytes: s.imageCap}}
	}
	pods := map[string]*statsPod{}
	var order []string
	for _, v := range s.volumes {
		p := pods[v.ns+"/"+v.pod]
		if p == nil {
			p = &statsPod{PodRef: statsRef{Name: v.pod, Namespace: v.ns}}
			pods[v.ns+"/"+v.pod] = p
			order = append(order, v.ns+"/"+v.pod)
		}
		sv := statsVolume{Name: "vol-" + v.pvc, statsFS: statsFS{Time: ts, UsedBytes: v.used, CapacityBytes: v.capacity}}
		if !v.notClaim {
			sv.PVCRef = &statsRef{Name: v.pvc, Namespace: v.ns}
		}
		p.Volumes = append(p.Volumes, sv)
	}
	for _, k := range order {
		sum.Pods = append(sum.Pods, *pods[k])
	}
	return json.Marshal(sum)
}

// clusterNode is a node with allocatable, readiness and roles.
func clusterNode(name string, ready bool, cpu, mem string, roles ...string) *corev1.Node {
	lbls := map[string]string{"kubernetes.io/hostname": name}
	for _, r := range roles {
		lbls[nodeRolePrefix+r] = ""
	}
	n := &corev1.Node{ObjectMeta: objMeta("", name, "uid-"+name, lbls, "")}
	n.Status.Allocatable = usage(cpu, mem)
	st := corev1.ConditionTrue
	if !ready {
		st = corev1.ConditionFalse
	}
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: st}}
	return n
}

func clusterFixtures() []runtime.Object {
	return []runtime.Object{
		&corev1.Namespace{ObjectMeta: objMeta("", "shop", "uid-ns-shop", nil, "")},
		clusterNode("n1", true, "2", "4Gi", "control-plane"),
		clusterNode("n2", false, "4", "8Gi"),
		resPod("shop", "web", nil, nil),
		&corev1.PersistentVolumeClaim{ObjectMeta: objMeta("shop", "logs", "uid-pvc-logs", nil, "")},
	}
}

type clusterEnv struct {
	*testEnv
	fm *fakeMetrics
	fs *fakeStats
}

// newClusterEnv builds an engine on clusterFixtures with fast polling.
func newClusterEnv(t *testing.T, background, metricsAPI bool, mutate func(*Options)) *clusterEnv {
	t.Helper()
	ce := &clusterEnv{fm: newFakeMetrics(), fs: newFakeStats()}
	alpha := newCluster(clusterFixtures()...)
	if metricsAPI {
		alpha = withMetricsAPI(alpha)
	}
	clusters := map[string]*clustertest.Cluster{"alpha": alpha, "beta": newCluster()}
	ce.fm.nodes["n1"] = usage("500m", "1Gi")
	ce.fm.nodes["n2"] = usage("1", "2Gi")
	ce.fm.nodes["ghost"] = usage("9", "9Gi") // not in the cache: not counted
	ce.fs.set("n1", &fakeNodeStats{fsUsed: 10 * gib, fsCap: 100 * gib, imageUsed: 3 * gib, imageCap: 100 * gib,
		volumes: []fakeVolume{
			{pod: "web", ns: "shop", pvc: "data", used: 5 * gib, capacity: 10 * gib},
			{pod: "web", ns: "shop", pvc: "cache", notClaim: true, used: 1, capacity: 2},
			{pod: "worker", ns: "shop", pvc: "data", used: 5 * gib, capacity: 10 * gib},
			{pod: "a", ns: "x", pvc: "bbb", used: 1 * gib, capacity: 4 * gib},
		}})
	ce.fs.set("n2", &fakeNodeStats{fsUsed: 20 * gib, fsCap: 50 * gib, imageUsed: 7 * gib, imageCap: 200 * gib,
		volumes: []fakeVolume{
			{pod: "db", ns: "shop", pvc: "data", used: 6 * gib, capacity: 10 * gib},
			{pod: "db", ns: "shop", pvc: "logs", used: 98 * gib / 10, capacity: 10 * gib},
			{pod: "b", ns: "x", pvc: "aaa", used: 2 * gib, capacity: 8 * gib},
		}})
	ce.testEnv = newEnv(t, func(o *Options) {
		o.Metrics = MetricsOptions{
			Interval: 20 * time.Millisecond, IdleTTL: time.Minute, Background: background,
			ClientFactory: func(*cluster.Session) (metricsclient.Interface, error) { return ce.fm.cs, nil },
		}
		o.Cluster = ClusterOptions{DiskInterval: 20 * time.Millisecond, StatsFetcher: ce.fs.fetch}
		if mutate != nil {
			mutate(o)
		}
	}, clusters)
	return ce
}

// waitUsage polls ClusterUsage until cond holds.
func waitUsage(t *testing.T, e Engine, cond func(ClusterUsage) bool) ClusterUsage {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var u ClusterUsage
	for time.Now().Before(deadline) {
		u = e.ClusterUsage()
		if cond(u) {
			return u
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out: %+v", u)
	return u
}

func nodeByName(t *testing.T, u ClusterUsage, name string) NodeUsage {
	t.Helper()
	n, ok := findNode(u, name)
	if !ok {
		t.Fatalf("no node %s in %+v", name, u.Nodes)
	}
	return n
}

// findNode returns a node of u (waitUsage conditions: no fatal while the
// node list loads).
func findNode(u ClusterUsage, name string) (NodeUsage, bool) {
	for _, n := range u.Nodes {
		if n.Name == name {
			return n, true
		}
	}
	return NodeUsage{}, false
}

func TestClusterBackgroundLifetime(t *testing.T) {
	ce := newClusterEnv(t, true, true, nil)
	cs := ce.e.cluster(ce.e.active)
	// Collection starts with the session, without any UI activity.
	waitFor(t, func() bool { return ce.fm.nodeLists.Load() > 2 && cs.diskRoundCount() > 2 })
	if ce.fm.podLists.Load() != 0 {
		t.Fatal("pods polled without activity")
	}
	// It outlives the idle TTL.
	ce.clk.Advance(10 * time.Minute)
	n := ce.fm.nodeLists.Load()
	waitFor(t, func() bool { return ce.fm.nodeLists.Load() > n+2 })
	u := ce.e.ClusterUsage()
	if u.SessionID != 1 || u.Since.IsZero() || u.Metrics != SourceOK || u.Disk != SourceOK || u.DiskError != "" ||
		len(u.History) == 0 || len(u.Nodes) != 2 {
		t.Fatalf("usage = %+v", u)
	}

	// A warm session keeps collecting after a switch; closing it stops.
	if _, err := ce.e.SwitchContext(t.Context(), "beta"); err != nil {
		t.Fatal(err)
	}
	n = ce.fm.nodeLists.Load()
	waitFor(t, func() bool { return ce.fm.nodeLists.Load() > n+2 })
	ce.e.mgr.Close("alpha")
	waitFor(t, func() bool { return !cs.isRunning() && !ce.e.metrics(cs.st).isRunning() })
	time.Sleep(50 * time.Millisecond)
	// beta serves no metrics: node lists are alpha's only.
	n, d := ce.fm.nodeLists.Load(), ce.fs.callsFor("alpha")
	time.Sleep(100 * time.Millisecond)
	if ce.fm.nodeLists.Load() != n || ce.fs.callsFor("alpha") != d {
		t.Fatal("collection goes on after the session closed")
	}
	// The other session collects too (no metrics API there: unavailable).
	u = waitUsage(t, ce.e, func(u ClusterUsage) bool { return u.Metrics == SourceUnavailable })
	if u.SessionID != 2 || u.Since.IsZero() {
		t.Fatalf("beta usage = %+v", u)
	}
	ce.e.Close() // goleak (TestMain) checks every collector is gone
	if u := ce.e.ClusterUsage(); u.SessionID != 0 || u.Nodes != nil {
		t.Fatalf("closed engine: %+v", u)
	}
}

func TestClusterUsageNodesAndAggregate(t *testing.T) {
	ce := newClusterEnv(t, true, true, nil)
	u := waitUsage(t, ce.e, func(u ClusterUsage) bool {
		return len(u.History) > 0 && u.History[len(u.History)-1].DiskCapacityBytes > 0 && len(u.Volumes) > 0
	})
	if u.Nodes[0].Name != "n1" || u.Nodes[1].Name != "n2" {
		t.Fatalf("nodes not sorted: %+v", u.Nodes)
	}
	n1, n2 := nodeByName(t, u, "n1"), nodeByName(t, u, "n2")
	if !n1.Ready || n2.Ready || !slices.Equal(n1.Roles, []string{"control-plane"}) || len(n2.Roles) != 0 {
		t.Fatalf("ready/roles: %+v %+v", n1, n2)
	}
	if n1.CPUAllocMilli != 2000 || n1.MemAllocBytes != 4*gib || n2.CPUAllocMilli != 4000 {
		t.Fatalf("allocatable: %+v %+v", n1, n2)
	}
	if len(n1.History) == 0 || n1.Current != n1.History[len(n1.History)-1] || n1.Current.CPUMilli != 500 {
		t.Fatalf("n1 history: %+v", n1)
	}
	last := u.History[len(u.History)-1]
	want := ClusterSample{
		Time: last.Time, CPUMilli: 1500, MemoryBytes: 3 * gib, CPUAllocMilli: 6000, MemAllocBytes: 12 * gib,
		DiskUsedBytes: 30 * gib, DiskCapacityBytes: 150 * gib,
	}
	if last != want {
		t.Fatalf("aggregate = %+v, want %+v", last, want)
	}
	// Disk: the image filesystem only when separate.
	if n1.FS == nil || n1.FS.UsedBytes != 10*gib || n1.FS.Percent() != 10 || n1.FS.Inodes != 1000 || n1.ImageFS != nil {
		t.Fatalf("n1 disk: fs=%+v image=%+v", n1.FS, n1.ImageFS)
	}
	if n2.ImageFS == nil || n2.ImageFS.CapacityBytes != 200*gib || len(n2.DiskHistory) == 0 {
		t.Fatalf("n2 disk: image=%+v hist=%d", n2.ImageFS, len(n2.DiskHistory))
	}
	// Volumes: claims only, deduplicated, fullest first then by name.
	var got []string
	for _, v := range u.Volumes {
		got = append(got, v.Namespace+"/"+v.PVC)
	}
	if !slices.Equal(got, []string{"shop/logs", "shop/data", "x/aaa", "x/bbb"}) {
		t.Fatalf("volumes = %v", got)
	}
	if v := u.Volumes[1]; v.Node != "n1" || v.Pod != "web" || v.UsedBytes != 5*gib {
		t.Fatalf("first seen mount = %+v", v)
	}
	// Deep copies.
	u.Nodes[0].History[0].CPUMilli = -1
	u.Nodes[0].FS.UsedBytes = -1
	u.History[0].CPUMilli = -1
	u2 := ce.e.ClusterUsage()
	if u2.Nodes[0].History[0].CPUMilli == -1 || u2.Nodes[0].FS.UsedBytes == -1 || u2.History[0].CPUMilli == -1 {
		t.Fatal("ClusterUsage must return copies")
	}
}

func TestClusterHistoryBounds(t *testing.T) {
	ce := newClusterEnv(t, true, true, func(o *Options) {
		o.Metrics.History = 2
		o.Cluster.History = 4
		o.Cluster.DiskHistory = 3
	})
	ce.fm.setPod("shop", "web", map[string]corev1.ResourceList{"app": usage("10m", "1Mi")})
	ref := resource.Ref{Kind: resource.Pods.ID(), Namespace: "shop", Name: "web"}
	waitFor(t, func() bool {
		m, _ := ce.e.Metrics(ref)
		u := ce.e.ClusterUsage()
		return len(m.History) == 2 && len(u.History) == 4 && len(u.Nodes[0].History) == 4 &&
			len(u.Nodes[0].DiskHistory) == 3 && ce.fm.nodeLists.Load() > 8 && ce.fs.calls.Load() > 10
	})
	u := ce.e.ClusterUsage()
	for i := 1; i < len(u.History); i++ {
		if !u.History[i].Time.After(u.History[i-1].Time) {
			t.Fatalf("history not oldest first: %+v", u.History)
		}
	}
	if m, _ := ce.e.Metrics(ref); len(m.History) != 2 {
		t.Fatalf("pod history = %d", len(m.History))
	}
	if m, _ := ce.e.Metrics(resource.Ref{Kind: resource.Nodes.ID(), Name: "n1"}); len(m.History) != 4 {
		t.Fatalf("node history = %d", len(m.History))
	}
}

func TestClusterDiskForbidden(t *testing.T) {
	ce := newClusterEnv(t, true, true, nil)
	ce.fs.setErr("n1", apierrors.NewForbidden(schema.GroupResource{Resource: "nodes/proxy"}, "n1", errors.New("no")))
	u := waitUsage(t, ce.e, func(u ClusterUsage) bool { return u.Disk == SourceForbidden })
	if u.DiskError != diskErrForbidden || len(u.Volumes) != 0 || nodeByName(t, u, "n2").FS != nil {
		t.Fatalf("forbidden usage = %+v", u)
	}
	// Not retried before metricsRetryAfter.
	n := ce.fs.calls.Load()
	time.Sleep(100 * time.Millisecond)
	if ce.fs.calls.Load() != n {
		t.Fatal("forbidden kubelet stats retried too soon")
	}
	ce.fs.setErr("n1", nil)
	ce.clk.Advance(metricsRetryAfter + time.Second)
	u = waitUsage(t, ce.e, func(u ClusterUsage) bool { return u.Disk == SourceOK && len(u.Volumes) > 0 })
	if u.DiskError != "" {
		t.Fatalf("retried usage = %+v", u)
	}
}

func TestClusterDiskUnavailable(t *testing.T) {
	ce := newClusterEnv(t, true, true, nil)
	down := apierrors.NewServiceUnavailable("kubelet down")
	ce.fs.setErr("n1", down)
	ce.fs.setErr("n2", down)
	u := waitUsage(t, ce.e, func(u ClusterUsage) bool { return u.Disk == SourceUnavailable })
	if u.DiskError != diskErrUnreachable || u.Metrics != SourceOK {
		t.Fatalf("unavailable usage = %+v", u)
	}
	// One node answers: OK; the other keeps no data.
	ce.fs.setErr("n2", nil)
	u = waitUsage(t, ce.e, func(u ClusterUsage) bool {
		n2, _ := findNode(u, "n2")
		return u.Disk == SourceOK && n2.FS != nil
	})
	if nodeByName(t, u, "n1").FS != nil {
		t.Fatalf("n1 never answered: %+v", nodeByName(t, u, "n1"))
	}
	// It fails again: its last known value is kept.
	ce.fs.setErr("n2", down)
	n := ce.fs.calls.Load()
	waitFor(t, func() bool { return ce.fs.calls.Load() > n+4 })
	u = ce.e.ClusterUsage()
	if u.Disk != SourceOK || nodeByName(t, u, "n2").FS == nil || nodeByName(t, u, "n2").FS.UsedBytes != 20*gib {
		t.Fatalf("last known value: %+v", u)
	}

	// The real fetcher on a session without REST config: unavailable.
	env := newEnv(t, func(o *Options) { o.Cluster.DiskInterval = 10 * time.Millisecond }, nil)
	u = waitUsage(t, env.e, func(u ClusterUsage) bool { return u.Disk == SourceUnavailable })
	if u.DiskError != diskErrNotAvailable || u.Metrics != SourceUnavailable {
		t.Fatalf("no REST config: %+v", u)
	}
}

func TestClusterNodeSweep(t *testing.T) {
	ce := newClusterEnv(t, true, true, nil)
	cs := ce.e.cluster(ce.e.active)
	waitUsage(t, ce.e, func(u ClusterUsage) bool {
		n2, _ := findNode(u, "n2")
		return len(n2.History) > 0 && n2.FS != nil
	})
	ce.fm.mu.Lock()
	delete(ce.fm.nodes, "n2")
	ce.fm.mu.Unlock()
	if err := ce.clusters["alpha"].Kube.CoreV1().Nodes().Delete(t.Context(), "n2", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	u := waitUsage(t, ce.e, func(u ClusterUsage) bool { return len(u.Nodes) == 1 })
	if u.Nodes[0].Name != "n1" {
		t.Fatalf("nodes = %+v", u.Nodes)
	}
	waitFor(t, func() bool {
		cs.mu.Lock()
		_, disk := cs.disks["n2"]
		cs.mu.Unlock()
		hists, _ := ce.e.metrics(cs.st).nodeHistories()
		_, series := hists["n2"]
		return !disk && !series
	})
	// The aggregate counts n1 only from then on.
	u = waitUsage(t, ce.e, func(u ClusterUsage) bool {
		return len(u.History) > 0 && u.History[len(u.History)-1].CPUAllocMilli == 2000
	})
	if last := u.History[len(u.History)-1]; last.CPUMilli != 500 || last.DiskCapacityBytes != 100*gib {
		t.Fatalf("aggregate after sweep = %+v", last)
	}
}

func TestClusterOnDemandWithoutBackground(t *testing.T) {
	ce := newClusterEnv(t, false, true, nil)
	cs := ce.e.cluster(ce.e.active)
	time.Sleep(100 * time.Millisecond)
	if ce.fm.nodeLists.Load() != 0 || ce.fs.calls.Load() != 0 || cs.isRunning() {
		t.Fatal("collected without Background nor ClusterUsage")
	}
	// ClusterUsage starts collection; the first call has nothing yet.
	u := ce.e.ClusterUsage()
	if u.Since.IsZero() || len(u.History) != 0 {
		t.Fatalf("first call = %+v", u)
	}
	u = waitUsage(t, ce.e, func(u ClusterUsage) bool {
		return u.Metrics == SourceOK && u.Disk == SourceOK && len(u.History) > 1
	})
	// No call for longer than the idle TTL: everything stops and is dropped.
	ce.clk.Advance(2 * time.Minute)
	waitFor(t, func() bool { return !cs.isRunning() && !ce.e.metrics(cs.st).isRunning() })
	cs.mu.Lock()
	left := len(cs.history) + len(cs.disks)
	cs.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d samples kept after idle", left)
	}
	n, d := ce.fm.nodeLists.Load(), ce.fs.calls.Load()
	time.Sleep(100 * time.Millisecond)
	if ce.fm.nodeLists.Load() != n || ce.fs.calls.Load() != d {
		t.Fatal("collected while idle")
	}
	if u2 := ce.e.ClusterUsage(); !u2.Since.After(u.Since) && !u2.Since.Equal(ce.clk.Now()) {
		t.Fatalf("restart Since = %v (was %v)", u2.Since, u.Since)
	}
}

func TestClusterMetricsStates(t *testing.T) {
	// No metrics API: CPU/memory unavailable, disk still collected.
	ce := newClusterEnv(t, true, false, nil)
	u := waitUsage(t, ce.e, func(u ClusterUsage) bool { return u.Disk == SourceOK && len(u.Volumes) > 0 })
	if u.Metrics != SourceUnavailable || len(u.History) != 0 || len(nodeByName(t, u, "n1").History) != 0 {
		t.Fatalf("no metrics API: %+v", u)
	}
	if ce.fm.nodeLists.Load() != 0 {
		t.Fatal("metrics polled without the API")
	}

	// Node metrics forbidden.
	ce2 := newClusterEnv(t, true, true, nil)
	ce2.fm.cs.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "metrics.k8s.io", Resource: "nodes"}, "", errors.New("no"))
	})
	waitUsage(t, ce2.e, func(u ClusterUsage) bool { return u.Metrics == SourceForbidden })
}

func TestClusterProblems(t *testing.T) {
	ce := newClusterEnv(t, true, true, nil)
	ce.fm.mu.Lock()
	ce.fm.nodes["n1"] = usage("500m", "3900Mi") // 95% of 4Gi
	ce.fm.mu.Unlock()
	waitUsage(t, ce.e, func(u ClusterUsage) bool {
		n1, _ := findNode(u, "n1")
		return n1.Current.MemoryBytes == 3900<<20 && len(u.Volumes) > 0
	})
	time.Sleep(problemsTTL)
	find := func(rep ProblemReport, kind, name string) (string, bool) {
		for _, p := range rep.Problems {
			if p.Ref.Kind == kind && p.Ref.Name == name {
				return p.Status, true
			}
		}
		return "", false
	}
	all := ce.e.Problems(AllNamespaces)
	if st, ok := find(all, resource.Nodes.ID(), "n1"); !ok || st != "Memory 95%" {
		t.Fatalf("n1 problem = %q %v in %+v", st, ok, all.Problems)
	}
	// n2 is NotReady: that is what is reported.
	if st, _ := find(all, resource.Nodes.ID(), "n2"); st != "NotReady" {
		t.Fatalf("n2 problem = %q", st)
	}
	if st, ok := find(all, resource.PersistentVolumeClaims.ID(), "logs"); !ok || st != "Volume 97%" {
		t.Fatalf("logs problem = %q %v", st, ok)
	}
	if _, ok := find(ce.e.Problems("shop"), resource.PersistentVolumeClaims.ID(), "logs"); !ok {
		t.Fatal("logs must be reported in its namespace")
	}
	other := ce.e.Problems("payments")
	if _, ok := find(other, resource.PersistentVolumeClaims.ID(), "logs"); ok {
		t.Fatal("a claim of another namespace must not be reported")
	}
	if _, ok := find(other, resource.Nodes.ID(), "n1"); !ok {
		t.Fatal("node saturation is reported in every namespace")
	}
}

func TestAverageCPU(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	hist := []Usage{
		{Time: t0, CPUMilli: 9000},
		{Time: t0.Add(4 * time.Minute), CPUMilli: 100},
		{Time: t0.Add(6 * time.Minute), CPUMilli: 200},
		{Time: t0.Add(9 * time.Minute), CPUMilli: 300},
	}
	if got := averageCPU(hist, cpuAverageWindow); got != 200 {
		t.Fatalf("average = %d", got)
	}
	if got := averageCPU(hist[:1], cpuAverageWindow); got != 9000 {
		t.Fatalf("single sample = %d", got)
	}
}

func TestDecodeKubeletSummary(t *testing.T) {
	raw := []byte(`{
	  "node": {
	    "nodeName": "vigie-dev-control-plane",
	    "fs": {"time": "2026-12-07T10:00:00Z", "availableBytes": 60, "capacityBytes": 100, "usedBytes": 40,
	           "inodesFree": 900, "inodes": 1000, "inodesUsed": 100},
	    "runtime": {"imageFs": {"time": "2026-12-07T10:00:00Z", "availableBytes": 60, "capacityBytes": 100, "usedBytes": 7}}
	  },
	  "pods": [
	    {"podRef": {"name": "db-0", "namespace": "payments", "uid": "u"},
	     "volume": [
	       {"time": "2026-12-07T10:00:01Z", "availableBytes": 1, "capacityBytes": 10, "usedBytes": 9, "inodes": 5, "inodesUsed": 2,
	        "name": "data", "pvcRef": {"name": "data-db-0", "namespace": "payments"}},
	       {"time": "2026-12-07T10:00:01Z", "capacityBytes": 10, "usedBytes": 1, "name": "kube-api-access"}
	     ]}
	  ]
	}`)
	sum, err := decodeSummary(raw)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC)
	s := sum.diskSample("cp", now)
	if s.fs == nil || s.fs.UsedBytes != 40 || s.fs.Percent() != 40 || s.fs.InodesUsed != 100 ||
		!s.fs.Time.Equal(time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("fs = %+v", s.fs)
	}
	if s.imageFS != nil {
		t.Fatalf("same filesystem: imageFS = %+v", s.imageFS)
	}
	if len(s.volumes) != 1 || s.volumes[0].PVC != "data-db-0" || s.volumes[0].Pod != "db-0" || s.volumes[0].Node != "cp" ||
		s.volumes[0].Percent() != 90 || s.volumes[0].Inodes != 5 {
		t.Fatalf("volumes = %+v", s.volumes)
	}
	if _, err := decodeSummary([]byte("not json")); err == nil {
		t.Fatal("bad JSON must fail")
	}
	// No time: dated now.
	sum, _ = decodeSummary([]byte(`{"node":{"fs":{"capacityBytes":10,"usedBytes":1}}}`))
	if s := sum.diskSample("n", now); s.fs == nil || !s.fs.Time.Equal(now) {
		t.Fatalf("undated fs = %+v", s.fs)
	}
}
