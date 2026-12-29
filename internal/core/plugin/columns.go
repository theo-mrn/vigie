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
// coalesced. After a failed or timed-out batch a cell keeps its last value; one
// that never had any stays Pending for a few quick retries, then shows "?".
// Retries are scheduled: a quiet list would never ask again by itself.
const (
	// UnknownCellText is shown when a plugin could not compute a cell.
	UnknownCellText = "?"
	// cellRetry is the delay before recomputing cells that failed.
	cellRetry = 10 * time.Second
	// A cell without a value is first retried sooner: the plugin is often
	// still reading the cluster.
	cellQuickRetry = time.Second
	cellQuickTries = 10
	// notifyDelay coalesces the list notifications of computed cells.
	notifyDelay = 200 * time.Millisecond
	// cellIdle drops the cells nobody looked at for this long.
	cellIdle = 10 * time.Minute
)

var (
	pendingCell = render.Cell{Pending: true}
	unknownCell = render.Cell{Text: UnknownCellText, Attr: render.AttrMuted}
)

// colKey names the cells of one column in one context.
type colKey struct{ context, column string }

type cellEntry struct {
	rv       string // resourceVersion the cell was computed for
	cell     render.Cell
	ver      uint64 // of cell: changes with it (>= verFirstCell)
	computed bool
	failed   bool
	tries    int       // failures in a row
	expires  time.Time // MaxAgeSeconds; zero = never
	retry    time.Time // failed: recompute after
	queued   string    // resourceVersion queued or in flight ("" = none)
	used     time.Time
	gone     bool // left the cache: a CellRef must not use it anymore
}

// What a cell shows: one of these, or the version of its entry.
const (
	verPending uint64 = iota + 1 // 0: nothing shown yet
	verUnknown
	verFirstCell
)

type batchKey struct {
	context, plugin, column, kind string
}

// cellCache holds the plugin column cells of every context.
type cellCache struct {
	m *Manager

	mu sync.Mutex
	// entries are by column, then object: a List call looks a column up
	// once, then each of its rows by UID.
	entries map[colKey]map[types.UID]*cellEntry
	count   int       // of entries
	nextVer uint64    // of the next cell that changes
	swept   time.Time // last sweep
	queue   map[batchKey]map[types.UID]runtime.Object
	kinds   map[batchKey]resource.Kind
	running map[batchKey]bool
	notify  *coalescer
}

func newCellCache(m *Manager) *cellCache {
	c := &cellCache{
		m: m, nextVer: verFirstCell, entries: map[colKey]map[types.UID]*cellEntry{},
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
	entries []map[types.UID]*cellEntry // of each column
	now     time.Time
	queued  map[int]bool
}

// ColumnCells starts the lookup of the plugin cells of a List call. cols
// are the plugin columns shown (from Columns).
func (m *Manager) ColumnCells(contextName string, k resource.Kind, cols []ColumnInfo) *CellBatch {
	return &CellBatch{c: m.columns, context: contextName, kind: k, cols: cols, now: time.Now(), entries: make([]map[types.UID]*cellEntry, len(cols))}
}

// columnLocked returns the cells of a column, created if need be.
func (c *cellCache) columnLocked(k colKey) map[types.UID]*cellEntry {
	m := c.entries[k]
	if m == nil {
		m = map[types.UID]*cellEntry{}
		c.entries[k] = m
	}
	return m
}

// CellRef holds the plugin cells of one object between List calls, for the
// same columns: they are then neither looked up nor compared again. The zero
// value is ready to use.
type CellRef struct {
	// Cells are the cells to show, one per column.
	Cells   []render.Cell
	shown   []uint64
	entries []*cellEntry
}

// Lock is held around the calls of Cells. The columns are looked up here: an
// entry added to one that left the cache would never be computed, and the
// CellRef would keep it.
func (b *CellBatch) Lock() {
	b.c.mu.Lock()
	for i := range b.cols {
		b.entries[i] = b.c.columnLocked(colKey{context: b.context, column: b.cols[i].ID})
	}
}

// Unlock ends the calls of Cells.
func (b *CellBatch) Unlock() { b.c.mu.Unlock() }

// Cells updates ref with the cells of one object and reports whether they
// changed; cells not computed for this resourceVersion are queued. A cell
// whose object changed keeps its previous value until recomputed.
func (b *CellBatch) Cells(uid types.UID, rv string, obj runtime.Object, ref *CellRef) (changed bool) {
	c := b.c
	if ref.Cells == nil {
		ref.Cells, ref.shown, ref.entries = make([]render.Cell, len(b.cols)), make([]uint64, len(b.cols)), make([]*cellEntry, len(b.cols))
	}
	show := func(i int, cell *render.Cell, ver uint64) {
		if ref.shown[i] != ver {
			ref.Cells[i], ref.shown[i], changed = *cell, ver, true
		}
	}
	for i := range b.cols {
		if uid == "" {
			show(i, &unknownCell, verUnknown)
			continue
		}
		e := ref.entries[i]
		if e == nil || e.gone {
			if e = b.entries[i][uid]; e == nil {
				e = &cellEntry{}
				b.entries[i][uid] = e
				c.count++
			}
			ref.entries[i] = e
		}
		e.used = b.now
		fresh := e.computed && e.rv == rv && (e.expires.IsZero() || b.now.Before(e.expires))
		switch {
		case fresh:
			show(i, &e.cell, e.ver)
			continue
		case e.ver != 0:
			show(i, &e.cell, e.ver) // stale while recomputing, or failing
		case e.tries >= cellQuickTries:
			show(i, &unknownCell, verUnknown)
		default:
			show(i, &pendingCell, verPending)
		}
		if e.failed && e.rv == rv && b.now.Before(e.retry) {
			continue
		}
		if e.queued == rv {
			continue
		}
		e.queued = rv
		col := &b.cols[i]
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
	return changed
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
	retryIn := time.Duration(0)
	c.mu.Lock()
	col := c.entries[colKey{context: bk.context, column: bk.column}]
	for uid, o := range batch {
		e := col[uid]
		if e == nil {
			continue // dropped meanwhile
		}
		rv := resourceVersion(o)
		if e.queued == rv {
			e.queued = ""
		}
		e.rv = rv
		if err != nil {
			e.tries++
			wait := cellRetry
			if e.ver == 0 && e.tries < cellQuickTries {
				wait = cellQuickRetry
			}
			e.failed, e.computed, e.retry = true, false, now.Add(wait)
			retryIn = max(retryIn, wait)
			continue
		}
		e.failed, e.computed, e.tries = false, true, 0
		if cell := toCell(res.Values[string(uid)]); e.ver == 0 || !sameCell(&e.cell, &cell) {
			e.cell, e.ver = cell, c.nextVer
			c.nextVer++
		}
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
	if retryIn > 0 {
		c.retryLater(ctx, bk, retryIn)
	}
}

// retryLater has the list drawn again once its failed cells may be retried:
// if it is still shown, that queues them.
func (c *cellCache) retryLater(ctx context.Context, bk batchKey, wait time.Duration) {
	c.m.goBackground(func(context.Context) {
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case <-t.C:
			c.notify.add(joinKey(bk.context, bk.kind))
		case <-ctx.Done():
		}
	})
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

// sweepLocked drops the cells not looked at recently, at most once a
// minute: it reads every cell.
func (c *cellCache) sweepLocked(now time.Time) {
	if c.count < 4096 || now.Sub(c.swept) < time.Minute {
		return
	}
	c.swept = now
	for k, col := range c.entries {
		for uid, e := range col {
			if now.Sub(e.used) > cellIdle && e.queued == "" {
				e.gone = true
				delete(col, uid)
				c.count--
			}
		}
		if len(col) == 0 {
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
	for k, col := range c.entries {
		if cols[k.column] {
			for _, e := range col {
				e.gone = true
			}
			c.count -= len(col)
			delete(c.entries, k)
		}
	}
}

func sameCell(a, b *render.Cell) bool {
	return a.Text == b.Text && a.Health == b.Health && a.Attr == b.Attr &&
		a.Pending == b.Pending && a.Time.Equal(b.Time) && a.Template == b.Template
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
