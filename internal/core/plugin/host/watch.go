package host

import (
	"context"
	"fmt"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// Watch tuning (protocol §12.3).
const (
	// watchMaxEvents is the most events in one k8s/changed notification.
	watchMaxEvents = 256
	// watchEvery is the shortest interval between two notifications of a watch.
	watchEvery = 100 * time.Millisecond
	// watchSendTimeout: a plugin that does not read its notifications for
	// this long loses the watch (LimitExceeded, slow-consumer).
	watchSendTimeout = 5 * time.Second
)

// watch is one k8s/watch subscription, fed by the session's informer cache.
type watch struct {
	id      string
	context string
	kind    resource.Kind
	ns      string
	sel     labels.Selector

	stop     chan struct{}
	once     sync.Once
	mu       sync.Mutex
	final    *protocol.Error
	notifyOK bool // send the final closed notification
	unsub    func()
}

func (a *api) watchCount() int {
	a.wmu.Lock()
	defer a.wmu.Unlock()
	return len(a.watches)
}

func (a *api) watch(req *protocol.Request) (any, error) {
	var p protocol.K8sWatchParams
	if err := req.DecodeParams(&p); err != nil {
		return nil, err
	}
	sess, k, ctxName, err := a.target(p.Context, p.Kind)
	if err != nil {
		return nil, err
	}
	if !k.Can("watch") {
		return nil, protocol.Errorf(protocol.CodeInvalidTarget, "%s cannot be watched: list it instead", k.ID())
	}
	if !k.Namespaced {
		p.Namespace = ""
	}
	sel := labels.Everything()
	if p.LabelSelector != "" {
		if sel, err = labels.Parse(p.LabelSelector); err != nil {
			return nil, protocol.Errorf(protocol.CodeInvalidParams, "invalid label selector: %s", protocol.SanitizeLine(err.Error(), 256))
		}
	}
	if sess.Cache() == nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "no cache for this context")
	}
	maxW := a.in.limits.MaxWatches
	a.wmu.Lock()
	if len(a.watches) >= maxW {
		a.wmu.Unlock()
		return nil, protocol.Errorf(protocol.CodeLimitExceeded, "at most %d watches per plugin", maxW).
			WithData(protocol.ErrorData{Reason: "watch-limit", Limit: int64(maxW)})
	}
	a.nextWatch++
	w := &watch{
		id: fmt.Sprintf("w%d", a.nextWatch), context: ctxName, kind: k, ns: p.Namespace, sel: sel,
		stop: make(chan struct{}), notifyOK: true,
	}
	a.watches[w.id] = w
	a.wmu.Unlock()

	ch, unsub := sess.Cache().Subscribe(k, p.Namespace)
	w.unsub = unsub
	a.in.wg.Go(func() { a.runWatch(sess, w, ch, p.SkipInitial) })
	return protocol.K8sWatchResult{WatchID: w.id}, nil
}

func (a *api) unwatch(req *protocol.Request) (any, error) {
	var p protocol.K8sUnwatchParams
	if err := req.DecodeParams(&p); err != nil {
		return nil, err
	}
	a.wmu.Lock()
	w := a.watches[p.WatchID]
	a.wmu.Unlock()
	if w == nil {
		return nil, protocol.Errorf(protocol.CodeNotFound, "no watch %q", protocol.SanitizeLine(p.WatchID, 64))
	}
	w.mu.Lock()
	w.notifyOK = false
	w.mu.Unlock()
	a.closeWatch(w, nil)
	return nil, nil
}

// closeWatch ends a watch; its goroutine sends the final notification
// {closed: true, error} unless the plugin unwatched it.
func (a *api) closeWatch(w *watch, e *protocol.Error) {
	w.once.Do(func() {
		w.mu.Lock()
		w.final = e
		w.mu.Unlock()
		a.wmu.Lock()
		delete(a.watches, w.id)
		a.wmu.Unlock()
		close(w.stop)
		if w.unsub != nil {
			w.unsub()
		}
	})
}

func (a *api) closeWatches(e *protocol.Error) { a.closeWatchesOf("", e) }

// closeWatchesOf closes the watches of a context ("" = every watch).
func (a *api) closeWatchesOf(contextName string, e *protocol.Error) {
	a.wmu.Lock()
	var ws []*watch
	for _, w := range a.watches {
		if contextName == "" || w.context == contextName {
			ws = append(ws, w)
		}
	}
	a.wmu.Unlock()
	for _, w := range ws {
		a.closeWatch(w, e)
	}
}

// runWatch turns cache notifications into k8s/changed events: it diffs the
// cached objects against what was sent (uid → resourceVersion), coalescing
// bursts.
func (a *api) runWatch(sess *cluster.Session, w *watch, ch <-chan struct{}, skipInitial bool) {
	sent := map[types.UID]sentObj{}
	initial := true
	var last time.Time
	defer a.finishWatch(w)
	for {
		st := sess.Cache().Status(w.kind, w.ns)
		if st.Forbidden {
			a.closeWatch(w, protocol.Errorf(protocol.CodeForbidden, "watching %s is forbidden", w.kind.ID()))
			return
		}
		if st.Synced {
			events := a.diffWatch(sess, w, sent, initial && skipInitial)
			initial = false
			for len(events) > 0 {
				n := min(len(events), watchMaxEvents)
				if wait := watchEvery - time.Since(last); wait > 0 {
					select {
					case <-time.After(wait):
					case <-w.stop:
						return
					}
				}
				if !a.sendWatch(w, protocol.K8sChangedParams{WatchID: w.id, Events: events[:n]}) {
					a.closeWatch(w, protocol.NewError(protocol.CodeLimitExceeded, "the plugin does not read its watch events").
						WithData(protocol.ErrorData{Reason: "slow-consumer"}))
					return
				}
				last = time.Now()
				events = events[n:]
			}
		}
		select {
		case _, ok := <-ch:
			if !ok {
				a.closeWatch(w, protocol.NewError(protocol.CodeUnavailable, "the context was closed"))
				return
			}
		case <-w.stop:
			return
		}
	}
}

type sentObj struct {
	rv  string
	ref protocol.Ref
}

// diffWatch returns the events since the last call and updates sent.
// record=true records the current state without events (skipInitial).
func (a *api) diffWatch(sess *cluster.Session, w *watch, sent map[types.UID]sentObj, record bool) []protocol.WatchEvent {
	objs, _ := sess.Cache().ListWithStatus(w.kind, w.ns)
	seen := make(map[types.UID]bool, len(objs))
	var events []protocol.WatchEvent
	for _, o := range objs {
		m, err := meta.Accessor(o)
		if err != nil || !w.sel.Matches(labels.Set(m.GetLabels())) {
			continue
		}
		uid := m.GetUID()
		seen[uid] = true
		prev, known := sent[uid]
		if known && prev.rv == m.GetResourceVersion() {
			continue
		}
		wo, err := a.wire(w.kind, o)
		if err != nil {
			continue
		}
		sent[uid] = sentObj{rv: m.GetResourceVersion(), ref: wo.Ref}
		if record {
			continue
		}
		typ := protocol.EventModified
		if !known {
			typ = protocol.EventAdded
		}
		events = append(events, protocol.WatchEvent{Type: typ, Object: wo})
	}
	for uid, s := range sent {
		if !seen[uid] {
			delete(sent, uid)
			if !record {
				events = append(events, protocol.WatchEvent{Type: protocol.EventDeleted, Object: protocol.Object{Ref: s.ref}})
			}
		}
	}
	return events
}

func (a *api) sendWatch(w *watch, p protocol.K8sChangedParams) bool {
	ctx, cancel := context.WithTimeout(context.Background(), watchSendTimeout)
	defer cancel()
	go func() {
		select {
		case <-w.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	err := a.r.conn.Notify(ctx, protocol.MethodK8sChanged, p)
	select {
	case <-w.stop:
		return true // closing anyway
	default:
	}
	return err == nil
}

// finishWatch sends the final notification of a closed watch.
func (a *api) finishWatch(w *watch) {
	a.closeWatch(w, nil)
	w.mu.Lock()
	final, notify := w.final, w.notifyOK
	w.mu.Unlock()
	if !notify {
		return
	}
	select {
	case <-a.r.conn.Done():
		return
	default:
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = a.r.conn.Notify(ctx, protocol.MethodK8sChanged, protocol.K8sChangedParams{WatchID: w.id, Closed: true, Error: final})
}
