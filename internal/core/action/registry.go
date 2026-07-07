package action

import (
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Registry errors.
var (
	// ErrDuplicateAction is returned by Register for an ID already taken.
	ErrDuplicateAction = errors.New("duplicate action id")
	// ErrInvalidAction is returned by Register for a nil action or an empty ID.
	ErrInvalidAction = errors.New("invalid action")
)

// registry is the thread-safe Registry returned by NewRegistry.
type registry struct {
	mu    sync.RWMutex
	order []string // registration order
	byID  map[string]Action
}

// NewRegistry returns an empty, thread-safe Registry that keeps actions in
// registration order. Built-in and plugin actions share it.
func NewRegistry() Registry {
	return &registry{byID: map[string]Action{}}
}

// Register adds a. The ID is read once, from a.Descriptor(), at
// registration time.
func (r *registry) Register(a Action) error {
	if a == nil {
		return fmt.Errorf("register: %w: nil action", ErrInvalidAction)
	}
	id := a.Descriptor().ID
	if id == "" {
		return fmt.Errorf("register: %w: empty id", ErrInvalidAction)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.byID[id]; dup {
		return fmt.Errorf("register %q: %w", id, ErrDuplicateAction)
	}
	r.byID[id] = a
	r.order = append(r.order, id)
	return nil
}

// Unregister removes the action with this ID, if any.
func (r *registry) Unregister(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.byID[id]; !ok {
		return
	}
	delete(r.byID, id)
	r.order = slices.DeleteFunc(r.order, func(s string) bool { return s == id })
}

// Get returns the action with this ID.
func (r *registry) Get(id string) (Action, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.byID[id]
	return a, ok
}

// For returns the actions applicable to k, in registration order. Applies
// is called outside the registry lock (it may be plugin code).
func (r *registry) For(k resource.Kind) []Action {
	r.mu.RLock()
	all := make([]Action, 0, len(r.order))
	for _, id := range r.order {
		all = append(all, r.byID[id])
	}
	r.mu.RUnlock()
	out := all[:0]
	for _, a := range all {
		if a.Applies(k) {
			out = append(out, a)
		}
	}
	return slices.Clip(out)
}
