package engine

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/theo-mrn/vigie/internal/core/cache"
	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Cluster monitoring internals (ADR 0010; the public types are in
// cluster_usage.go).
const (
	// diskRequestTimeout bounds one kubelet stats request.
	diskRequestTimeout = 10 * time.Second
	// diskSyncRetry is how soon a disk round is retried while the node
	// list is not loaded yet (bounded by ClusterOptions.DiskInterval).
	diskSyncRetry = time.Second
	// nodeRolePrefix marks the role labels of a node.
	nodeRolePrefix = "node-role.kubernetes.io/"

	// Short reasons of ClusterUsage.DiskError.
	diskErrForbidden    = "nodes/proxy is forbidden"
	diskErrNodesDenied  = "listing nodes is forbidden"
	diskErrUnreachable  = "kubelet stats unreachable"
	diskErrNotAvailable = "kubelet stats not available"
)

// clusterState is the cluster monitoring of one session: a collector
// goroutine reads the kubelet stats every DiskInterval (and, with
// MetricsOptions.Background, keeps node metrics polled) while collection
// lasts; the node metrics poller adds one cluster sample per round.
// Collection lasts for the whole session with Background, otherwise while
// ClusterUsage is called (it stops IdleTTL after the last call, dropping
// every sample).
type clusterState struct {
	e          *engine
	st         *state
	opts       ClusterOptions
	background bool

	mu      sync.Mutex
	running bool
	since   time.Time // collection start (zero when not running)
	lastUse time.Time // last ClusterUsage call
	history []ClusterSample
	disks   map[string]*nodeDisk // by node name
	disk    SourceState
	diskErr string
	// diskForbidden is when nodes/proxy was found forbidden (zero = not).
	diskForbidden time.Time
	// diskAnswered: a kubelet answered since the collection started.
	diskAnswered bool
	diskRounds   int // kubelet stats rounds run (tests)
}

// nodeDisk is the last known disk data of one node.
type nodeDisk struct {
	fs, imageFS *FSUsage
	hist        []FSUsage // oldest first, bounded by ClusterOptions.DiskHistory
	volumes     []VolumeUsage
}

// cluster returns the cluster monitoring state of a session, building it on
// first use (building it starts nothing).
func (e *engine) cluster(st *state) *clusterState {
	st.clusterOnce.Do(func() {
		st.cluster = &clusterState{
			e: e, st: st, opts: e.opts.Cluster, background: e.opts.Metrics.Background,
			disks: map[string]*nodeDisk{},
		}
	})
	return st.cluster
}

// ensure records activity and starts the collector if it is not running.
func (cs *clusterState) ensure() {
	now := cs.e.now()
	cs.mu.Lock()
	cs.lastUse = now
	if cs.running {
		cs.mu.Unlock()
		return
	}
	cs.running, cs.since = true, now
	cs.mu.Unlock()
	if !cs.e.tryBackground(cs.run) {
		cs.mu.Lock()
		cs.running, cs.since = false, time.Time{}
		cs.mu.Unlock()
	}
}

// run is the collector goroutine. It reads the kubelet stats right away
// (once the node list is loaded) then every DiskInterval and, with
// Background, keeps the node metrics scope active; it stops when the
// session is closed, the engine stops or (without Background) when
// ClusterUsage was not called for IdleTTL.
func (cs *clusterState) run(ctx context.Context) {
	ms := cs.e.metrics(cs.st)
	if cs.background {
		ms.pin()
		ms.touch(resource.Nodes.ID(), "")
	}
	tick := time.NewTicker(ms.opts.Interval)
	defer tick.Stop()
	disk := time.NewTimer(0)
	defer disk.Stop()
	for {
		select {
		case <-ctx.Done():
			cs.stop()
			return
		case <-tick.C:
			if cs.background {
				// Keeps the scope alive and re-checks discovery after
				// metricsRetryAfter when the metrics API was missing.
				ms.touch(resource.Nodes.ID(), "")
			}
		case <-disk.C:
			disk.Reset(cs.diskRound(ctx))
		}
		if !cs.keep() {
			return
		}
	}
}

// keep reports whether collection goes on, clearing the state when not
// (session closed, or idle without Background).
func (cs *clusterState) keep() bool {
	if s, ok := cs.e.mgr.Get(cs.st.name); !ok || s != cs.st.sess {
		cs.stop()
		return false
	}
	if cs.background {
		return true
	}
	ttl := cs.e.opts.Metrics.IdleTTL
	now := cs.e.now()
	cs.mu.Lock()
	idle := now.Sub(cs.lastUse) > ttl
	if idle {
		cs.clearLocked()
	}
	cs.mu.Unlock()
	return !idle
}

// stop clears the state when the collector exits.
func (cs *clusterState) stop() {
	cs.mu.Lock()
	cs.clearLocked()
	cs.mu.Unlock()
}

// clearLocked forgets every sample and marks the collector stopped.
func (cs *clusterState) clearLocked() {
	cs.running, cs.since = false, time.Time{}
	cs.history = nil
	clear(cs.disks)
	cs.disk, cs.diskErr, cs.diskForbidden, cs.diskAnswered = SourcePending, "", time.Time{}, false
}

// cachedNodes returns the nodes of the session cache, by name.
func (cs *clusterState) cachedNodes() ([]*corev1.Node, cache.Status) {
	objs, st := cs.st.sess.Cache().ListWithStatus(cs.st.kind(resource.Nodes), "")
	nodes := typedList[corev1.Node](objs)
	slices.SortFunc(nodes, func(a, b *corev1.Node) int { return cmp.Compare(a.Name, b.Name) })
	return nodes, st
}

// ---- cluster history ------------------------------------------------------------------

// recordRound adds the cluster sample of a node metrics round: the usage
// of the nodes polled and their allocatable, from the cached nodes (a node
// not in the cache yet is not counted), and the disk known at that time.
func (cs *clusterState) recordRound(round map[metricsKey]sample) {
	cs.mu.Lock()
	running := cs.running
	cs.mu.Unlock()
	if !running {
		return
	}
	nodes, _ := cs.cachedNodes()
	var smp ClusterSample
	counted := 0
	for _, n := range nodes {
		s, ok := round[metricsKey{node: true, name: n.Name}]
		if !ok {
			continue
		}
		counted++
		smp.CPUMilli += s.usage.CPUMilli
		smp.MemoryBytes += s.usage.MemoryBytes
		smp.CPUAllocMilli += n.Status.Allocatable.Cpu().MilliValue()
		smp.MemAllocBytes += n.Status.Allocatable.Memory().Value()
		if s.usage.Time.After(smp.Time) {
			smp.Time = s.usage.Time
		}
	}
	if counted == 0 {
		return
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if !cs.running {
		return
	}
	if n := len(cs.history); n > 0 && !smp.Time.After(cs.history[n-1].Time) {
		return // same metrics-server window
	}
	for _, n := range nodes {
		if d := cs.disks[n.Name]; d != nil && d.fs != nil {
			smp.DiskUsedBytes += d.fs.UsedBytes
			smp.DiskCapacityBytes += d.fs.CapacityBytes
		}
	}
	cs.history = appendBounded(cs.history, smp, cs.opts.History)
}

// appendBounded appends v, dropping the oldest values beyond limit.
func appendBounded[T any](s []T, v T, limit int) []T {
	if len(s) >= limit {
		s = append(s[:0], s[len(s)-limit+1:]...)
	}
	return append(s, v)
}

// ---- disk -----------------------------------------------------------------------------

// diskResult is the answer of one node's kubelet.
type diskResult struct {
	node string
	smp  nodeDiskSample
	err  error
}

// diskRound reads the kubelet stats of every node and returns the delay
// before the next round.
func (cs *clusterState) diskRound(ctx context.Context) time.Duration {
	interval := cs.opts.DiskInterval
	nodes, st := cs.cachedNodes()
	switch {
	case st.Forbidden:
		cs.setDisk(SourceForbidden, diskErrNodesDenied)
		return interval
	case !st.Synced:
		return min(diskSyncRetry, interval)
	}
	now := cs.e.now()
	cs.mu.Lock()
	forbidden := !cs.diskForbidden.IsZero() && now.Sub(cs.diskForbidden) < metricsRetryAfter
	cs.mu.Unlock()
	if forbidden {
		return interval
	}
	names := make([]string, len(nodes))
	for i, n := range nodes {
		names[i] = n.Name
	}
	results := cs.fetchDisks(ctx, names)
	if ctx.Err() != nil {
		return interval
	}
	if cs.recordDisks(names, results) {
		cs.st.sess.Cache().Notify(cs.st.kind(resource.Nodes))
	}
	return interval
}

// setDisk sets the disk source state, notifying the node subscribers when
// it changed.
func (cs *clusterState) setDisk(state SourceState, reason string) {
	cs.mu.Lock()
	changed := cs.disk != state || cs.diskErr != reason
	cs.disk, cs.diskErr = state, reason
	if state != SourceOK {
		clear(cs.disks)
	}
	cs.mu.Unlock()
	if changed {
		cs.st.sess.Cache().Notify(cs.st.kind(resource.Nodes))
	}
}

// fetchDisks reads the kubelet stats of the nodes, DiskConcurrency at a
// time.
func (cs *clusterState) fetchDisks(ctx context.Context, names []string) []diskResult {
	fetch := cs.opts.StatsFetcher
	if fetch == nil {
		fetch = defaultStatsFetcher
	}
	results := make([]diskResult, len(names))
	sem := make(chan struct{}, cs.opts.DiskConcurrency)
	var wg sync.WaitGroup
	for i, name := range names {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			results[i] = diskResult{node: name, err: ctx.Err()}
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			results[i] = cs.fetchDisk(ctx, fetch, name)
		}()
	}
	wg.Wait()
	return results
}

// fetchDisk reads and decodes the kubelet stats of one node.
func (cs *clusterState) fetchDisk(ctx context.Context, fetch StatsFetcher, name string) diskResult {
	rctx, cancel := context.WithTimeout(ctx, diskRequestTimeout)
	defer cancel()
	raw, err := fetch(rctx, cs.st.sess, name)
	if err != nil {
		return diskResult{node: name, err: err}
	}
	sum, err := decodeSummary(raw)
	if err != nil {
		return diskResult{node: name, err: err}
	}
	return diskResult{node: name, smp: sum.diskSample(name, cs.e.now())}
}

// recordDisks records a round of kubelet stats and reports whether
// anything changed. A node that did not answer keeps its last known data;
// nodes gone from the cache are forgotten.
func (cs *clusterState) recordDisks(names []string, results []diskResult) bool {
	now := cs.e.now()
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if !cs.running {
		return false
	}
	cs.diskRounds++
	prevState, prevErr := cs.disk, cs.diskErr
	var failures []error
	for _, r := range results {
		if r.err == nil {
			continue
		}
		if apierrors.IsForbidden(r.err) {
			slog.Debug("kubelet stats forbidden", "context", cs.st.name, "node", r.node)
			cs.diskForbidden = now
			clear(cs.disks)
			cs.disk, cs.diskErr = SourceForbidden, diskErrForbidden
			return true
		}
		slog.Debug("kubelet stats failed", "context", cs.st.name, "node", r.node, "err", r.err)
		failures = append(failures, r.err)
	}
	changed := cs.sweepDisksLocked(names)
	for _, r := range results {
		if r.err == nil {
			cs.diskAnswered = true
			if cs.recordNodeDiskLocked(r.node, r.smp) {
				changed = true
			}
		}
	}
	cs.diskForbidden = time.Time{}
	switch {
	case cs.diskAnswered:
		cs.disk, cs.diskErr = SourceOK, ""
	case len(failures) > 0:
		cs.disk, cs.diskErr = SourceUnavailable, diskErrorReason(failures)
	default:
		cs.disk, cs.diskErr = SourceOK, "" // no node to read
	}
	return changed || cs.disk != prevState || cs.diskErr != prevErr
}

// diskErrorReason is a short DiskError for kubelet stats that no node
// served.
func diskErrorReason(errs []error) string {
	for _, err := range errs {
		if errors.Is(err, errNoRESTConfig) {
			return diskErrNotAvailable
		}
	}
	return diskErrUnreachable
}

// sweepDisksLocked forgets the disk data of nodes gone from the cache.
func (cs *clusterState) sweepDisksLocked(names []string) bool {
	changed := false
	for name := range cs.disks {
		if !slices.Contains(names, name) {
			delete(cs.disks, name)
			changed = true
		}
	}
	return changed
}

// recordNodeDiskLocked stores the latest disk data of a node, appending
// to its history when the root filesystem sample is new.
func (cs *clusterState) recordNodeDiskLocked(name string, smp nodeDiskSample) bool {
	d := cs.disks[name]
	if d == nil {
		d = &nodeDisk{}
		cs.disks[name] = d
	}
	d.imageFS, d.volumes = smp.imageFS, smp.volumes
	if smp.fs == nil {
		return true
	}
	d.fs = smp.fs
	if n := len(d.hist); n > 0 && !smp.fs.Time.After(d.hist[n-1].Time) {
		return true
	}
	d.hist = appendBounded(d.hist, *smp.fs, cs.opts.DiskHistory)
	return true
}

// ---- ClusterUsage ---------------------------------------------------------------------

// ClusterUsage implements Engine. It reads the cache only (it never waits
// for the network). Without MetricsOptions.Background the call counts as
// node metrics and disk activity: collection starts with the first call
// and stops IdleTTL after the last one.
func (e *engine) ClusterUsage() ClusterUsage {
	st, id := e.current()
	out := ClusterUsage{SessionID: id}
	if st == nil {
		return out
	}
	ms, cs := e.metrics(st), e.cluster(st)
	if !e.opts.Metrics.Background {
		ms.touch(resource.Nodes.ID(), "")
	}
	cs.ensure()
	nodes, _ := cs.cachedNodes()
	hists, metricsState := ms.nodeHistories()
	out.Metrics = metricsState
	out.Nodes = make([]NodeUsage, 0, len(nodes))
	for _, n := range nodes {
		u := nodeUsageOf(n)
		if h := hists[n.Name]; len(h) > 0 {
			u.History, u.Current = h, h[len(h)-1]
		}
		out.Nodes = append(out.Nodes, u)
	}
	cs.fill(&out)
	return out
}

// nodeUsageOf is the usage of a node without samples: name, readiness,
// roles and allocatable.
func nodeUsageOf(n *corev1.Node) NodeUsage {
	u := NodeUsage{
		Name:          n.Name,
		CPUAllocMilli: n.Status.Allocatable.Cpu().MilliValue(),
		MemAllocBytes: n.Status.Allocatable.Memory().Value(),
	}
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			u.Ready = c.Status == corev1.ConditionTrue
		}
	}
	for l := range n.Labels {
		if role, ok := strings.CutPrefix(l, nodeRolePrefix); ok && role != "" {
			u.Roles = append(u.Roles, role)
		}
	}
	slices.Sort(u.Roles)
	return u
}

// fill copies the collection state, the cluster history, the disks of the
// listed nodes and the volumes into out.
func (cs *clusterState) fill(out *ClusterUsage) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	out.Since = cs.since
	out.Disk, out.DiskError = cs.disk, cs.diskErr
	out.History = slices.Clone(cs.history)
	seen := map[[2]string]bool{}
	for i := range out.Nodes {
		n := &out.Nodes[i]
		d := cs.disks[n.Name]
		if d == nil {
			continue
		}
		n.FS, n.ImageFS = cloneFS(d.fs), cloneFS(d.imageFS)
		n.DiskHistory = slices.Clone(d.hist)
		for _, v := range d.volumes {
			k := [2]string{v.Namespace, v.PVC}
			if !seen[k] {
				seen[k] = true
				out.Volumes = append(out.Volumes, v)
			}
		}
	}
	slices.SortFunc(out.Volumes, compareVolumes)
}

// compareVolumes orders volumes fullest first, then by namespace and name.
func compareVolumes(a, b VolumeUsage) int {
	return cmp.Or(
		cmp.Compare(fillRatio(b.FSUsage), fillRatio(a.FSUsage)),
		cmp.Compare(a.Namespace, b.Namespace),
		cmp.Compare(a.PVC, b.PVC),
	)
}

// fillRatio is used/capacity (0 when the capacity is unknown).
func fillRatio(f FSUsage) float64 {
	if f.CapacityBytes <= 0 {
		return 0
	}
	return float64(f.UsedBytes) / float64(f.CapacityBytes)
}

func cloneFS(f *FSUsage) *FSUsage {
	if f == nil {
		return nil
	}
	c := *f
	return &c
}

// diskRoundCount is the number of kubelet stats rounds recorded (tests).
func (cs *clusterState) diskRoundCount() int {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.diskRounds
}

// isRunning reports whether the collector runs (tests).
func (cs *clusterState) isRunning() bool {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.running
}

// ---- problems -------------------------------------------------------------------------

// cpuAverageWindow is the window of the CPU average checked for saturation.
const cpuAverageWindow = 5 * time.Minute

// saturationInput is the node and volume usage known for problem
// detection: node metrics (when polled) and the disk data of the cluster
// collection (when it runs). Volumes are limited to the namespace ("" =
// all). It only reads: nothing starts polling.
func (e *engine) saturationInput(st *state, nodes []*corev1.Node, namespace string) (map[string]problems.NodeUsage, []problems.VolumeUsage) {
	hists, _ := e.metrics(st).nodeHistories()
	cs := e.cluster(st)
	cs.mu.Lock()
	defer cs.mu.Unlock()
	out := map[string]problems.NodeUsage{}
	for _, n := range nodes {
		var u problems.NodeUsage
		if h := hists[n.Name]; len(h) > 0 {
			u.CPUAvgMilli = averageCPU(h, cpuAverageWindow)
			u.MemoryBytes = h[len(h)-1].MemoryBytes
			u.CPUAllocMilli = n.Status.Allocatable.Cpu().MilliValue()
			u.MemAllocBytes = n.Status.Allocatable.Memory().Value()
		}
		if d := cs.disks[n.Name]; d != nil && d.fs != nil {
			u.DiskUsedBytes, u.DiskCapacityBytes = d.fs.UsedBytes, d.fs.CapacityBytes
		}
		if u != (problems.NodeUsage{}) {
			out[n.Name] = u
		}
	}
	var vols []problems.VolumeUsage
	seen := map[[2]string]bool{}
	for _, name := range slices.Sorted(maps.Keys(cs.disks)) {
		for _, v := range cs.disks[name].volumes {
			k := [2]string{v.Namespace, v.PVC}
			if seen[k] || (namespace != AllNamespaces && v.Namespace != namespace) {
				continue
			}
			seen[k] = true
			vols = append(vols, problems.VolumeUsage{
				Namespace: v.Namespace, PVC: v.PVC, UsedBytes: v.UsedBytes, CapacityBytes: v.CapacityBytes,
				OnNodeDisk: cs.disks[name].fs != nil && cs.disks[name].fs.CapacityBytes == v.CapacityBytes,
			})
		}
	}
	return out, vols
}

// averageCPU is the average CPU of the samples within window of the latest
// one (oldest first).
func averageCPU(hist []Usage, window time.Duration) int64 {
	from := hist[len(hist)-1].Time.Add(-window)
	var sum, n int64
	for i := len(hist) - 1; i >= 0 && !hist[i].Time.Before(from); i-- {
		sum += hist[i].CPUMilli
		n++
	}
	return sum / n
}
