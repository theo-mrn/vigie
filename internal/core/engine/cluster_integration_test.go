//go:build integration

package engine

import (
	"testing"
	"time"
)

// Cluster monitoring against the kind cluster: the kubelet stats summary is
// read through the node proxy (admin credentials), so every node gets its
// root filesystem; CPU/memory depend on metrics-server being installed.
func TestIntegrationClusterUsage(t *testing.T) {
	eng, err := New(Options{
		Context: kindContext,
		Metrics: MetricsOptions{Background: true, Interval: time.Second},
		Cluster: ClusterOptions{DiskInterval: time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	deadline := time.Now().Add(60 * time.Second)
	var u ClusterUsage
	for time.Now().Before(deadline) {
		u = eng.ClusterUsage()
		if u.Disk == SourceOK && len(u.Nodes) > 0 && u.Metrics != SourcePending && allNodesHaveFS(u) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if u.Disk != SourceOK || u.Since.IsZero() || !allNodesHaveFS(u) {
		t.Fatalf("usage = %+v", u)
	}
	for _, n := range u.Nodes {
		if n.CPUAllocMilli <= 0 || n.MemAllocBytes <= 0 || n.FS.CapacityBytes <= 0 || n.FS.UsedBytes <= 0 {
			t.Fatalf("node %s = %+v (fs %+v)", n.Name, n, n.FS)
		}
		t.Logf("node %s ready=%v roles=%v fs=%d%% (%d/%d) image=%v disk samples=%d cpu samples=%d",
			n.Name, n.Ready, n.Roles, n.FS.Percent(), n.FS.UsedBytes, n.FS.CapacityBytes, n.ImageFS, len(n.DiskHistory), len(n.History))
	}
	switch u.Metrics {
	case SourceOK:
		if len(u.History) == 0 || u.History[len(u.History)-1].CPUAllocMilli <= 0 {
			t.Fatalf("metrics OK without cluster history: %+v", u.History)
		}
	case SourceUnavailable:
		t.Log("metrics-server is not installed: CPU/memory unavailable")
	default:
		t.Fatalf("metrics state = %v", u.Metrics)
	}
	for _, v := range u.Volumes {
		t.Logf("volume %s/%s on %s by %s: %d%%", v.Namespace, v.PVC, v.Node, v.Pod, v.Percent())
	}
}

func allNodesHaveFS(u ClusterUsage) bool {
	for _, n := range u.Nodes {
		if n.FS == nil {
			return false
		}
	}
	return len(u.Nodes) > 0
}
