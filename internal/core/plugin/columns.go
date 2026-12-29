package plugin

import (
	"context"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/plugin/host"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// Plugin column cells (ARCHITECTURE.md §9.11 #3): List never waits for a
// plugin. A cell not computed yet is Pending; a background worker per
// (context, column) sends the queued objects in batches (columns/compute,
// at most Limits.MaxBatchObjects objects, 500 ms by default), caches the
// cells by (uid, resourceVersion) and wakes the list subscribers up,
// coalesced. A failed or timed-out batch shows "?" and is retried later.
const (
	// UnknownCellText is shown when a plugin could not compute a cell.
	UnknownCellText = "?"
	// cellRetry is the delay before recomputing cells that failed.
	cellRetry = 10 * time.Second
	// notifyDelay coalesces the list notifications of computed cells.
	notifyDelay = 200 * time.Millisecond
	// cellIdle drops the cells nobody looked at for this long.
	cellIdle = 10 * time.Minute
)

var (
	pendingCell = render.Cell{Pending: true}
	unknownCell = render.Cell{Text: UnknownCellText, Attr: render.AttrMuted}
)

type cellKey struct {
	context, column string
	uid             types.UID
}

type cellEntry struct {
	rv       string // resourceVersion the cell was computed for
	cell     render.Cell
	computed bool
	failed   bool
	expires  time.Time // MaxAgeSeconds; zero = never
	retry    time.Time // failed: recompute after
	queued   string    // resourceVersion queued or in flight ("" = none)
	used     time.Time
}

type batchKey struct {
	context, plugin, column, kind string
}

// cellCache holds the plugin column cells of every context.
type cellCache struct {
	m *Manager

	mu      sync.Mutex
	entries map[cellKey]*cellEntry
	queue   map[batchKey]map[types.UID]runtime.Object
	kinds   map[batchKey]resource.Kind
	running map[batchKey]bool
	notify  *coalescer
}

func newCellCache(m *Manager) *cellCache {
	c := &cellCache{
		m: m, entries: map[cellKey]*cellEntry{},
		queue: map[batchKey]map[types.UID]runtime.Object{}, running: map[batchKey]bool{},
		kinds: map[batchKey]resource.Kind{},
	}
	c.notify = newCoalescer(m, notifyDelay, func(key string) {
		ctxName, kindID := splitKey(key)
		if b := m.currentBackend(); b != nil {
			b.NotifyKind(ctxName, kindID)
		}
	})
	return c
}

// CellBatch looks up the plugin cells of one List call.
type CellBatch struct {
	c       *cellCache
	context string
	kind    resource.Kind
	cols    []ColumnInfo
	now     time.Time
	queued  map[int]bool
}

// ColumnCells starts the lookup of the plugin cells of a List call. cols
// are the plugin columns shown (from Columns).
func (m *Manager) ColumnCells(contextName string, k resource.Kind, cols []ColumnInfo) *CellBatch {
	return &CellBatch{c: m.columns, context: contextName, kind: k, cols: cols, now: time.Now()}
}

// Cells fills dst (len(cols)) with the cells of one object; cells not
// computed for this resourceVersion are queued. A cell whose object
// changed keeps its previous value until recomputed.
func (b *CellBatch) Cells(uid types.UID, rv string, obj runtime.Object, dst []render.Cell) {
	c := b.c
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, col := range b.cols {
		if uid == "" {
			dst[i] = unknownCell
			continue
		}
		key := cellKey{context: b.context, column: col.ID, uid: uid}
		e := c.entries[key]
		if e == nil {
			e = &cellEntry{}
			c.entries[key] = e
		}
		e.used = b.now
		fresh := e.computed && e.rv == rv && (e.expires.IsZero() || b.now.Before(e.expires))
		switch {
		case fresh:
			dst[i] = e.cell
			continue
		case e.failed && e.rv == rv:
			dst[i] = unknownCell
			if b.now.Before(e.retry) {
				continue
			}
		case e.computed:
			dst[i] = e.cell // stale while recomputing
		default:
			dst[i] = pendingCell
		}
		if e.queued == rv {
			continue
		}
		e.queued = rv
		bk := batchKey{context: b.context, plugin: col.Plugin, column: col.ID, kind: b.kind.ID()}
		q := c.queue[bk]
		if q == nil {
			q = map[types.UID]runtime.Object{}
			c.queue[bk] = q
			c.kinds[bk] = b.kind
		}
		q[uid] = obj
		if b.queued == nil {
			b.queued = map[int]bool{}
		}
		b.queued[i] = true
	}
}

// Flush starts the workers of the queued cells.
func (b *CellBatch) Flush() {
	if len(b.queued) == 0 {
		return
	}
	c := b.c
	c.mu.Lock()
	var start []batchKey
	for bk, q := range c.queue {
		if len(q) > 0 && !c.running[bk] {
			c.running[bk] = true
			start = append(start, bk)
		}
	}
	c.mu.Unlock()
	for _, bk := range start {
		if !c.m.goBackground(func(ctx context.Context) { c.work(ctx, bk) }) {
			c.mu.Lock()
			delete(c.running, bk)
			c.mu.Unlock()
		}
	}
}

// work computes the queued cells of one column until its queue is empty.
func (c *cellCache) work(ctx context.Context, bk batchKey) {
	limit := protocol.DefaultMaxBatchObjects
	if s := c.m.Shared(); s != nil && s.Limits().MaxBatchObjects > 0 {
		limit = s.Limits().MaxBatchObjects
	}
	for {
		c.mu.Lock()
		q := c.queue[bk]
		k := c.kinds[bk]
		if len(q) == 0 || ctx.Err() != nil {
			delete(c.queue, bk)
			delete(c.running, bk)
			delete(c.kinds, bk)
			c.mu.Unlock()
			return
		}
		batch := make(map[types.UID]runtime.Object, min(len(q), limit))
		for uid, o := range q {
			batch[uid] = o
			delete(q, uid)
			if len(batch) == limit {
				break
			}
		}
		c.mu.Unlock()
		c.compute(ctx, bk, k, batch)
	}
}

func (c *cellCache) compute(ctx context.Context, bk batchKey, kind resource.Kind, batch map[types.UID]runtime.Object) {
	var res protocol.ColumnsComputeResult
	err := func() error {
		in, err := c.m.instance(bk.plugin)
		if err != nil {
			return err
		}
		perms, fields := in.Permissions(), c.m.columnFields(bk.plugin, bk.column)
		objs := make([]protocol.Object, 0, len(batch))
		rvs := make(map[types.UID]string, len(batch))
		for uid, o := range batch {
			wo, err := host.WireObject(kind, o, perms, fields)
			if err != nil {
				continue
			}
			rvs[uid] = wo.ResourceVersion
			objs = append(objs, wo)
		}
		return in.Call(ctx, protocol.MethodColumnsCompute, bk.column, protocol.ColumnsComputeParams{
			Column: bk.column, Context: bk.context, Kind: bk.kind, Objects: objs,
		}, &res)
	}()
	now := time.Now()
	c.mu.Lock()
	for uid, o := range batch {
		key := cellKey{context: bk.context, column: bk.column, uid: uid}
		e := c.entries[key]
		if e == nil {
			continue // dropped meanwhile
		}
		rv := resourceVersion(o)
		if e.queued == rv {
			e.queued = ""
		}
		e.rv = rv
		if err != nil {
			e.failed, e.computed, e.retry = true, false, now.Add(cellRetry)
			continue
		}
		e.failed, e.computed = false, true
		e.cell = toCell(res.Values[string(uid)])
		e.expires = time.Time{}
		if res.MaxAgeSeconds > 0 {
			e.expires = now.Add(time.Duration(res.MaxAgeSeconds) * time.Second)
		}
	}
	c.sweepLocked(now)
	c.mu.Unlock()
	if err != nil && ctx.Err() == nil {
		c.m.log.Debug("plugin column failed", "plugin", bk.plugin, "column", bk.column, "err", err)
	}
	c.notify.add(joinKey(bk.context, bk.kind))
}

// columnFields is what the hook of a column reads of the objects.
func (m *Manager) columnFields(plugin, column string) []string {
	if mf := m.manifestOf(plugin); mf != nil {
		for i := range mf.Contributes.Columns {
			if c := &mf.Contributes.Columns[i]; c.ID == column {
				return c.Fields
			}
		}
	}
	return nil
}

// sweepLocked drops the cells not looked at recently.
func (c *cellCache) sweepLocked(now time.Time) {
	if len(c.entries) < 4096 {
		return
	}
	for k, e := range c.entries {
		if now.Sub(e.used) > cellIdle && e.queued == "" {
			delete(c.entries, k)
		}
	}
}

// dropPlugin forgets the cells of a plugin's columns.
func (c *cellCache) dropPlugin(plugin string) {
	cols := map[string]bool{}
	if mf := c.m.manifestOf(plugin); mf != nil {
		for _, col := range mf.Contributes.Columns {
			cols[col.ID] = true
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for bk := range c.queue {
		if bk.plugin == plugin {
			delete(c.queue, bk)
			delete(c.kinds, bk)
			cols[bk.column] = true
		}
	}
	for k := range c.entries {
		if cols[k.column] {
			delete(c.entries, k)
		}
	}
}

func resourceVersion(o runtime.Object) string {
	if m, ok := o.(interface{ GetResourceVersion() string }); ok {
		return m.GetResourceVersion()
	}
	return ""
}

func joinKey(a, b string) string { return a + "\x00" + b }

func splitKey(k string) (string, string) {
	for i := 0; i < len(k); i++ {
		if k[i] == 0 {
			return k[:i], k[i+1:]
		}
	}
	return k, ""
}

// coalescer calls fn once per key at most every delay.
type coalescer struct {
	m     *Manager
	delay time.Duration
	fn    func(key string)

	mu      sync.Mutex
	pending map[string]bool
	armed   bool
}

func newCoalescer(m *Manager, delay time.Duration, fn func(string)) *coalescer {
	return &coalescer{m: m, delay: delay, fn: fn, pending: map[string]bool{}}
}

func (c *coalescer) add(key string) {
	c.mu.Lock()
	c.pending[key] = true
	if c.armed {
		c.mu.Unlock()
		return
	}
	c.armed = true
	c.mu.Unlock()
	ok := c.m.goBackground(func(ctx context.Context) {
		t := time.NewTimer(c.delay)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
		}
		c.mu.Lock()
		keys := c.pending
		c.pending, c.armed = map[string]bool{}, false
		c.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		for k := range keys {
			c.fn(k)
		}
	})
	if !ok {
		c.mu.Lock()
		c.armed = false
		c.mu.Unlock()
	}
}
