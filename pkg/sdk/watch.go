package sdk

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// ErrWatchOverflow ends a watch whose consumer fell behind by more than
// [WatchBuffer] events.
var ErrWatchOverflow = errors.New("sdk: watch consumer too slow")

// WatchBuffer is the number of events a watch buffers for its consumer.
const WatchBuffer = 256

// maxEarlyEvents bounds events received for watches whose subscription
// response has not been processed yet.
const maxEarlyEvents = 4096

// WatchOptions filter a watch.
type WatchOptions struct {
	// Namespace restricts a namespaced kind; "" means all namespaces.
	Namespace     string
	LabelSelector string
	// SkipInitial skips the "added" events describing the current state.
	SkipInitial bool
}

// WatchEvent is one change of a watched object.
type WatchEvent struct {
	// Type is "added", "modified" or "deleted".
	Type   string
	Object Object
}

// Watch is a subscription to the changes of one kind. Events arrive in
// order on Events(); the channel is closed when the watch ends ([Watch.Stop],
// Vigie closing it, the plugin disconnecting, or the consumer falling
// behind), after which [Watch.Err] tells why.
type Watch struct {
	id     string
	s      *session
	events chan WatchEvent

	mu     sync.Mutex
	closed bool
	err    error
}

// K8sWatch subscribes to changes of a kind (needs k8s:read:<kind>; at most
// Limits.MaxWatches at once). ctx bounds the subscription call only: the
// watch lives until Stop. Vigie coalesces changes and starts with "added"
// events for the current objects unless opts.SkipInitial.
func (h *Host) K8sWatch(ctx context.Context, kind string, opts WatchOptions) (*Watch, error) {
	st := h.p.currentState()
	if st == nil {
		return nil, ErrNotServing
	}
	var res protocol.K8sWatchResult
	err := st.conn.Call(ctx, protocol.MethodK8sWatch, protocol.K8sWatchParams{
		Context: scopeFrom(ctx).kubeContext, Kind: kind, Namespace: opts.Namespace,
		LabelSelector: opts.LabelSelector, SkipInitial: opts.SkipInitial,
	}, &res)
	if err != nil {
		return nil, err
	}
	w := &Watch{id: res.WatchID, s: st, events: make(chan WatchEvent, WatchBuffer)}
	st.register(w)
	return w, nil
}

// ID returns the watch ID assigned by Vigie.
func (w *Watch) ID() string { return w.id }

// Events returns the channel of events.
func (w *Watch) Events() <-chan WatchEvent { return w.events }

// Err returns why the watch ended (nil after Stop or while running).
func (w *Watch) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// Stop ends the watch and tells Vigie. It is idempotent.
func (w *Watch) Stop() error {
	if !w.finish(nil) {
		return nil
	}
	w.s.unregister(w.id)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return w.s.conn.Call(ctx, protocol.MethodK8sUnwatch, protocol.K8sUnwatchParams{WatchID: w.id}, nil)
}

// finish closes the channel once; it reports whether this call closed it.
func (w *Watch) finish(err error) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return false
	}
	w.closed = true
	w.err = err
	close(w.events)
	return true
}

// push delivers events without blocking; it reports false on overflow.
func (w *Watch) push(evs []protocol.WatchEvent) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return true
	}
	for _, e := range evs {
		select {
		case w.events <- WatchEvent{Type: e.Type, Object: FromWire(e.Object)}:
		default:
			return false
		}
	}
	return true
}

func (s *session) register(w *Watch) {
	s.mu.Lock()
	early := s.earlyEvt[w.id]
	delete(s.earlyEvt, w.id)
	for _, e := range early {
		s.earlyEvents -= len(e.Events)
	}
	s.watches[w.id] = w
	s.mu.Unlock()
	for _, e := range early {
		s.apply(w, e)
	}
}

func (s *session) unregister(id string) {
	s.mu.Lock()
	delete(s.watches, id)
	s.mu.Unlock()
}

// deliver routes a "k8s/changed" notification. It runs on the connection's
// notification goroutine, so events stay ordered.
func (s *session) deliver(params protocol.K8sChangedParams) {
	s.mu.Lock()
	w, ok := s.watches[params.WatchID]
	if !ok {
		// The subscription response may not be processed yet: keep the
		// events (bounded) until register.
		if s.earlyEvents+len(params.Events) <= maxEarlyEvents {
			s.earlyEvt[params.WatchID] = append(s.earlyEvt[params.WatchID], params)
			s.earlyEvents += len(params.Events)
		} else {
			s.p.log.Warn("dropping events of an unknown watch", "watch", params.WatchID)
		}
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	s.apply(w, params)
}

func (s *session) apply(w *Watch, params protocol.K8sChangedParams) {
	if !w.push(params.Events) {
		if w.finish(ErrWatchOverflow) {
			s.unregister(w.id)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_ = s.conn.Call(ctx, protocol.MethodK8sUnwatch, protocol.K8sUnwatchParams{WatchID: w.id}, nil)
			}()
		}
		return
	}
	if params.Closed {
		var err error
		if params.Error != nil {
			err = params.Error
		}
		w.finish(err)
		s.unregister(w.id)
	}
}

func (s *session) closeWatches(err error) {
	s.mu.Lock()
	ws := make([]*Watch, 0, len(s.watches))
	for _, w := range s.watches {
		ws = append(ws, w)
	}
	s.watches = map[string]*Watch{}
	s.mu.Unlock()
	for _, w := range ws {
		w.finish(err)
	}
}
