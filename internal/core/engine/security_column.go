package engine

import (
	"context"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

// SecurityColumnID is the stable ID of the SEC column added by List to the
// kinds security checks apply to (§7.2 "badge sur la ligne").
const SecurityColumnID = "security"

// Texts of the SEC column cells (see securityColumn).
const (
	// SecurityCellOK is shown when an object has no finding of severity Low
	// or above (Info findings are listed in the details only).
	SecurityCellOK = "ok"
	// SecurityCellUnknown is shown when the findings cannot be computed
	// (RBAC objects not readable).
	SecurityCellUnknown = "?"
)

// securityColumn is the SEC column.
//
// Cells:
//   - Pending while the object has not been evaluated yet: List never
//     evaluates rules itself; a background worker does and notifies the
//     list subscribers (coalesced) when cells change.
//   - "ok" (muted) when there is no finding of severity Low or above.
//   - the compact badge otherwise ("1C 2H 3M"): counts per severity, most
//     severe first, so the information is never conveyed by color only.
//     Health follows the highest severity: critical/high → Bad (critical
//     also emphasized), medium → Warn, low → Unknown + muted.
//   - "?" (muted) when the findings cannot be computed (RBAC forbidden).
func securityColumn() render.Column {
	return render.Column{ID: SecurityColumnID, Title: "SEC", MinWidth: 9, Source: contrib.Builtin}
}

// badgeCell renders the SEC cell of a summary.
func badgeCell(s security.Summary) render.Cell {
	b := s.Badge()
	if b.Empty() {
		return render.Cell{Text: SecurityCellOK, Attr: render.AttrMuted}
	}
	c := render.Cell{Text: b.String()}
	switch b.Highest {
	case security.SeverityCritical:
		c.Health, c.Attr = render.HealthBad, render.AttrEmphasis
	case security.SeverityHigh:
		c.Health = render.HealthBad
	case security.SeverityMedium:
		c.Health = render.HealthWarn
	default:
		c.Health, c.Attr = render.HealthUnknown, render.AttrMuted
	}
	return c
}

var (
	pendingCell = render.Cell{Pending: true}
	unknownCell = render.Cell{Text: SecurityCellUnknown, Attr: render.AttrMuted}
)

// Versions of the special cells in rowCache (entry versions start at 2).
const (
	verPending uint64 = 0
	verUnknown uint64 = 1
)

// hasColumn reports whether kind k gets a SEC column: posture rules apply
// to it, or its findings come from the RBAC analysis.
func (ss *secState) hasColumn(k resource.Kind) bool {
	if isRBACFindingKind(k.ID()) {
		return true
	}
	gen := ss.rules.Generation()
	ss.mu.Lock()
	m, ok := ss.colMemo[k.ID()]
	ss.mu.Unlock()
	if ok && m.gen == gen {
		return m.ok
	}
	has := len(ss.rules.For(k)) > 0
	ss.mu.Lock()
	ss.colMemo[k.ID()] = colMemo{gen: gen, ok: has}
	ss.mu.Unlock()
	return has
}

// secDecorator adds the SEC cell to the rows of one List call.
type secDecorator struct {
	ss    *secState
	kind  resource.Kind
	index int // position of the SEC column

	epoch, gen uint64
	rbacKind   bool
	rbac       rbacStatus
	rbacReady  bool
	queued     bool
}

// decorator returns the SEC decorator of a list of kind k with columns
// cols, or nil when the kind has no SEC column.
func (ss *secState) decorator(k resource.Kind, cols []render.Column) *secDecorator {
	if !ss.hasColumn(k) {
		return nil
	}
	ss.ensurePolicies() // policy findings count in the badges
	d := &secDecorator{ss: ss, kind: k, index: len(cols), epoch: ss.epoch.Load(), gen: ss.rules.Generation()}
	for i, c := range cols {
		if c.Wide {
			d.index = i
			break
		}
	}
	if isRBACFindingKind(k.ID()) {
		d.rbacKind = true
		ss.ensureRBAC()
		d.rbacReady = ss.rbacProv.Analyzer() != nil
		d.rbac = ss.rbacState()
	}
	return d
}

// columns returns cols with the SEC column inserted (a new slice).
func (d *secDecorator) columns(cols []render.Column) []render.Column {
	out := make([]render.Column, 0, len(cols)+1)
	out = append(out, cols[:d.index]...)
	out = append(out, securityColumn())
	return append(out, cols[d.index:]...)
}

// decorate returns the cells of a row with the SEC cell inserted (a new slice).
func (d *secDecorator) decorate(cells []render.Cell, sec render.Cell) []render.Cell {
	i := min(d.index, len(cells))
	out := make([]render.Cell, 0, len(cells)+1)
	out = append(out, cells[:i]...)
	out = append(out, sec)
	return append(out, cells[i:]...)
}

func (d *secDecorator) lock()   { d.ss.mu.Lock() }
func (d *secDecorator) unlock() { d.ss.mu.Unlock() }

// cellLocked returns the SEC cell of an object and its version; objects not
// evaluated (or changed) since are queued for the background workers.
// Callers hold the lock.
func (d *secDecorator) cellLocked(uid types.UID, rv string, obj runtime.Object) (render.Cell, uint64) {
	if d.rbacKind && !d.rbacReady {
		if d.rbac.forbidden {
			return unknownCell, verUnknown
		}
		return pendingCell, verPending // queued once the analysis is built (it notifies)
	}
	ent := d.ss.entries[uid]
	if uid != "" && ent != nil && ent.rv == rv {
		if ent.stale || ent.epoch != d.epoch || ent.gen != d.gen {
			d.enqueueLocked(uid, obj) // refresh, showing the previous badge meanwhile
		}
		return ent.cell, ent.ver
	}
	if uid == "" {
		return pendingCell, verPending
	}
	d.enqueueLocked(uid, obj)
	return pendingCell, verPending
}

func (d *secDecorator) enqueueLocked(uid types.UID, obj runtime.Object) {
	d.ss.queue[uid] = secJob{kind: d.kind, obj: obj}
	d.queued = true
}

// flush starts background workers when objects were queued.
func (d *secDecorator) flush() {
	if d.queued {
		d.ss.startWorkers()
	}
}

// startWorkers starts workers up to the configured bound.
func (ss *secState) startWorkers() {
	limit := ss.e.opts.Security.Workers
	for {
		ss.mu.Lock()
		if ss.workers >= limit || len(ss.queue) == 0 {
			ss.mu.Unlock()
			return
		}
		ss.workers++
		ss.mu.Unlock()
		if !ss.e.tryBackground(ss.work) {
			ss.mu.Lock()
			ss.workers--
			ss.mu.Unlock()
			return
		}
	}
}

// work evaluates queued objects until the queue is empty.
func (ss *secState) work(ctx context.Context) {
	batch := make([]queued, 0, secBatch)
	for {
		batch = batch[:0]
		ss.mu.Lock()
		for uid, j := range ss.queue {
			batch = append(batch, queued{uid: uid, job: j})
			delete(ss.queue, uid)
			if len(batch) == secBatch {
				break
			}
		}
		if len(batch) == 0 {
			ss.workers--
			ss.mu.Unlock()
			ss.flushTouched(true)
			return
		}
		ss.mu.Unlock()
		for _, q := range batch {
			if ctx.Err() != nil {
				ss.mu.Lock()
				ss.workers--
				ss.mu.Unlock()
				return
			}
			ss.entry(q.job.kind, q.job.obj)
		}
		ss.flushTouched(false)
	}
}

type queued struct {
	uid types.UID
	job secJob
}

// tryBackground runs f in a goroutine tracked by Close and reports whether
// it was started (false once the engine is closed).
func (e *engine) tryBackground(f func(ctx context.Context)) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.closed {
		return false
	}
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		f(e.ctx)
	}()
	return true
}

// waitIdle blocks until the SEC workers are idle (tests and benchmarks).
func (ss *secState) waitIdle(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ss.mu.Lock()
		idle := ss.workers == 0 && len(ss.queue) == 0
		ss.mu.Unlock()
		if idle {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return false
}
