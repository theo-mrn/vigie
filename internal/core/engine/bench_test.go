package engine

import (
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/cluster/clustertest"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// benchPods generates n realistic pods spread over 20 namespaces and 50 nodes.
func benchPods(n int) []runtime.Object {
	created := metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	objs := make([]runtime.Object, 0, n)
	for i := range n {
		objs = append(objs, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: fmt.Sprintf("ns-%02d", i%20), Name: fmt.Sprintf("app-%05d", i),
				UID: types.UID(fmt.Sprintf("uid-%05d", i)), ResourceVersion: "1", CreationTimestamp: created,
				Labels: map[string]string{"app": fmt.Sprintf("app-%d", i%100), "tier": "web"},
			},
			Spec: corev1.PodSpec{
				NodeName:   fmt.Sprintf("node-%02d", i%50),
				Containers: []corev1.Container{{Name: "app", Image: "nginx:1.27"}, {Name: "sidecar", Image: "envoy:1.30"}},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning, PodIP: "10.0.0.1",
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: "app", Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: created}}},
					{Name: "sidecar", Ready: true, RestartCount: int32(i % 3), State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: created}}},
				},
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			},
		})
	}
	return objs
}

func benchEngine(b *testing.B, n int) *engine {
	b.Helper()
	return benchEngineWith(b, n, nil, nil)
}

// benchEngineWith is benchEngine with the cluster and options customized.
func benchEngineWith(b *testing.B, n int, mutateCluster func(*clustertest.Cluster), mutate func(*Options)) *engine {
	b.Helper()
	c := clustertest.NewCluster(benchPods(n), nil)
	if mutateCluster != nil {
		mutateCluster(c)
	}
	f := clustertest.NewFactory(map[string]*clustertest.Cluster{"bench": c})
	opts := Options{Kubeconfig: clustertest.WriteKubeconfig(b, "bench"), ClientFactory: f.NewClients}
	if mutate != nil {
		mutate(&opts)
	}
	eng, err := New(opts)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(eng.Close)
	e := eng.(*engine)
	deadline := time.Now().Add(time.Minute)
	for {
		s := e.List(Query{Kind: resource.Pods})
		if s.Synced && len(s.Rows) == n {
			return e
		}
		if time.Now().After(deadline) {
			b.Fatalf("not synced: %d rows", len(s.Rows))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// BenchmarkList10kPods lists 10 000 cached pods (all namespaces) after
// warm-up: rows come from the (UID, resourceVersion) row cache.
func BenchmarkList10kPods(b *testing.B) {
	e := benchEngine(b, 10_000)
	q := Query{Kind: resource.Pods}
	b.ReportAllocs()
	for b.Loop() {
		if s := e.List(q); len(s.Rows) != 10_000 {
			b.Fatalf("rows = %d", len(s.Rows))
		}
	}
}

// BenchmarkList10kPodsSelector filters 10 000 pods by label selector.
func BenchmarkList10kPodsSelector(b *testing.B) {
	e := benchEngine(b, 10_000)
	q := Query{Kind: resource.Pods, LabelSelector: "app=app-7,tier=web"}
	b.ReportAllocs()
	for b.Loop() {
		if s := e.List(q); len(s.Rows) != 100 {
			b.Fatalf("rows = %d", len(s.Rows))
		}
	}
}

// BenchmarkList10kPodsCold renders 10 000 pods with an empty row cache.
func BenchmarkList10kPodsCold(b *testing.B) {
	e := benchEngine(b, 10_000)
	q := Query{Kind: resource.Pods}
	st, _ := e.current()
	b.ReportAllocs()
	for b.Loop() {
		st.rowsMu.Lock()
		clear(st.rows)
		st.rowsMu.Unlock()
		e.List(q)
	}
}
