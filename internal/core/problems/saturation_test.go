package problems_test

import (
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/theo-mrn/vigie/internal/core/problems"
)

const gi = int64(1) << 30

func TestNodeSaturation(t *testing.T) {
	usage := func(u problems.NodeUsage) problems.Input {
		return problems.Input{Nodes: []*corev1.Node{healthyNode("n1")}, NodeUsage: map[string]problems.NodeUsage{"n1": u}}
	}
	mem := func(used, alloc int64) problems.NodeUsage {
		return problems.NodeUsage{MemoryBytes: used, MemAllocBytes: alloc}
	}
	run(t, []tcase{
		{name: "memory below warn", in: usage(mem(gi*89/10, 10*gi))},
		{
			name: "memory warn at 90%",
			in:   usage(mem(9*gi, 10*gi)),
			want: []want{{ref: "nodes/n1", sev: problems.Warning, status: "Memory 90%", msg: "9Gi of 10Gi allocatable used"}},
			check: func(t *testing.T, got []problems.Problem) {
				if got[0].Ref.UID != "uid-n1" || got[0].ResourceVersion != "rv-n1" {
					t.Errorf("ref = %+v rv = %q", got[0].Ref, got[0].ResourceVersion)
				}
			},
		},
		{
			name: "memory critical at 97%",
			in:   usage(mem(gi*112/10, gi*115/10)),
			want: []want{{ref: "nodes/n1", sev: problems.Critical, status: "Memory 97%", msg: "11.2Gi of 11.5Gi allocatable used"}},
		},
		{name: "cpu below warn", in: usage(problems.NodeUsage{CPUAvgMilli: 3590, CPUAllocMilli: 4000})},
		{
			name: "cpu warn, never critical",
			in:   usage(problems.NodeUsage{CPUAvgMilli: 4000, CPUAllocMilli: 4000}),
			want: []want{{ref: "nodes/n1", sev: problems.Warning, status: "CPU 100%",
				msg: "4 of 4 allocatable cores used (5-minute average)"}},
		},
		{
			name: "cpu warn at 90%",
			in:   usage(problems.NodeUsage{CPUAvgMilli: 3700, CPUAllocMilli: 4000}),
			want: []want{{ref: "nodes/n1", sev: problems.Warning, status: "CPU 92%",
				msg: "3.7 of 4 allocatable cores used (5-minute average)"}},
		},
		{name: "disk below warn", in: usage(problems.NodeUsage{DiskUsedBytes: 84 * gi, DiskCapacityBytes: 100 * gi})},
		{
			name: "disk warn at 85%",
			in:   usage(problems.NodeUsage{DiskUsedBytes: 88 * gi, DiskCapacityBytes: 100 * gi}),
			want: []want{{ref: "nodes/n1", sev: problems.Warning, status: "Disk 88%", msg: "88Gi of 100Gi used on the root filesystem"}},
		},
		{
			name: "disk critical at 95%",
			in:   usage(problems.NodeUsage{DiskUsedBytes: 95 * gi, DiskCapacityBytes: 100 * gi}),
			want: []want{{ref: "nodes/n1", sev: problems.Critical, status: "Disk 95%", msg: "95Gi of 100Gi used on the root filesystem"}},
		},
		{
			name: "unknown zeros are ignored",
			in: usage(problems.NodeUsage{MemoryBytes: 10 * gi, CPUAvgMilli: 5000, DiskUsedBytes: 99 * gi,
				CPUAllocMilli: 0, MemAllocBytes: 0, DiskCapacityBytes: 0}),
		},
		{
			name: "one row per node: the most severe wins",
			in: usage(problems.NodeUsage{MemoryBytes: 9 * gi, MemAllocBytes: 10 * gi,
				DiskUsedBytes: 96 * gi, DiskCapacityBytes: 100 * gi, CPUAvgMilli: 4000, CPUAllocMilli: 4000}),
			want: []want{{ref: "nodes/n1", sev: problems.Critical, status: "Disk 96%", msg: "96Gi of 100Gi used on the root filesystem"}},
		},
		{
			name: "one row per node: memory first on a tie",
			in: usage(problems.NodeUsage{MemoryBytes: 9 * gi, MemAllocBytes: 10 * gi,
				DiskUsedBytes: 90 * gi, DiskCapacityBytes: 100 * gi, CPUAvgMilli: 4000, CPUAllocMilli: 4000}),
			want: []want{{ref: "nodes/n1", sev: problems.Warning, status: "Memory 90%", msg: "9Gi of 10Gi allocatable used"}},
		},
		{
			name: "NotReady wins over saturation",
			in: problems.Input{
				Nodes:     []*corev1.Node{mkNode("n1", false, nodeCond(corev1.NodeReady, corev1.ConditionFalse, "kubelet down"))},
				NodeUsage: map[string]problems.NodeUsage{"n1": mem(99*gi/10, 10*gi)},
			},
			want: []want{{ref: "nodes/n1", sev: problems.Critical, status: "NotReady", msg: "kubelet down"}},
		},
		{
			name: "critical saturation wins over a pressure condition",
			in: problems.Input{
				Nodes: []*corev1.Node{mkNode("n1", false, nodeCond(corev1.NodeReady, corev1.ConditionTrue, ""),
					nodeCond(corev1.NodeMemoryPressure, corev1.ConditionTrue, "low memory"))},
				NodeUsage: map[string]problems.NodeUsage{"n1": mem(98*gi/10, 10*gi)},
			},
			want: []want{{ref: "nodes/n1", sev: problems.Critical, status: "Memory 97%", msg: "9.8Gi of 10Gi allocatable used"}},
		},
		{
			name: "a node not in the snapshot is still reported, without UID",
			in:   problems.Input{NodeUsage: map[string]problems.NodeUsage{"n9": mem(9*gi, 10*gi)}},
			want: []want{{ref: "nodes/n9", sev: problems.Warning, status: "Memory 90%", msg: "9Gi of 10Gi allocatable used"}},
			check: func(t *testing.T, got []problems.Problem) {
				if got[0].Ref.UID != "" {
					t.Errorf("uid = %q", got[0].Ref.UID)
				}
			},
		},
	})
}

func TestVolumeSaturation(t *testing.T) {
	vol := func(name string, used, capacity int64) problems.VolumeUsage {
		return problems.VolumeUsage{Namespace: ns, PVC: name, UsedBytes: used, CapacityBytes: capacity}
	}
	run(t, []tcase{
		{name: "directory of the node's disk", in: problems.Input{Volumes: []problems.VolumeUsage{{Namespace: "db", PVC: "data", UsedBytes: 99 * gi, CapacityBytes: 100 * gi, OnNodeDisk: true}}}},
		{name: "below warn", in: problems.Input{Volumes: []problems.VolumeUsage{vol("data", 89*gi/10, 10*gi)}}},
		{
			name: "warn at 90%",
			in: problems.Input{
				PVCs:    []*corev1.PersistentVolumeClaim{mkPVC("data", corev1.ClaimBound, 0)},
				Volumes: []problems.VolumeUsage{vol("data", 95*gi/10, 10*gi)},
			},
			want: []want{{ref: "persistentvolumeclaims/default/data", sev: problems.Warning, status: "Volume 95%", msg: "9.5Gi of 10Gi used"}},
			check: func(t *testing.T, got []problems.Problem) {
				if got[0].Ref.UID != "uid-data" || got[0].Ref.Namespace != ns {
					t.Errorf("ref = %+v", got[0].Ref)
				}
			},
		},
		{
			name: "critical at 97%",
			in:   problems.Input{Volumes: []problems.VolumeUsage{vol("data", 1000<<20, 1<<30)}},
			want: []want{{ref: "persistentvolumeclaims/default/data", sev: problems.Critical, status: "Volume 97%", msg: "1000Mi of 1Gi used"}},
		},
		{
			name: "unknown capacity is ignored",
			in:   problems.Input{Volumes: []problems.VolumeUsage{vol("data", 10*gi, 0), vol("logs", 0, 10*gi)}},
		},
		{
			name: "a lost claim stays lost",
			in: problems.Input{
				PVCs:    []*corev1.PersistentVolumeClaim{mkPVC("data", corev1.ClaimLost, 0)},
				Volumes: []problems.VolumeUsage{vol("data", 10*gi, 10*gi)},
			},
			want: []want{{ref: "persistentvolumeclaims/default/data", sev: problems.Critical, status: "Lost",
				msg: "the bound volume  no longer exists"}},
		},
	})
}
