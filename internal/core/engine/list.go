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
	rows map[types.UID]cachedRow
}

type cachedRow struct {
	rv  string
	row render.Row
	// decorated are the cells of row with the SEC cell inserted, built for
	// the SEC cell version secVer (see secDecorator).
	decorated []render.Cell
	secVer    uint64
	// full are the cells with the metrics cells inserted too (see
	// metricsDecorator), built for the SEC version fullSec and the metrics
	// version metVer; fullOK is false until built.
	full    []render.Cell
	fullSec uint64
	metVer  uint64
	fullOK  bool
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
		rc = &rowCache{rows: map[types.UID]cachedRow{}}
		st.rows[key] = rc
	}
	return rc
}

// render returns the rows of objs, from the cache when (UID, RV) is unchanged.
func (rc *rowCache) render(rr render.Renderer, objs []runtime.Object, now time.Time) []render.Row {
	return rc.renderDecorated(rr, objs, now, nil, nil)
}

// renderDecorated is render with, for a non-nil dec, the SEC cell inserted
// and, for a non-nil mdec, the metrics cells. The decorated cells are cached
// too, by SEC cell and metrics versions, so a warm list allocates no cell.
func (rc *rowCache) renderDecorated(rr render.Renderer, objs []runtime.Object, now time.Time, dec *secDecorator, mdec *metricsDecorator) []render.Row {
	rows := make([]render.Row, 0, len(objs))
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if dec != nil {
		dec.lock()
		defer dec.unlock()
	}
	if mdec != nil {
		mdec.lock()
		defer mdec.unlock()
	}
	for _, o := range objs {
		m, err := meta.Accessor(o)
		if err != nil {
			continue
		}
		uid, rv := m.GetUID(), m.GetResourceVersion()
		c, hit := rc.rows[uid]
		hit = hit && uid != "" && c.rv == rv
		dirty := false
		if !hit {
			c = cachedRow{rv: rv, row: safeRow(rr, o, m, now)}
			dirty = true
		}
		row := c.row
		if dec != nil {
			cell, ver := dec.cellLocked(uid, rv, o)
			if c.decorated == nil || c.secVer != ver {
				c.decorated, c.secVer = dec.decorate(c.row.Cells, cell), ver
				dirty = true
			}
			row.Cells = c.decorated
		}
		if mdec != nil {
			ver, ser := mdec.versionLocked(m.GetNamespace(), m.GetName())
			if !c.fullOK || dirty || c.fullSec != c.secVer || c.metVer != ver {
				c.full, c.fullSec, c.metVer, c.fullOK = mdec.decorate(row.Cells, o, ser, ver), c.secVer, ver, true
				dirty = true
			}
			row.Cells = c.full
		}
		if dirty && uid != "" {
			rc.rows[uid] = c
		}
		rows = append(rows, row)
	}
	if len(rc.rows) > 2*len(rows)+256 {
		keep := make(map[types.UID]cachedRow, len(rows))
		for i := range rows {
			if c, ok := rc.rows[rows[i].UID]; ok {
				keep[rows[i].UID] = c
			}
		}
		rc.rows = keep
	}
	return rows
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

func sortRows(rows []render.Row) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Namespace != rows[j].Namespace {
			return rows[i].Namespace < rows[j].Namespace
		}
		return rows[i].Name < rows[j].Name
	})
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
	snap.Rows = st.rowCache(k.ID(), gen).renderDecorated(rr, objs, e.now(), dec, mdec)
	if dec != nil {
		dec.flush()
	}
	if pdec != nil {
		pdec.apply(snap.Rows, objs)
	}
	sortRows(snap.Rows)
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
	if q.LabelSelector == "" && q.OwnerUID == "" && q.NodeName == "" {
		e.notePluginNamespace(q.Namespace)
	}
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
