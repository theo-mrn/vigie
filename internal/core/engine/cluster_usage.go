package engine

import (
	"context"
	"time"

	"github.com/theo-mrn/vigie/internal/core/cluster"
)

// Cluster monitoring (ADR 0010): the evolution of CPU, memory and disk of
// the cluster and its nodes, and the fill of volume claims, kept in memory
// since the session started (no TSDB, nothing written to disk).
//
// CPU and memory come from metrics-server (node metrics, one request per
// MetricsOptions.Interval). Disk comes from the kubelet stats summary
// (GET /api/v1/nodes/<node>/proxy/stats/summary, one request per node every
// ClusterOptions.DiskInterval), which needs the nodes/proxy permission.
// With MetricsOptions.Background the collection runs for the whole life of
// the session; otherwise only while ClusterUsage is being called (the same
// idle rule as the other metrics).

// ClusterUsage is the resource usage of the active cluster.
type ClusterUsage struct {
	SessionID uint64
	// Since is when the collection started for this session (zero when it
	// has not started yet).
	Since time.Time

	// Metrics is the state of CPU/memory collection (metrics-server).
	Metrics SourceState
	// Disk is the state of disk collection (kubelet stats summary).
	Disk SourceState
	// DiskError is a short reason when Disk is SourceForbidden or
	// SourceUnavailable ("nodes/proxy is forbidden"); empty otherwise.
	DiskError string

	// History is the whole cluster, one sample per metrics poll round,
	// oldest first (bounded by ClusterOptions.History).
	History []ClusterSample
	// Nodes are the nodes of the cluster, by name. A node in the cache
	// without metrics yet is listed with an empty History.
	Nodes []NodeUsage
	// Volumes are the persistent volume claims mounted by running pods,
	// fullest first (by used/capacity).
	Volumes []VolumeUsage
}

// SourceState is the state of one data source of ClusterUsage.
type SourceState int

const (
	// SourcePending: not polled yet (collection starting).
	SourcePending SourceState = iota
	// SourceOK: polled, data is current.
	SourceOK
	// SourceForbidden: the user may not read it (RBAC).
	SourceForbidden
	// SourceUnavailable: not served (metrics-server missing, kubelet
	// stats unreachable).
	SourceUnavailable
)

// ClusterSample is the sum over the nodes of one poll round.
type ClusterSample struct {
	Time        time.Time
	CPUMilli    int64
	MemoryBytes int64
	// Allocatable of the nodes counted in the sample (the node count can
	// change over time): percentages are Used*100/Alloc.
	CPUAllocMilli int64
	MemAllocBytes int64
	// Disk sums the node filesystems known at that time (0 capacity when
	// disk data is unavailable).
	DiskUsedBytes, DiskCapacityBytes int64
}

// NodeUsage is the usage of one node.
type NodeUsage struct {
	Name  string
	Ready bool
	// Roles are the node-role.kubernetes.io/* labels ("control-plane").
	Roles []string
	// Current is the latest metrics sample (zero when none yet).
	Current Usage
	// History holds the samples since the session started, oldest first
	// (bounded by ClusterOptions.History).
	History []Usage
	// CPUAllocMilli and MemAllocBytes are the node's allocatable.
	CPUAllocMilli, MemAllocBytes int64
	// FS is the node's root filesystem (kubelet nodefs), nil when unknown.
	FS *FSUsage
	// ImageFS is the container image filesystem when it is separate from
	// FS (nil otherwise or when unknown).
	ImageFS *FSUsage
	// DiskHistory holds FS samples since the session started, oldest first
	// (bounded by ClusterOptions.DiskHistory).
	DiskHistory []FSUsage
}

// FSUsage is the fill of one filesystem at a time.
type FSUsage struct {
	Time           time.Time
	UsedBytes      int64
	CapacityBytes  int64
	AvailableBytes int64
	// Inodes and InodesUsed are 0 when the kubelet does not report them.
	Inodes, InodesUsed int64
}

// Percent is UsedBytes in percent of CapacityBytes (0 when unknown).
func (f FSUsage) Percent() int {
	if f.CapacityBytes <= 0 {
		return 0
	}
	return int(f.UsedBytes * 100 / f.CapacityBytes)
}

// VolumeUsage is the fill of a persistent volume claim, as seen by the
// kubelet of a node where a pod mounts it.
type VolumeUsage struct {
	Namespace string
	PVC       string
	// Pod and Node mount the claim (the first one seen when several do).
	Pod  string
	Node string
	FSUsage
}

// ClusterOptions configures cluster monitoring. Zero values mean defaults.
type ClusterOptions struct {
	// History is the number of CPU/memory samples kept for the cluster and
	// each node (default 480: two hours at the default 15s interval).
	History int
	// DiskInterval is how often the kubelet stats are read (default 60s).
	DiskInterval time.Duration
	// DiskHistory is the number of disk samples kept per node (default 120:
	// two hours at the default interval).
	DiskHistory int
	// DiskConcurrency bounds parallel kubelet stats requests (default 4).
	DiskConcurrency int
	// StatsFetcher reads the kubelet stats summary of a node (nil = GET
	// /api/v1/nodes/<node>/proxy/stats/summary with the session's
	// clientset). Tests inject fixtures.
	StatsFetcher StatsFetcher
}

// StatsFetcher reads the raw kubelet stats summary (JSON) of a node.
type StatsFetcher func(ctx context.Context, s *cluster.Session, node string) ([]byte, error)

// Cluster monitoring defaults.
const (
	DefaultClusterHistory         = 480
	DefaultClusterDiskInterval    = 60 * time.Second
	DefaultClusterDiskHistory     = 120
	DefaultClusterDiskConcurrency = 4
)

func (o *ClusterOptions) withDefaults() {
	if o.History <= 0 {
		o.History = DefaultClusterHistory
	}
	if o.DiskInterval <= 0 {
		o.DiskInterval = DefaultClusterDiskInterval
	}
	if o.DiskHistory <= 0 {
		o.DiskHistory = DefaultClusterDiskHistory
	}
	if o.DiskConcurrency <= 0 {
		o.DiskConcurrency = DefaultClusterDiskConcurrency
	}
}
