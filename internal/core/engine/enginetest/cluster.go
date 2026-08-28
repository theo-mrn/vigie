package enginetest

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Cluster monitoring (ADR 0010) in the fake: two hours of CPU/memory
// history per node and for the whole cluster, node filesystems and the fill
// of a few volume claims, generated deterministically from the seeded nodes
// and their metrics. The last samples of a node are its seeded metrics
// history (what the Usage panel and the node list show); the older ones
// follow a slow, gentle wave joined smoothly to them. Like the real engine,
// ClusterUsage is a cache read: the data is computed on each call from the
// dataset, so it follows the metrics churn of a demo.

// clusterState is the cluster monitoring part of a dataset.
type clusterState struct {
	disks   []nodeDisk
	volumes []volumeSpec
	// sources overrides the state of the generated data (SetClusterSources).
	sources *clusterSources
	// override replaces the generated data entirely (SetClusterUsage).
	override *engine.ClusterUsage
}

// nodeDisk is the seeded root filesystem of a node: its capacity and fill
// now, and how much it grew over the two hours of history.
type nodeDisk struct {
	node     string
	capacity int64
	pct      float64
	growth   float64 // percentage points over the history
	seed     uint32
}

// volumeSpec is a seeded volume claim mounted by a pod.
type volumeSpec struct {
	ns, pvc, pod, node string
	capacity           int64
	pct                float64
}

type clusterSources struct {
	metrics, disk engine.SourceState
	diskErr       string
}

// clusterSpan is the length of the generated history (two hours, like the
// real engine's defaults).
const clusterSpan = engine.DefaultClusterHistory * MetricsStep

// volumeClaim describes a claim the seed mounts in the pods whose name
// starts with podPrefix.
type volumeClaim struct {
	ns, pvc, podPrefix string
	capacity           int64
	pct                float64
}

// devVolumes are the claims of the dev and staging datasets: the postgres
// data volume is almost full.
var devVolumes = []volumeClaim{
	{"data", "data-postgres-0", "postgres-0", 10 * gi, 93},
	{"monitoring", "prometheus-data", "prometheus", 50 * gi, 71},
	{"payments", "ledger-journal", "ledger", 20 * gi, 46},
	{"monitoring", "grafana-storage", "grafana", 5 * gi, 24},
}

// prodVolumes are the claims of the prod dataset.
var prodVolumes = []volumeClaim{
	{"payments", "ledger-journal", "ledger", 200 * gi, 58},
}

// cluster seeds the node filesystems and the volume claims mounted by the
// pods of the dataset (the claims also get a row in the PVC list). The
// third node's disk is at 88%, over the kubelet's 85% eviction threshold.
func (s *seeder) cluster(claims []volumeClaim) {
	st := &s.ds.cluster
	if l := s.ds.Lists[resource.Nodes.ID()]; l != nil {
		fill := []float64{38, 52, 88}
		capacity := []int64{60 * gi, 120 * gi, 100 * gi}
		for i, o := range l.Objects {
			h := hash32(o.Row.Name)
			d := nodeDisk{node: o.Row.Name, capacity: 100 * gi, pct: float64(30 + h%40), growth: 1, seed: h}
			if i < len(fill) {
				d.capacity, d.pct = capacity[i], fill[i]
			}
			if d.pct >= 80 {
				d.growth = 3.5 // filling up: the reason it is worth a look
			}
			st.disks = append(st.disks, d)
		}
	}
	pods := s.ds.Lists[resource.Pods.ID()]
	if pods == nil {
		return
	}
	pvcs := s.list(resource.PersistentVolumeClaims, pvcColumns())
	for _, c := range claims {
		i := slices.IndexFunc(pods.Objects, func(o *Object) bool {
			return o.Row.Namespace == c.ns && strings.HasPrefix(o.Row.Name, c.podPrefix) && o.Node != ""
		})
		if i < 0 {
			continue
		}
		pod := pods.Objects[i]
		st.volumes = append(st.volumes, volumeSpec{ns: c.ns, pvc: c.pvc, pod: pod.Row.Name, node: pod.Node, capacity: c.capacity, pct: c.pct})
		size := FormatMemory(c.capacity)
		if c.capacity < 10*gi {
			size = fmt.Sprintf("%dGi", c.capacity/gi)
		}
		vol := "pvc-" + string(uidFor(s.ctx, "pv", c.ns, c.pvc))[:13]
		r := s.row(resource.PersistentVolumeClaims, c.ns, c.pvc, 40*day, map[string]string{"app": c.podPrefix}, render.HealthOK,
			render.Text(c.pvc), render.Cell{Text: "Bound", Health: render.HealthOK}, render.Cell{Text: vol, Attr: render.AttrCode},
			render.Text(size), render.Text("RWO"), render.Cell{Text: "standard", Attr: render.AttrMuted}, render.Text(""))
		pvcs.Objects = append(pvcs.Objects, &Object{Row: r, Details: render.Details{Sections: []render.Section{
			{Title: "PersistentVolumeClaim", Fields: []render.Field{
				{Key: "Status", Value: "Bound", Health: render.HealthOK},
				{Key: "Volume", Value: vol, Attr: render.AttrCode},
				{Key: "Capacity", Value: size}, {Key: "Access modes", Value: "ReadWriteOnce"},
				{Key: "Storage class", Value: "standard"},
				{Key: "Used by", Value: pod.Row.Name, Link: &resource.Ref{Kind: resource.Pods.ID(), Namespace: c.ns, Name: pod.Row.Name}},
			}},
		}}})
	}
}

// pvcColumns are the columns of the PVC list, like kubectl get pvc.
func pvcColumns() []render.Column {
	return []render.Column{
		col("name", "NAME", 18, 3),
		col("status", "STATUS", 8, 0),
		col("volume", "VOLUME", 16, 1),
		right(col("capacity", "CAPACITY", 8, 0)),
		col("accessModes", "ACCESS MODES", 12, 0),
		col("storageClass", "STORAGECLASS", 12, 0),
		ageCol(),
	}
}

// ClusterUsage implements engine.Engine: the generated cluster usage of the
// active context (see SetClusterUsage and SetClusterSources).
func (f *Fake) ClusterUsage() engine.ClusterUsage {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clusterReads++
	ds := f.dataLocked()
	if ds == nil {
		return engine.ClusterUsage{SessionID: f.sessionID}
	}
	if o := ds.cluster.override; o != nil {
		u := cloneClusterUsage(*o)
		if u.SessionID == 0 {
			u.SessionID = f.sessionID
		}
		return u
	}
	return f.buildClusterLocked(ds)
}

// buildClusterLocked generates the cluster usage of a dataset.
func (f *Fake) buildClusterLocked(ds *Dataset) engine.ClusterUsage {
	u := engine.ClusterUsage{SessionID: f.sessionID}
	nodes := ds.Lists[resource.Nodes.ID()]
	if nodes == nil || len(nodes.Objects) == 0 {
		return u // nothing collected yet: both sources pending
	}
	u.Since = f.now.Add(-clusterSpan)
	u.Metrics, u.Disk = engine.SourceOK, engine.SourcePending
	if ds.MetricsUnavailable {
		u.Metrics = engine.SourceUnavailable
	}
	if len(ds.cluster.disks) > 0 {
		u.Disk = engine.SourceOK
	}
	if src := ds.cluster.sources; src != nil {
		u.Metrics, u.Disk, u.DiskError = src.metrics, src.disk, src.diskErr
	}

	// The time grid: every MetricsStep, ending at the newest node sample.
	end := f.now
	for _, o := range nodes.Objects {
		if m, ok := ds.Metrics[RefKey(resource.Nodes.ID(), "", o.Row.Name)]; ok && m.Current.Time.After(end) {
			end = m.Current.Time
		}
	}
	n := engine.DefaultClusterHistory
	times := make([]time.Time, n)
	for k := range times {
		times[k] = end.Add(-time.Duration(n-1-k) * MetricsStep)
	}

	for i, o := range nodes.Objects {
		key := RefKey(resource.Nodes.ID(), "", o.Row.Name)
		m, hasM := ds.Metrics[key]
		nu := engine.NodeUsage{
			Name:  o.Row.Name,
			Ready: nodeReady(o.Row),
			Roles: nodeRoles(o.Row),
			// The seed's allocatable (8 CPU, 16Gi), as the node metrics say.
			CPUAllocMilli: 8000, MemAllocBytes: 16 * gi,
		}
		if hasM && m.CPULimitMilli > 0 {
			nu.CPUAllocMilli, nu.MemAllocBytes = m.CPULimitMilli, m.MemLimitBytes
		}
		if u.Metrics == engine.SourceOK {
			nu.History = nodeHistory(m, hasM, ds.shapes[key], i, hash32(o.Row.Name), times)
			nu.Current = nu.History[len(nu.History)-1]
		}
		if u.Disk == engine.SourceOK {
			if d, ok := diskOf(ds, o.Row.Name); ok {
				nu.DiskHistory = make([]engine.FSUsage, engine.DefaultClusterDiskHistory)
				for k := range nu.DiskHistory {
					nu.DiskHistory[k] = d.at(end.Add(-time.Duration(len(nu.DiskHistory)-1-k)*engine.DefaultClusterDiskInterval), end)
				}
				last := nu.DiskHistory[len(nu.DiskHistory)-1]
				nu.FS = &last
			}
		}
		u.Nodes = append(u.Nodes, nu)
	}
	slices.SortFunc(u.Nodes, func(a, b engine.NodeUsage) int { return strings.Compare(a.Name, b.Name) })

	if u.Metrics == engine.SourceOK {
		u.History = make([]engine.ClusterSample, n)
		for k, t := range times {
			s := engine.ClusterSample{Time: t}
			for _, nu := range u.Nodes {
				s.CPUMilli += nu.History[k].CPUMilli
				s.MemoryBytes += nu.History[k].MemoryBytes
				s.CPUAllocMilli += nu.CPUAllocMilli
				s.MemAllocBytes += nu.MemAllocBytes
				if u.Disk != engine.SourceOK {
					continue
				}
				if d, ok := diskOf(ds, nu.Name); ok {
					fs := d.at(t, end)
					s.DiskUsedBytes += fs.UsedBytes
					s.DiskCapacityBytes += fs.CapacityBytes
				}
			}
			u.History[k] = s
		}
	}
	if u.Disk == engine.SourceOK {
		for _, v := range ds.cluster.volumes {
			used := int64(math.Ceil(float64(v.capacity) * v.pct / 100))
			u.Volumes = append(u.Volumes, engine.VolumeUsage{
				Namespace: v.ns, PVC: v.pvc, Pod: v.pod, Node: v.node,
				FSUsage: engine.FSUsage{Time: end, UsedBytes: used, CapacityBytes: v.capacity, AvailableBytes: v.capacity - used},
			})
		}
		slices.SortStableFunc(u.Volumes, func(a, b engine.VolumeUsage) int {
			return -compareRatio(a.UsedBytes, a.CapacityBytes, b.UsedBytes, b.CapacityBytes)
		})
	}
	return u
}

// compareRatio compares au/ac with bu/bc.
func compareRatio(au, ac, bu, bc int64) int {
	ra, rb := 0.0, 0.0
	if ac > 0 {
		ra = float64(au) / float64(ac)
	}
	if bc > 0 {
		rb = float64(bu) / float64(bc)
	}
	switch {
	case ra < rb:
		return -1
	case ra > rb:
		return 1
	}
	return 0
}

func diskOf(ds *Dataset, node string) (nodeDisk, bool) {
	for _, d := range ds.cluster.disks {
		if d.node == node {
			return d, true
		}
	}
	return nodeDisk{}, false
}

// at is the filesystem of the node at t (quantized to the disk poll
// interval), end being the newest sample: the fill grows slowly toward
// its seeded value, with a little noise.
func (d nodeDisk) at(t, end time.Time) engine.FSUsage {
	step := engine.DefaultClusterDiskInterval
	age := end.Sub(t)
	if age < 0 {
		age = 0
	}
	age = ((age + step - 1) / step) * step
	at := end.Add(-age)
	pct := d.pct - d.growth*float64(age)/float64(clusterSpan) + 0.15*noise(d.seed, int(at.Unix()/int64(step.Seconds())), 7)
	used := int64(float64(d.capacity) * min(max(pct, 0), 100) / 100)
	return engine.FSUsage{
		Time: at, UsedBytes: used, CapacityBytes: d.capacity, AvailableBytes: d.capacity - used,
		Inodes: 6_553_600, InodesUsed: int64(6_553_600 * min(max(pct, 0), 100) / 400),
	}
}

// nodeHistory is the CPU/memory history of a node on the time grid: its
// seeded metrics history at the end, slower waves of the same amplitude
// before (a deploy 50 minutes ago raised memory, a batch job loaded the
// busiest node 35 minutes ago), joined to it by an offset that fades over
// ten minutes.
func nodeHistory(m engine.Metrics, hasM bool, u usageShape, i int, seed uint32, times []time.Time) []engine.Usage {
	if u.cpuBase == 0 {
		u = usageShape{cpuBase: float64(900 + 2100*i), cpuAmp: 300, memBase: float64(2+5*i) * gi, memAmp: 0.4 * gi, seed: seed}
	}
	end := times[len(times)-1]
	ph := float64(u.seed%628) / 100
	gentle := func(t time.Time) (float64, float64) {
		x := float64(t.Unix()) / MetricsStep.Seconds()
		ago := end.Sub(t).Minutes()
		cpu := u.cpuBase + u.cpuAmp*(0.8*math.Sin(2*math.Pi*x/120+ph)+0.35*math.Sin(2*math.Pi*x/37+2*ph)+0.25*noise(u.seed, int(x), 1))
		if i == 2 && ago > 30 && ago < 41 { // the batch job
			cpu += 0.25 * 8000 * math.Sin(math.Pi*(41-ago)/11)
		}
		mem := u.memBase + u.memAmp*(math.Sin(2*math.Pi*x/300+ph)+0.1*noise(u.seed, int(x), 2))
		mem -= 0.08 * u.memBase / (1 + math.Exp((50-ago)*1.5)) // before the deploy
		return cpu, mem
	}
	out := make([]engine.Usage, len(times))
	var recent []engine.Usage
	if hasM {
		recent = m.History
		if len(recent) > len(times) {
			recent = recent[len(recent)-len(times):]
		}
	}
	split := len(times) - len(recent)
	var dCPU, dMem float64
	var t0 time.Time
	if len(recent) > 0 {
		t0 = times[split]
		c, mm := gentle(t0)
		dCPU, dMem = float64(recent[0].CPUMilli)-c, float64(recent[0].MemoryBytes)-mm
	}
	for k := 0; k < split; k++ {
		c, mm := gentle(times[k])
		if len(recent) > 0 {
			w := math.Exp(-float64(t0.Sub(times[k])) / float64(10*time.Minute))
			c, mm = c+dCPU*w, mm+dMem*w
		}
		out[k] = engine.Usage{Time: times[k], CPUMilli: int64(max(1, c)), MemoryBytes: int64(max(mi, mm))}
	}
	for k, r := range recent {
		r.Time = times[split+k]
		out[split+k] = r
	}
	return out
}

// noise is a deterministic value in [-1, 1].
func noise(seed uint32, i, k int) float64 {
	h := hash32(fmt.Sprintf("%d/%d/%d", seed, i, k))
	return float64(h%2001)/1000 - 1
}

// nodeReady reads the Ready condition from a node row's status
// ("Ready,SchedulingDisabled" is ready, "NotReady" is not).
func nodeReady(r render.Row) bool {
	if len(r.Cells) < 2 {
		return true
	}
	for _, p := range strings.Split(r.Cells[1].Text, ",") {
		if p == "Ready" {
			return true
		}
	}
	return false
}

// nodeRoles reads the roles from a node row ("<none>" is no role).
func nodeRoles(r render.Row) []string {
	if len(r.Cells) < 3 || r.Cells[2].Text == "" || r.Cells[2].Text == "<none>" {
		return nil
	}
	return strings.Split(r.Cells[2].Text, ",")
}

// cloneClusterUsage deep-copies a cluster usage, so callers cannot mutate
// the fake's state.
func cloneClusterUsage(u engine.ClusterUsage) engine.ClusterUsage {
	u.History = slices.Clone(u.History)
	u.Volumes = slices.Clone(u.Volumes)
	u.Nodes = slices.Clone(u.Nodes)
	for i := range u.Nodes {
		n := &u.Nodes[i]
		n.Roles = slices.Clone(n.Roles)
		n.History = slices.Clone(n.History)
		n.DiskHistory = slices.Clone(n.DiskHistory)
		if n.FS != nil {
			fs := *n.FS
			n.FS = &fs
		}
		if n.ImageFS != nil {
			fs := *n.ImageFS
			n.ImageFS = &fs
		}
	}
	return u
}

// SetClusterUsage replaces what ClusterUsage returns for the active
// context (its SessionID is filled in when zero). ResetClusterUsage goes
// back to the generated data.
func (f *Fake) SetClusterUsage(u engine.ClusterUsage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ds := f.dataLocked(); ds != nil {
		c := cloneClusterUsage(u)
		ds.cluster.override = &c
	}
}

// ResetClusterUsage drops SetClusterUsage and SetClusterSources for the
// active context.
func (f *Fake) ResetClusterUsage() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ds := f.dataLocked(); ds != nil {
		ds.cluster.override, ds.cluster.sources = nil, nil
	}
}

// SetClusterSources sets the state of the generated cluster data of the
// active context, like the real engine reports it: without metrics
// (pending, forbidden, unavailable) there is no CPU/memory history;
// without disk data, no filesystems and no volumes. diskErr is the
// reason shown for a forbidden or unavailable disk source.
func (f *Fake) SetClusterSources(metrics, disk engine.SourceState, diskErr string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ds := f.dataLocked(); ds != nil {
		ds.cluster.sources = &clusterSources{metrics: metrics, disk: disk, diskErr: diskErr}
	}
}

// ClusterReads counts the calls to ClusterUsage (tests check the UI only
// reads it while the cluster view is on screen).
func (f *Fake) ClusterReads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.clusterReads
}
