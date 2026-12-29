package engine

import (
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Stable IDs of the metrics columns List adds to pods and nodes when the
// cluster serves metrics.k8s.io (metrics-server).
const (
	// MetricsCPUColumnID is the CPU usage column ("CPU", kubectl-top style: "12m").
	MetricsCPUColumnID = "metrics.cpu"
	// MetricsMemColumnID is the memory usage column ("MEM": "34Mi").
	MetricsMemColumnID = "metrics.mem"
	// MetricsCPURequestColumnID is the wide pod column "%CPU/R": CPU usage
	// in percent of the pod's CPU requests.
	MetricsCPURequestColumnID = "metrics.cpu.request"
	// MetricsCPULimitColumnID is the wide pod column "%CPU/L": in percent of
	// limits. Nodes use it for "%CPU", in percent of allocatable (like
	// Metrics.CPULimitMilli).
	MetricsCPULimitColumnID = "metrics.cpu.limit"
	// MetricsMemRequestColumnID is the wide pod column "%MEM/R".
	MetricsMemRequestColumnID = "metrics.mem.request"
	// MetricsMemLimitColumnID is the wide pod column "%MEM/L"; nodes use it
	// for "%MEM", in percent of allocatable.
	MetricsMemLimitColumnID = "metrics.mem.limit"
)

// Texts of special metrics cells.
const (
	// MetricsCellNone is shown (muted) once metrics-server was polled but
	// has no sample for the object (pod not running yet, completed…).
	MetricsCellNone = "-"
	// MetricsCellNA is shown (muted) in a percent column when the
	// denominator is unset (no request, or a container without limit).
	MetricsCellNA = "n/a"
)

// Health thresholds of the metrics cells, in percent of the limit (pods:
// the tightest container limit, so a container close to being OOM-killed
// or throttled is flagged even when the pod total looks fine) or of the
// node's allocatable resources.
const (
	MetricsWarnPercent = 80
	MetricsBadPercent  = 95
)

func metricsColumns(node bool) []render.Column {
	col := func(id, title string, minWidth int, wide bool) render.Column {
		return render.Column{ID: id, Title: title, MinWidth: minWidth, Wide: wide, Align: render.AlignRight, Source: contrib.Builtin}
	}
	cols := []render.Column{col(MetricsCPUColumnID, "CPU", 6, false), col(MetricsMemColumnID, "MEM", 7, false)}
	if node {
		return append(cols, col(MetricsCPULimitColumnID, "%CPU", 5, true), col(MetricsMemLimitColumnID, "%MEM", 5, true))
	}
	return append(cols,
		col(MetricsCPURequestColumnID, "%CPU/R", 6, true), col(MetricsCPULimitColumnID, "%CPU/L", 6, true),
		col(MetricsMemRequestColumnID, "%MEM/R", 6, true), col(MetricsMemLimitColumnID, "%MEM/L", 6, true))
}

// metricsDecorator adds the metrics cells to the rows of one List call of
// pods or nodes.
//
// Cells:
//   - Pending until the scope was polled once;
//   - "-" (muted) when metrics-server has no sample for the object;
//   - CPU "12m" and MEM "34Mi" otherwise (kubectl top units), with Warn at
//     MetricsWarnPercent and Bad at MetricsBadPercent of the tightest
//     container limit (pods) or of allocatable (nodes);
//   - percents as integers ("45"), "n/a" (muted) when the request, limit or
//     allocatable is unset; limit percents carry the same health.
type metricsDecorator struct {
	ms     *metricsState
	node   bool
	index  int // position of the first metrics column
	n      int // number of metrics columns
	polled bool
}

// decorator returns the metrics decorator of a list of kind k in namespace
// ns with columns cols (SEC already inserted), or nil when the kind gets no
// metrics columns. It counts as metrics activity (starts the poller).
func (ms *metricsState) decorator(k resource.Kind, ns string, cols []render.Column) *metricsDecorator {
	id := k.ID()
	if !isMetricsKind(id) || !ms.touch(id, ns) {
		return nil
	}
	node := id == resource.Nodes.ID()
	now := ms.e.now()
	ms.mu.Lock()
	var polled bool
	if node {
		if ms.forbiddenLocked(ms.nodes, now) {
			ms.mu.Unlock()
			return nil
		}
		polled = ms.nodes != nil && ms.nodes.polled
	} else {
		all := ms.pods[""]
		own := ms.pods[ns]
		allOK := all != nil && !ms.forbiddenLocked(all, now)
		ownOK := own != nil && !ms.forbiddenLocked(own, now)
		if !allOK && (ns == "" || !ownOK) {
			ms.mu.Unlock()
			return nil
		}
		polled = (allOK && all.polled) || (ownOK && own.polled)
	}
	ms.mu.Unlock()
	d := &metricsDecorator{ms: ms, node: node, index: len(cols), polled: polled}
	d.n = len(metricsColumns(node))
	for i, c := range cols {
		if c.Wide {
			d.index = i
			break
		}
	}
	return d
}

// columns returns cols with the metrics columns inserted (a new slice).
func (d *metricsDecorator) columns(cols []render.Column) []render.Column {
	mc := metricsColumns(d.node)
	out := make([]render.Column, 0, len(cols)+len(mc))
	out = append(out, cols[:d.index]...)
	out = append(out, mc...)
	return append(out, cols[d.index:]...)
}

func (d *metricsDecorator) lock()   { d.ms.mu.Lock() }
func (d *metricsDecorator) unlock() { d.ms.mu.Unlock() }

// versionLocked returns the version of the metrics cells of an object (see
// verMetricsPending, verMetricsNone) and its series; last is the series it
// had last time, if any. Callers hold the lock.
func (d *metricsDecorator) versionLocked(ns, name string, last *series) (uint64, *series) {
	if !d.polled {
		return verMetricsPending, nil
	}
	s := last
	if s == nil || s.gone {
		key := metricsKey{node: d.node, namespace: ns, name: name}
		if d.node {
			key.namespace = ""
		}
		s = d.ms.series[key]
	}
	if s == nil || len(s.hist) == 0 {
		return verMetricsNone, nil
	}
	return s.ver, s
}

// decorate returns cells with the metrics cells of obj inserted (a new slice).
func (d *metricsDecorator) decorate(cells []render.Cell, obj runtime.Object, s *series, ver uint64) []render.Cell {
	i := min(d.index, len(cells))
	out := make([]render.Cell, 0, len(cells)+d.n)
	out = append(out, cells[:i]...)
	out = d.appendCells(out, obj, s, ver)
	return append(out, cells[i:]...)
}

var (
	metricsPendingCell = render.Cell{Pending: true}
	metricsNoneCell    = render.Cell{Text: MetricsCellNone, Attr: render.AttrMuted}
	metricsNACell      = render.Cell{Text: MetricsCellNA, Attr: render.AttrMuted}
)

func (d *metricsDecorator) appendCells(out []render.Cell, obj runtime.Object, s *series, ver uint64) []render.Cell {
	switch ver {
	case verMetricsPending:
		for range d.n {
			out = append(out, metricsPendingCell)
		}
		return out
	case verMetricsNone:
		for range d.n {
			out = append(out, metricsNoneCell)
		}
		return out
	}
	u := s.hist[len(s.hist)-1]
	if d.node {
		var cpuAlloc, memAlloc int64
		if n, ok := typedMetricsObject(obj).(*corev1.Node); ok {
			cpuAlloc, memAlloc = n.Status.Allocatable.Cpu().MilliValue(), n.Status.Allocatable.Memory().Value()
		}
		cpuH, memH := percentHealth(u.CPUMilli, cpuAlloc), percentHealth(u.MemoryBytes, memAlloc)
		return append(out,
			render.Cell{Text: FormatCPU(u.CPUMilli), Health: cpuH},
			render.Cell{Text: FormatMemory(u.MemoryBytes), Health: memH},
			percentCell(u.CPUMilli, cpuAlloc, cpuH), percentCell(u.MemoryBytes, memAlloc, memH))
	}
	var r podRes
	if p, ok := typedMetricsObject(obj).(*corev1.Pod); ok {
		r = podResources(p)
	}
	cpuH, memH := r.health(u, s.containers)
	return append(out,
		render.Cell{Text: FormatCPU(u.CPUMilli), Health: cpuH},
		render.Cell{Text: FormatMemory(u.MemoryBytes), Health: memH},
		percentCell(u.CPUMilli, r.cpuReq, render.HealthUnknown), percentCell(u.CPUMilli, r.cpuLim, percentHealth(u.CPUMilli, r.cpuLim)),
		percentCell(u.MemoryBytes, r.memReq, render.HealthUnknown), percentCell(u.MemoryBytes, r.memLim, percentHealth(u.MemoryBytes, r.memLim)))
}

// FormatCPU formats millicores like kubectl top ("12m").
func FormatCPU(milli int64) string { return strconv.FormatInt(milli, 10) + "m" }

// FormatMemory formats bytes like kubectl top ("34Mi").
func FormatMemory(b int64) string { return strconv.FormatInt(b/(1<<20), 10) + "Mi" }

// percent returns usage in percent of denom (0 < denom).
func percent(usage, denom int64) int64 {
	return int64(float64(usage) / float64(denom) * 100)
}

func percentCell(usage, denom int64, h render.Health) render.Cell {
	if denom <= 0 {
		return metricsNACell
	}
	return render.Cell{Text: strconv.FormatInt(percent(usage, denom), 10), Health: h}
}

// percentHealth is Warn/Bad from MetricsWarnPercent/MetricsBadPercent of
// denom, Unknown (no opinion) below or when denom is unset.
func percentHealth(usage, denom int64) render.Health {
	if denom <= 0 {
		return render.HealthUnknown
	}
	switch p := percent(usage, denom); {
	case p >= MetricsBadPercent:
		return render.HealthBad
	case p >= MetricsWarnPercent:
		return render.HealthWarn
	}
	return render.HealthUnknown
}

func worse(a, b render.Health) render.Health {
	rank := func(h render.Health) int {
		switch h {
		case render.HealthBad:
			return 2
		case render.HealthWarn:
			return 1
		}
		return 0
	}
	if rank(b) > rank(a) {
		return b
	}
	return a
}

// podRes is the requests and limits of a pod's regular containers. A pod
// limit is set only when every container has one (otherwise the pod is not
// bounded); container limits are kept for the per-container health.
type podRes struct {
	cpuReq, cpuLim, memReq, memLim int64
	limits                         []containerLimit
}

type containerLimit struct {
	name     string
	cpu, mem int64
}

func podResources(p *corev1.Pod) podRes {
	var r podRes
	cpuAll, memAll := len(p.Spec.Containers) > 0, len(p.Spec.Containers) > 0
	for i := range p.Spec.Containers {
		c := &p.Spec.Containers[i].Resources
		r.cpuReq += c.Requests.Cpu().MilliValue()
		r.memReq += c.Requests.Memory().Value()
		cl, ml := c.Limits.Cpu().MilliValue(), c.Limits.Memory().Value()
		if cl == 0 {
			cpuAll = false
		}
		if ml == 0 {
			memAll = false
		}
		r.cpuLim += cl
		r.memLim += ml
		if cl > 0 || ml > 0 {
			r.limits = append(r.limits, containerLimit{name: p.Spec.Containers[i].Name, cpu: cl, mem: ml})
		}
	}
	if !cpuAll {
		r.cpuLim = 0
	}
	if !memAll {
		r.memLim = 0
	}
	return r
}

// health is the CPU and memory health of a pod sample: the worst of the
// pod total against the pod limit and of each container against its own
// limit (memory near a container limit = OOM-kill risk).
func (r *podRes) health(u Usage, containers map[string]Usage) (cpu, mem render.Health) {
	cpu, mem = percentHealth(u.CPUMilli, r.cpuLim), percentHealth(u.MemoryBytes, r.memLim)
	for _, l := range r.limits {
		cu, ok := containers[l.name]
		if !ok {
			continue
		}
		cpu = worse(cpu, percentHealth(cu.CPUMilli, l.cpu))
		mem = worse(mem, percentHealth(cu.MemoryBytes, l.mem))
	}
	return cpu, mem
}

// typedMetricsObject converts an unstructured Pod or Node to its typed form.
func typedMetricsObject(obj runtime.Object) runtime.Object {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return obj
	}
	var typed runtime.Object
	switch u.GetKind() {
	case "Pod":
		typed = &corev1.Pod{}
	case "Node":
		typed = &corev1.Node{}
	default:
		return obj
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, typed); err != nil {
		return obj
	}
	return typed
}
