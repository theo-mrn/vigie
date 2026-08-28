package enginetest

import (
	"reflect"
	"testing"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestClusterUsageSeed(t *testing.T) {
	f := New(Deterministic(Epoch)...)
	u := f.ClusterUsage()
	if u.Metrics != engine.SourceOK || u.Disk != engine.SourceOK {
		t.Fatalf("sources = %v %v", u.Metrics, u.Disk)
	}
	if len(u.History) != engine.DefaultClusterHistory {
		t.Fatalf("%d cluster samples, want two hours", len(u.History))
	}
	if got := u.History[len(u.History)-1].Time.Sub(u.History[0].Time); got != clusterSpan-MetricsStep {
		t.Fatalf("history spans %v", got)
	}
	if len(u.Nodes) != 3 || u.Nodes[0].Name != "kind-control-plane" || u.Nodes[0].Roles[0] != "control-plane" {
		t.Fatalf("nodes = %+v", u.Nodes)
	}
	// The newest samples are the seeded node metrics.
	m, _ := f.Metrics(resource.Ref{Kind: resource.Nodes.ID(), Name: "kind-worker"})
	if u.Nodes[1].Current.CPUMilli != m.Current.CPUMilli || u.Nodes[1].Current.MemoryBytes != m.Current.MemoryBytes {
		t.Fatalf("node current %+v, metrics %+v", u.Nodes[1].Current, m.Current)
	}
	// The cluster sums its nodes.
	last := u.History[len(u.History)-1]
	var cpu, alloc, disk int64
	for _, n := range u.Nodes {
		cpu += n.Current.CPUMilli
		alloc += n.CPUAllocMilli
		disk += n.FS.CapacityBytes
	}
	if last.CPUMilli != cpu || last.CPUAllocMilli != alloc || last.DiskCapacityBytes != disk {
		t.Fatalf("cluster sample %+v, nodes cpu %d alloc %d disk %d", last, cpu, alloc, disk)
	}
	// kind-worker2's disk is over the eviction threshold.
	if p := u.Nodes[2].FS.Percent(); p < 85 || p > 90 {
		t.Fatalf("worker2 disk at %d%%", p)
	}
	if len(u.Nodes[2].DiskHistory) != engine.DefaultClusterDiskHistory {
		t.Fatalf("%d disk samples", len(u.Nodes[2].DiskHistory))
	}
	// Volumes, fullest first; the postgres data volume is almost full.
	if len(u.Volumes) < 2 || u.Volumes[0].PVC != "data-postgres-0" || u.Volumes[0].Percent() != 93 || u.Volumes[0].Node != "kind-worker2" {
		t.Fatalf("volumes = %+v", u.Volumes)
	}
	for i := 1; i < len(u.Volumes); i++ {
		if u.Volumes[i].Percent() > u.Volumes[i-1].Percent() {
			t.Fatalf("volumes not fullest first: %+v", u.Volumes)
		}
	}
	// Deterministic.
	if !reflect.DeepEqual(u, f.ClusterUsage()) {
		t.Fatal("two reads differ")
	}
	if f.ClusterReads() != 2 {
		t.Fatalf("reads = %d", f.ClusterReads())
	}
}

func TestClusterUsagePVCRows(t *testing.T) {
	f := New(Deterministic(Epoch)...)
	k, _ := f.LookupKind(resource.PersistentVolumeClaims.ID())
	snap := f.List(engine.Query{Kind: k, Namespace: "data"})
	if len(snap.Rows) != 1 || snap.Rows[0].Name != "data-postgres-0" {
		t.Fatalf("pvc rows = %+v", snap.Rows)
	}
}

func TestClusterSources(t *testing.T) {
	f := New(Deterministic(Epoch)...)
	f.SetClusterSources(engine.SourceOK, engine.SourceForbidden, "nodes/proxy is forbidden")
	u := f.ClusterUsage()
	if u.Disk != engine.SourceForbidden || u.DiskError == "" || len(u.Volumes) != 0 || u.Nodes[0].FS != nil {
		t.Fatalf("forbidden disk: %+v", u)
	}
	if u.History[0].DiskCapacityBytes != 0 || len(u.History) == 0 {
		t.Fatal("disk summed without disk data")
	}
	f.SetClusterSources(engine.SourcePending, engine.SourcePending, "")
	u = f.ClusterUsage()
	if len(u.History) != 0 || len(u.Nodes) != 3 || len(u.Nodes[0].History) != 0 {
		t.Fatalf("pending metrics: %d samples, nodes %+v", len(u.History), u.Nodes)
	}
	f.SetMetricsAvailable(false)
	f.ResetClusterUsage()
	if u := f.ClusterUsage(); u.Metrics != engine.SourceUnavailable || len(u.History) != 0 {
		t.Fatalf("metrics-server missing: %v, %d samples", u.Metrics, len(u.History))
	}
}

func TestSetClusterUsage(t *testing.T) {
	f := New(Deterministic(Epoch)...)
	f.SetClusterUsage(engine.ClusterUsage{Metrics: engine.SourceOK, Nodes: []engine.NodeUsage{{Name: "a"}}})
	u := f.ClusterUsage()
	if u.SessionID != f.SessionID() || len(u.Nodes) != 1 || u.Nodes[0].Name != "a" {
		t.Fatalf("override: %+v", u)
	}
	u.Nodes[0].Name = "changed"
	if f.ClusterUsage().Nodes[0].Name != "a" {
		t.Fatal("the caller mutated the fake")
	}
	f.ResetClusterUsage()
	if len(f.ClusterUsage().Nodes) != 3 {
		t.Fatal("reset")
	}
}

func TestClusterUsageEmptyContext(t *testing.T) {
	f := New(WithoutSeed())
	if u := f.ClusterUsage(); u.Metrics != engine.SourcePending || len(u.Nodes) != 0 || !u.Since.IsZero() {
		t.Fatalf("empty context: %+v", u)
	}
}
