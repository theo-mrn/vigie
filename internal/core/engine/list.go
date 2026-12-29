package engine

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/plugin"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// crdGVR is where CRD definitions live.
var crdGVR = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}

// rowKey identifies a row cache: one per kind and renderer generation.
type rowKey struct {
	kind string
	gen  uint64
}

// rowCache memoizes rendered rows by (UID, resourceVersion): re-listing
// 10 000 unchanged pods only costs map lookups (ARCHITECTURE.md §10).
// Rows are rendered with the clock at render time; age cells are recomputed
// by the table from Row.Created (ColumnAge), so they never go stale.
type rowCache struct {
	mu   sync.Mutex
	rows map[types.UID]*cachedRow
	// plugins names the plugin columns the rows were decorated with.
	plugins string
}

type cachedRow struct {
	rv  string
	row render.Row
	// pos is the place of the row in the last sorted list of every object
	// (-1: none), which is where the next one looks for it.
	pos int
	// decorated are the cells of row with the SEC cell inserted, built for
	// the SEC cell version secVer (see secDecorator).
	decorated []render.Cell
	secVer    uint64
	// full are the cells with the metrics cells inserted too (see
	// metricsDecorator), built for the SEC version fullSec and the metrics
	// version metVer of series; fullOK is false until built.
	full    []render.Cell
	fullSec uint64
	metVer  uint64
	fullOK  bool
	series  *series
	// plugged are the cells with those of plug inserted too (see
	// pluginDecorator), built from the plugBase cells; nil until built.
	plugged  []render.Cell
	plugBase []render.Cell
	plug     plugin.CellRef
}

func (st *state) rowCache(kindID string, gen uint64) *rowCache {
	st.rowsMu.Lock()
	defer st.rowsMu.Unlock()
	key := rowKey{kindID, gen}
	rc, ok := st.rows[key]
	if !ok {
		for k := range st.rows {
			if k.kind == kindID {
				delete(st.rows, k) // renderer changed: drop the stale rows
			}
		}
		rc = &rowCache{rows: map[types.UID]*cachedRow{}}
		st.rows[key] = rc
	}
	return rc
}

// render returns the rows of objs, in their order, from the cache when
// (UID, RV) is unchanged.
func (rc *rowCache) render(rr render.Renderer, objs []runtime.Object, now time.Time) []render.Row {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rows := make([]render.Row, 0, len(objs))
	for _, o := range objs {
		if m, err := meta.Accessor(o); err == nil {
			rows = append(rows, rc.rowLocked(rr, o, m, now).row)
		}
	}
	rc.pruneLocked(rows, len(rows))
	return rows
}

// rowLocked returns the cached row of an object, rendered again when the
// object changed.
func (rc *rowCache) rowLocked(rr render.Renderer, o runtime.Object, m metav1.Object, now time.Time) *cachedRow {
	uid, rv := m.GetUID(), m.GetResourceVersion()
	c := rc.rows[uid]
	switch {
	case c != nil && c.rv == rv:
		return c
	case c == nil:
		c = &cachedRow{pos: -1}
		if uid != "" {
			rc.rows[uid] = c
		}
	}
	c.rv, c.row = rv, safeRow(rr, o, m, now)
	c.decorated, c.fullOK, c.plugged = nil, false, nil
	return c
}

// pruneLocked forgets every row but rows once those of deleted objects are
// many, total being the number of objects there are.
func (rc *rowCache) pruneLocked(rows []render.Row, total int) {
	if len(rc.rows) <= 2*total+256 {
		return
	}
	keep := make(map[types.UID]*cachedRow, len(rows))
	for i := range rows {
		if c, ok := rc.rows[rows[i].UID]; ok {
			keep[rows[i].UID] = c
		}
	}
	rc.rows = keep
}

// decorators insert the cells that do not come from the renderer; nil ones
// insert nothing.
type decorators struct {
	sec     *secDecorator
	metrics *metricsDecorator
	plugins *pluginDecorator
}

// list returns the rows of objs sorted by namespace and name, with the cells
// of the decorators. The decorated cells are cached too, by SEC cell, metrics
// and plugin cell versions, so a warm list allocates no cell. total is the
// number of objects there are in the scope of the list, before its filter;
// all tells that objs are every object of the kind.
func (rc *rowCache) list(rr render.Renderer, objs []runtime.Object, now time.Time, dec decorators, total int, all bool) []render.Row {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if dec.sec != nil {
		dec.sec.lock()
		defer dec.sec.unlock()
	}
	if dec.metrics != nil {
		dec.metrics.lock()
		defer dec.metrics.unlock()
	}
	if dec.plugins != nil {
		if sig := dec.plugins.signature(); sig != rc.plugins {
			for _, c := range rc.rows {
				c.plugged, c.plug = nil, plugin.CellRef{}
			}
			rc.plugins = sig
		}
		dec.plugins.batch.Lock()
		defer dec.plugins.batch.Unlock()
	}
	// The cache gives the objects in no order. Rows go where they were in
	// the last list, the others in the places left: most often that is
	// sorted already.
	var rows, others []render.Row
	var placed []bool
	if all {
		rows, placed = make([]render.Row, len(objs)), make([]bool, len(objs))
	} else {
		others = make([]render.Row, 0, len(objs))
	}
	for _, o := range objs {
		m, err := meta.Accessor(o)
		if err != nil {
			continue
		}
		c := rc.rowLocked(rr, o, m, now)
		row := c.row
		row.Cells = c.cells(o, m, dec)
		if all && c.pos >= 0 && c.pos < len(rows) && !placed[c.pos] {
			rows[c.pos], placed[c.pos] = row, true
		} else {
			others = append(others, row)
		}
	}
	if !all {
		rows = others
	} else {
		n := 0
		for i := range rows {
			if !placed[i] {
				if len(others) == 0 {
					continue
				}
				rows[i], others = others[0], others[1:]
			}
			if n != i {
				rows[n] = rows[i]
			}
			n++
		}
		rows = rows[:n]
	}
	sorted := rowsSorted(rows)
	if !sorted {
		sortRows(rows)
	}
	if all && !sorted {
		for i := range rows {
			if c := rc.rows[rows[i].UID]; c != nil {
				c.pos = i
			}
		}
	}
	rc.pruneLocked(rows, total)
	return rows
}

// cells returns the cells of the row with those of the decorators, whose
// locks are held.
func (c *cachedRow) cells(o runtime.Object, m metav1.Object, dec decorators) []render.Cell {
	cells := c.row.Cells
	if d := dec.sec; d != nil {
		cell, ver := d.cellLocked(m.GetUID(), c.rv, o)
		if c.decorated == nil || c.secVer != ver {
			c.decorated, c.secVer, c.fullOK = d.decorate(cells, cell), ver, false
		}
		cells = c.decorated
	}
	if d := dec.metrics; d != nil {
		ver, ser := d.versionLocked(m.GetNamespace(), m.GetName(), c.series)
		if !c.fullOK || c.fullSec != c.secVer || c.metVer != ver {
			c.full, c.fullSec, c.metVer, c.fullOK = d.decorate(cells, o, ser, ver), c.secVer, ver, true
		}
		cells, c.series = c.full, ser
	}
	if d := dec.plugins; d != nil {
		changed := d.batch.Cells(m.GetUID(), c.rv, o, &c.plug)
		if changed || c.plugged == nil || !sameSlice(c.plugBase, cells) {
			c.plugged, c.plugBase = d.decorate(cells, c.plug.Cells), cells
		}
		cells = c.plugged
	}
	return cells
}

func sameSlice(a, b []render.Cell) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

// safeRow renders one object, turning a renderer panic into a placeholder
// row: one bad object must never take the UI down.
func safeRow(rr render.Renderer, o runtime.Object, m metav1.Object, now time.Time) (row render.Row) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("renderer panic", "kind", o.GetObjectKind().GroupVersionKind().String(),
				"namespace", m.GetNamespace(), "name", m.GetName(), "panic", r)
			row = render.Row{
				UID: m.GetUID(), Namespace: m.GetNamespace(), Name: m.GetName(),
				ResourceVersion: m.GetResourceVersion(), Created: m.GetCreationTimestamp().Time,
				Labels: m.GetLabels(), Health: render.HealthUnknown,
			}
			for range rr.Columns() {
				row.Cells = append(row.Cells, render.Cell{Text: "?", Attr: render.AttrMuted})
			}
			if len(row.Cells) > 0 {
				row.Cells[0] = render.Text(m.GetName())
			}
		}
	}()
	return rr.Row(o, now)
}

// filter is a compiled Query filter.
type filter struct {
	sel      labels.Selector
	owner    types.UID
	nodeName string
}

func newFilter(q *Query) (filter, error) {
	f := filter{owner: q.OwnerUID, nodeName: q.NodeName}
	if q.LabelSelector != "" {
		sel, err := labels.Parse(q.LabelSelector)
		if err != nil {
			return f, fmt.Errorf("invalid label selector %q: %w", q.LabelSelector, err)
		}
		if !sel.Empty() {
			f.sel = sel
		}
	}
	return f, nil
}

func (f *filter) empty() bool { return f.sel == nil && f.owner == "" && f.nodeName == "" }

func (f *filter) match(o runtime.Object) bool {
	m, err := meta.Accessor(o)
	if err != nil {
		return false
	}
	if f.sel != nil && !f.sel.Matches(labels.Set(m.GetLabels())) {
		return false
	}
	if f.owner != "" && !slices.ContainsFunc(m.GetOwnerReferences(), func(r metav1.OwnerReference) bool { return r.UID == f.owner }) {
		return false
	}
	if f.nodeName != "" {
		if node, ok := nodeNameOf(o); ok && node != f.nodeName {
			return false
		}
	}
	return true
}

// nodeNameOf returns spec.nodeName for pods; ok is false for other objects.
func nodeNameOf(o runtime.Object) (string, bool) {
	switch p := o.(type) {
	case *corev1.Pod:
		return p.Spec.NodeName, true
	case *unstructured.Unstructured:
		if p.GetKind() != "Pod" {
			return "", false
		}
		n, _, _ := unstructured.NestedString(p.Object, "spec", "nodeName")
		return n, true
	default:
		return "", false
	}
}

func rowBefore(a, b *render.Row) bool {
	if a.Namespace != b.Namespace {
		return a.Namespace < b.Namespace
	}
	return a.Name < b.Name
}

func sortRows(rows []render.Row) {
	sort.Slice(rows, func(i, j int) bool { return rowBefore(&rows[i], &rows[j]) })
}

func rowsSorted(rows []render.Row) bool {
	for i := 1; i < len(rows); i++ {
		if rowBefore(&rows[i], &rows[i-1]) {
			return false
		}
	}
	return true
}

// List returns the rendered rows matching a query, from cache. The first
// call for a kind starts its informer.
func (e *engine) List(q Query) Snapshot {
	st, id := e.current()
	snap := Snapshot{SessionID: id, Kind: q.Kind, Namespace: q.Namespace}
	if st == nil {
		snap.Err = ErrNoSession
		return snap
	}
	if q.Kind.GVR.Resource == "" || q.Kind.ID() == resource.Containers.ID() {
		snap.Err = fmt.Errorf("cannot list kind %q", q.Kind.ID())
		return snap
	}
	k := st.kind(q.Kind)
	snap.Kind = k
	rr, gen := e.renderer(st, k)
	snap.Columns = rr.Columns()
	f, err := newFilter(&q)
	if err != nil {
		snap.Err = err
		return snap
	}
	objs, cst := st.sess.Cache().ListWithStatus(k, q.Namespace)
	snap.Synced, snap.Forbidden, snap.Err = cst.Synced, cst.Forbidden, cst.Err
	total := len(objs)
	if !f.empty() {
		kept := objs[:0]
		for _, o := range objs {
			if f.match(o) {
				kept = append(kept, o)
			}
		}
		objs = kept
	}
	dec := e.sec(st).decorator(k, snap.Columns)
	if dec != nil {
		snap.Columns = dec.columns(snap.Columns)
	}
	var mdec *metricsDecorator
	if isMetricsKind(k.ID()) {
		if mdec = e.metrics(st).decorator(k, q.Namespace, snap.Columns); mdec != nil {
			snap.Columns = mdec.columns(snap.Columns)
		}
	}
	pdec := e.pluginDecorator(st, k, snap.Columns)
	if pdec != nil {
		snap.Columns = pdec.columns(snap.Columns)
	}
	snap.Rows = st.rowCache(k.ID(), gen).list(rr, objs, e.now(),
		decorators{sec: dec, metrics: mdec, plugins: pdec}, total, q.Namespace == "" && f.empty())
	if dec != nil {
		dec.flush()
	}
	if pdec != nil {
		pdec.batch.Flush()
	}
	e.maybeRefreshAccess(st, q.Namespace)
	return snap
}

// Subscribe notifies (coalesced, never blocking the informers) when List(q)
// may have changed. The channel is closed when unsubscribed, when the
// session is closed, or when the engine is closed.
func (e *engine) Subscribe(q Query) (<-chan Change, func()) {
	out := make(chan Change, 1)
	st, id := e.current()
	if st == nil || q.Kind.GVR.Resource == "" {
		close(out)
		return out, func() {}
	}
	k := st.kind(q.Kind)
	e.renderer(st, k) // start fetching CRD printer columns early
	cacheIn, cacheUnsub := st.sess.Cache().Subscribe(k, q.Namespace)
	// A pod or node list subscription keeps the metrics poller alive.
	metricsRelease := e.metrics(st).subscribe(k.ID(), q.Namespace)
	in := cacheIn
	unsub := func() {
		cacheUnsub()
		metricsRelease()
	}
	stop := make(chan struct{})
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			close(stop)
			unsub()
		})
	}
	e.mu.RLock()
	closed := e.closed
	if !closed {
		e.wg.Add(1)
	}
	e.mu.RUnlock()
	if closed {
		unsub()
		close(out)
		return out, func() {}
	}
	go func() {
		defer e.wg.Done()
		defer close(out)
		defer unsub()
		for {
			select {
			case _, ok := <-in:
				if !ok {
					return
				}
				select {
				case out <- Change{SessionID: id}:
				default: // already pending: coalesced
				}
			case <-stop:
				return
			case <-e.ctx.Done():
				return
			}
		}
	}()
	return out, cancel
}

// renderer returns the renderer of a kind and its generation. CRD kinds get
// a renderer built from their additionalPrinterColumns, fetched once in the
// background; until then the registry's fallback is used.
func (e *engine) renderer(st *state, k resource.Kind) (render.Renderer, uint64) {
	if !k.CRD || e.renderers.HasDedicated(k.ID()) {
		return e.renderers.For(k), 0
	}
	id := k.ID()
	st.crdMu.Lock()
	defer st.crdMu.Unlock()
	if rr, ok := st.crd[id]; ok {
		return rr, st.crdGen[id]
	}
	if !st.crdPending[id] && e.now().After(st.crdRetry[id]) && st.sess.Dynamic() != nil {
		st.crdPending[id] = true
		e.goBackground(func(ctx context.Context) { e.fetchCRD(ctx, st, k) })
	}
	return e.renderers.For(k), 0
}

func (e *engine) fetchCRD(ctx context.Context, st *state, k resource.Kind) {
	id := k.ID()
	ctx, cancel := context.WithTimeout(ctx, crdFetchTimeout)
	defer cancel()
	crd, err := st.sess.Dynamic().Resource(crdGVR).Get(ctx, k.GVR.Resource+"."+k.GVR.Group, metav1.GetOptions{})
	var cols []render.PrinterColumn
	switch {
	case err == nil:
		cols = PrinterColumns(crd, k.GVR.Version)
	case apierrors.IsNotFound(err) || apierrors.IsForbidden(err):
		// Aggregated API (no CRD) or no right to read CRDs: NAME and AGE.
		slog.Debug("no CRD printer columns", "kind", id, "err", err)
	default:
		slog.Debug("fetch CRD failed, will retry", "kind", id, "err", err)
		st.crdMu.Lock()
		st.crdPending[id] = false
		st.crdRetry[id] = e.now().Add(crdRetryAfter)
		st.crdMu.Unlock()
		return
	}
	rr := render.NewCRDRenderer(cols)
	e.renderers.Register(id, rr)
	st.crdMu.Lock()
	st.crd[id] = rr
	st.crdGen[id]++
	st.crdPending[id] = false
	st.crdMu.Unlock()
	st.sess.Cache().Notify(k)
}

// PrinterColumns extracts the additionalPrinterColumns of one version of a
// CustomResourceDefinition (apiextensions.k8s.io/v1, unstructured).
func PrinterColumns(crd *unstructured.Unstructured, version string) []render.PrinterColumn {
	versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
	for _, v := range versions {
		vm, ok := v.(map[string]any)
		if !ok {
			continue
		}
		if name, _ := vm["name"].(string); name != version {
			continue
		}
		raw, _ := vm["additionalPrinterColumns"].([]any)
		cols := make([]render.PrinterColumn, 0, len(raw))
		for _, c := range raw {
			cm, ok := c.(map[string]any)
			if !ok {
				continue
			}
			pc := render.PrinterColumn{
				Name: str(cm["name"]), Type: str(cm["type"]), Format: str(cm["format"]),
				Description: str(cm["description"]), JSONPath: str(cm["jsonPath"]),
			}
			switch p := cm["priority"].(type) {
			case int64:
				pc.Priority = int32(min(max(p, 0), 1<<30))
			case float64:
				pc.Priority = int32(min(max(p, 0), 1<<30))
			}
			if pc.Name != "" && pc.JSONPath != "" {
				cols = append(cols, pc)
			}
		}
		return cols
	}
	return nil
}

func str(v any) string {
	s, _ := v.(string)
	return s
}
