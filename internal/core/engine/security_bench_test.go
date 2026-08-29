package engine

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metricsclient "k8s.io/metrics/pkg/client/clientset/versioned"

	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/cluster/clustertest"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// BenchmarkList10kPodsSecWarm lists 10 000 cached pods with the SEC column
// and the metrics columns (CPU, MEM and the wide percents) once every pod
// has been evaluated and metrics-server polled: rows, SEC cells, metrics
// cells and decorated cell slices all come from caches (target < 50ms per
// List, §10).
func BenchmarkList10kPodsSecWarm(b *testing.B) {
	const n = 10_000
	fm := newFakeMetrics()
	for _, o := range benchPods(n) {
		p := o.(*corev1.Pod)
		fm.pods[p.Namespace+"/"+p.Name] = map[string]corev1.ResourceList{"app": usage("12m", "34Mi"), "sidecar": usage("3m", "20Mi")}
	}
	e := benchEngineWith(b, n, func(c *clustertest.Cluster) { withMetricsAPI(c) }, func(o *Options) {
		o.Metrics = MetricsOptions{Interval: time.Hour, ClientFactory: func(*cluster.Session) (metricsclient.Interface, error) { return fm.cs, nil }}
	})
	q := Query{Kind: resource.Pods}
	start := time.Now()
	for s := e.List(q); hasPending(s) || colIndex(s.Columns, MetricsCPUColumnID) < 0; s = e.List(q) {
		if time.Since(start) > 2*time.Minute {
			b.Fatal("SEC column never filled")
		}
		time.Sleep(20 * time.Millisecond)
	}
	fill := time.Since(start)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		s := e.List(q)
		if len(s.Rows) != n || hasPending(s) {
			b.Fatalf("rows = %d", len(s.Rows))
		}
	}
	b.ReportMetric(float64(fill.Milliseconds()), "ms-to-fill")
}

// BenchmarkSecurityOverview5kPods computes the cluster-wide overview over
// 5 000 cached pods once their findings are cached.
func BenchmarkSecurityOverview5kPods(b *testing.B) {
	e := benchEngine(b, 5_000)
	start := time.Now()
	for !e.SecurityOverview(AllNamespaces).Synced {
		if time.Since(start) > 2*time.Minute {
			b.Fatal("overview never synced")
		}
		time.Sleep(20 * time.Millisecond)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if rep := e.SecurityOverview(AllNamespaces); rep.Summary.Total == 0 {
			b.Fatal("no finding")
		}
	}
}
