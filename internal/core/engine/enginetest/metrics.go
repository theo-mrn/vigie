package enginetest

import (
	"fmt"
	"hash/fnv"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Metrics column IDs, as the engine adds them to the pod and node lists:
// CPU and MEM always, the percentages of requests and limits in wide mode.
const (
	MetricsCPUColumnID    = "metrics.cpu"
	MetricsMemColumnID    = "metrics.mem"
	MetricsCPUReqColumnID = "metrics.cpu.request"
	MetricsCPULimColumnID = "metrics.cpu.limit"
	MetricsMemReqColumnID = "metrics.mem.request"
	MetricsMemLimColumnID = "metrics.mem.limit"
)

const (
	// MetricsSamples is the length of the seeded metrics history.
	MetricsSamples = 60
	// MetricsStep is the interval between two seeded samples.
	MetricsStep = 15 * time.Second

	mi = 1 << 20
	gi = 1 << 30
)

func metricsColumns() (mainCols, wideCols []render.Column) {
	mainCols = []render.Column{
		right(col(MetricsCPUColumnID, "CPU", 5, 0)),
		right(col(MetricsMemColumnID, "MEM", 6, 0)),
	}
	wideCols = []render.Column{
		wide(right(col(MetricsCPUReqColumnID, "%CPU/R", 6, 0))),
		wide(right(col(MetricsCPULimColumnID, "%CPU/L", 6, 0))),
		wide(right(col(MetricsMemReqColumnID, "%MEM/R", 6, 0))),
		wide(right(col(MetricsMemLimColumnID, "%MEM/L", 6, 0))),
	}
	return mainCols, wideCols
}

// usageShape describes how one object uses CPU and memory over time, so the
// history has a recognizable shape (waves, a slow leak, crash spikes).
type usageShape struct {
	cpuBase, cpuAmp float64 // millicores
	memBase, memAmp float64 // bytes
	memTrend        float64 // bytes per sample
	period          float64 // samples per CPU wave
	phase           float64
	crash           bool // drops to zero every few samples (CrashLoopBackOff)
	seed            uint32
}

func (u usageShape) sample(i int) (cpu, mem int64) {
	noise := func(k int) float64 { // deterministic, in [-1, 1]
		h := fnv.New32a()
		_, _ = fmt.Fprintf(h, "%d/%d/%d", u.seed, i, k)
		return float64(h.Sum32()%2001)/1000 - 1
	}
	x := 2 * math.Pi * float64(i) / u.period
	c := u.cpuBase + u.cpuAmp*math.Sin(x+u.phase) + 0.25*u.cpuAmp*noise(1)
	m := u.memBase + u.memAmp*math.Sin(x/2+u.phase) + u.memTrend*float64(i) + 0.05*u.memAmp*noise(2)
	if u.crash && i%12 >= 10 {
		c, m = 0, u.memBase*0.2
	}
	return int64(max(1, c)), int64(max(mi, m))
}

func hash32(s string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return h.Sum32()
}

// podShape picks the usage of a pod of the seed. payments' first worker
// pod leaks memory up to 95% of its limit; prometheus runs warm.
func podShape(name, app, status string, firstOfApp bool) usageShape {
	h := hash32(name)
	u := usageShape{
		cpuBase: float64(20 + h%120), cpuAmp: float64(8 + h%40),
		memBase: float64(48+h%64) * mi, memAmp: float64(4+h%12) * mi,
		period: float64(14 + h%16), phase: float64(h%628) / 100, seed: h,
	}
	switch {
	case app == "worker" && firstOfApp:
		u.memBase, u.memAmp, u.memTrend = 196*mi, 2*mi, 0.86*mi
		u.cpuBase, u.cpuAmp = 160, 60
	case app == "api":
		u.cpuBase, u.cpuAmp = 190, 130
		u.memBase, u.memAmp = 190*mi, 18*mi
	case app == "prometheus":
		u.memBase, u.memAmp = 216*mi, 6*mi
		u.cpuBase, u.cpuAmp = 240, 90
	case app == "coredns":
		u.cpuBase, u.cpuAmp, u.memBase = 4, 2, 18*mi
	}
	if status == "CrashLoopBackOff" {
		u.crash = true
	}
	return u
}

// hasMetrics reports whether metrics-server reports a pod: its containers
// must be running.
func hasMetrics(status string) bool {
	switch status {
	case "Running", "Terminating", "CrashLoopBackOff":
		return true
	}
	return false
}

func buildMetrics(ref resource.Ref, u usageShape, now time.Time) engine.Metrics {
	m := engine.Metrics{Ref: ref, History: make([]engine.Usage, MetricsSamples)}
	for i := range m.History {
		cpu, mem := u.sample(i)
		m.History[i] = engine.Usage{Time: now.Add(-time.Duration(MetricsSamples-1-i) * MetricsStep), CPUMilli: cpu, MemoryBytes: mem}
	}
	m.Current = m.History[len(m.History)-1]
	return m
}

// splitContainers shares a pod's usage between its containers: the first
// one does most of the work.
func splitContainers(cur engine.Usage, names []string) map[string]engine.Usage {
	out := make(map[string]engine.Usage, len(names))
	for i, n := range names {
		share := 0.7
		if len(names) == 1 {
			share = 1
		} else if i > 0 {
			share = 0.3 / float64(len(names)-1)
		}
		out[n] = engine.Usage{Time: cur.Time, CPUMilli: int64(float64(cur.CPUMilli) * share), MemoryBytes: int64(float64(cur.MemoryBytes) * share)}
	}
	return out
}

// FormatCPU formats millicores like kubectl top ("212m").
func FormatCPU(milli int64) string { return fmt.Sprintf("%dm", milli) }

// FormatMemory formats bytes like kubectl top ("243Mi"), switching to Gi
// with one decimal from 10Gi.
func FormatMemory(b int64) string {
	if b >= 10*gi {
		return fmt.Sprintf("%.1fGi", float64(b)/gi)
	}
	return fmt.Sprintf("%dMi", b/mi)
}

// percentCell is a %CPU/L-like cell; of limits get a health like the
// engine: warn from 80%, bad from 95%.
func percentCell(v, of int64, limit bool) render.Cell {
	if of <= 0 {
		return render.Cell{Text: "n/a", Attr: render.AttrMuted}
	}
	p := v * 100 / of
	c := render.Cell{Text: fmt.Sprintf("%d%%", p)}
	if limit {
		switch {
		case p >= 95:
			c.Health = render.HealthBad
		case p >= 80:
			c.Health = render.HealthWarn
		}
	}
	return c
}

// metricCells returns the CPU, MEM and percentage cells of a sample.
func metricCells(m engine.Metrics, ok bool) (mainCells, wideCells []render.Cell) {
	if !ok {
		na := render.Cell{Text: "-", Attr: render.AttrMuted}
		return []render.Cell{na, na}, []render.Cell{na, na, na, na}
	}
	c := m.Current
	mainCells = []render.Cell{{Text: FormatCPU(c.CPUMilli)}, {Text: FormatMemory(c.MemoryBytes)}}
	wideCells = []render.Cell{
		percentCell(c.CPUMilli, m.CPURequestMilli, false), percentCell(c.CPUMilli, m.CPULimitMilli, true),
		percentCell(c.MemoryBytes, m.MemRequestBytes, false), percentCell(c.MemoryBytes, m.MemLimitBytes, true),
	}
	// Memory close to the limit shows in the MEM column too.
	if lim := wideCells[3].Health; lim != render.HealthUnknown {
		mainCells[1].Health = lim
	}
	return mainCells, wideCells
}

// insertMetrics adds the metrics columns to a list like the engine: right
// after SEC (else before the first Wide column, else before AGE), CPU and
// MEM first then the wide percentages. cells returns the cells of each
// object, in column order.
func insertMetrics(l *List, cols []render.Column, cells func(o *Object) []render.Cell) {
	at := slices.IndexFunc(l.Columns, func(c render.Column) bool { return c.ID == SecurityColumnID }) + 1
	if at == 0 {
		at = slices.IndexFunc(l.Columns, func(c render.Column) bool { return c.Wide })
	}
	if at < 0 {
		at = slices.IndexFunc(l.Columns, func(c render.Column) bool { return c.Type == render.ColumnAge })
	}
	if at < 0 {
		at = len(l.Columns)
	}
	l.Columns = slices.Insert(l.Columns, at, cols...)
	for _, o := range l.Objects {
		o.Row.Cells = slices.Insert(o.Row.Cells, at, cells(o)...)
	}
}

// metrics seeds the usage of running pods and of nodes, and the metrics
// columns of their lists.
func (s *seeder) metrics() {
	ds := s.ds
	ds.Metrics = map[string]engine.Metrics{}
	ds.shapes = map[string]usageShape{}
	if l := ds.Lists[resource.Pods.ID()]; l != nil {
		seen := map[string]bool{}
		for _, o := range l.Objects {
			status := o.Row.Cells[2].Text
			app := o.Row.Labels["app"]
			first := !seen[o.Row.Namespace+"/"+app]
			seen[o.Row.Namespace+"/"+app] = true
			if !hasMetrics(status) {
				continue
			}
			ref := resource.Ref{Kind: resource.Pods.ID(), Namespace: o.Row.Namespace, Name: o.Row.Name, UID: o.Row.UID}
			u := podShape(o.Row.Name, app, status, first)
			m := buildMetrics(ref, u, s.now)
			var names []string
			for _, c := range o.Containers {
				if len(c.Cells) > 1 && c.Cells[1].Text == "init" {
					continue
				}
				names = append(names, c.Name)
			}
			n := int64(max(1, len(names)))
			m.CPURequestMilli, m.CPULimitMilli = 100*n, 500*n
			m.MemRequestBytes, m.MemLimitBytes = 128*mi*n, 256*mi*n
			m.Containers = splitContainers(m.Current, names)
			key := RefKey(ref.Kind, ref.Namespace, ref.Name)
			ds.Metrics[key], ds.shapes[key] = m, u
		}
		mainCols, wideCols := metricsColumns()
		insertMetrics(l, slices.Concat(mainCols, wideCols), func(o *Object) []render.Cell {
			m, ok := ds.Metrics[RefKey(resource.Pods.ID(), o.Row.Namespace, o.Row.Name)]
			mc, wc := metricCells(m, ok)
			return slices.Concat(mc, wc)
		})
	}
	if l := ds.Lists[resource.Nodes.ID()]; l != nil {
		for i, o := range l.Objects {
			ref := resource.Ref{Kind: resource.Nodes.ID(), Name: o.Row.Name, UID: o.Row.UID}
			h := hash32(o.Row.Name)
			u := usageShape{
				cpuBase: float64(900 + 2100*i), cpuAmp: float64(250 + h%300),
				memBase: float64(2+5*i) * gi, memAmp: 0.4 * gi, memTrend: 0.004 * gi,
				period: float64(20 + h%10), phase: float64(h%628) / 100, seed: h,
			}
			m := buildMetrics(ref, u, s.now)
			m.CPULimitMilli, m.MemLimitBytes = 8000, 16*gi // allocatable
			key := RefKey(ref.Kind, "", ref.Name)
			ds.Metrics[key], ds.shapes[key] = m, u
		}
		// Nodes: the percentages are of allocatable, under the limit IDs.
		mainCols, wideCols := metricsColumns()
		wideCols = []render.Column{wideCols[1], wideCols[3]}
		wideCols[0].Title, wideCols[1].Title = "%CPU", "%MEM"
		insertMetrics(l, slices.Concat(mainCols, wideCols), func(o *Object) []render.Cell {
			m, ok := ds.Metrics[RefKey(resource.Nodes.ID(), "", o.Row.Name)]
			mc, wc := metricCells(m, ok)
			return []render.Cell{mc[0], mc[1], wc[1], wc[3]}
		})
	}
}

// advanceMetricsLocked appends one sample to every history (demo churn)
// and refreshes the metrics cells.
func (f *Fake) advanceMetricsLocked(ds *Dataset) {
	if len(ds.Metrics) == 0 {
		return
	}
	for key, m := range ds.Metrics {
		u := ds.shapes[key]
		u.memTrend = 0 // the leak stays just under the limit
		next := len(m.History) + int(f.now.Unix()/int64(MetricsStep.Seconds()))%7
		cpu, mem := u.sample(next)
		if last := m.History[len(m.History)-1]; strings.HasPrefix(m.Ref.Name, "worker-") && mem < last.MemoryBytes {
			mem = last.MemoryBytes
		}
		s := engine.Usage{Time: m.Current.Time.Add(MetricsStep), CPUMilli: cpu, MemoryBytes: mem}
		h := append(slices.Clone(m.History[1:]), s)
		m.History, m.Current = h, s
		if len(m.Containers) > 0 {
			m.Containers = splitContainers(s, slices.Sorted(maps.Keys(m.Containers)))
		}
		ds.Metrics[key] = m
		mc, wc := metricCells(m, true)
		ids := []string{MetricsCPUColumnID, MetricsMemColumnID, MetricsCPUReqColumnID, MetricsCPULimColumnID, MetricsMemReqColumnID, MetricsMemLimColumnID}
		cells := slices.Concat(mc, wc)
		if o := f.findLocked(m.Ref); o != nil {
			for i, id := range ids {
				if m.Ref.Kind == resource.Nodes.ID() && (id == MetricsCPUReqColumnID || id == MetricsMemReqColumnID) {
					continue
				}
				f.setCellLocked(m.Ref.Kind, o.Row.UID, id, cells[i])
			}
		}
	}
	f.notifyLocked(resource.Nodes.ID())
}

// Metrics implements engine.Engine: the seeded usage of a pod or node.
func (f *Fake) Metrics(ref resource.Ref) (engine.Metrics, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.metricsReads++
	ds := f.dataLocked()
	if ds == nil || ds.MetricsUnavailable {
		return engine.Metrics{}, false
	}
	m, ok := ds.Metrics[RefKey(ref.Kind, ref.Namespace, ref.Name)]
	if !ok {
		return engine.Metrics{}, false
	}
	m.History = slices.Clone(m.History)
	m.Containers = maps.Clone(m.Containers)
	return m, true
}

// MetricsReads counts the calls to Metrics (tests check the UI only polls
// what it shows).
func (f *Fake) MetricsReads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.metricsReads
}

// SetMetricsAvailable simulates metrics-server being installed or not in
// the active context.
func (f *Fake) SetMetricsAvailable(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ds := f.dataLocked(); ds != nil {
		ds.MetricsUnavailable = !v
	}
}

// SetMetrics replaces the metrics of one object of the active context.
func (f *Fake) SetMetrics(ref resource.Ref, m engine.Metrics) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ds := f.dataLocked(); ds != nil {
		if ds.Metrics == nil {
			ds.Metrics = map[string]engine.Metrics{}
		}
		ds.Metrics[RefKey(ref.Kind, ref.Namespace, ref.Name)] = m
	}
}
