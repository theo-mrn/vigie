package plugin

import (
	"context"
	"sync"
	"time"
)

// turnRest is how long a turn lasts at most after the answer: a plugin may
// go on with work of its own.
const turnRest = 3 * time.Second

// turns lets one plugin at a time run in the background. The calls to the
// plugin that has the turn enter at once. The zero value is ready to use.
type turns struct {
	mu     sync.Mutex
	plugin string
	n      int           // calls of the plugin that has the turn
	free   chan struct{} // closed when n gets back to 0
}

func (t *turns) enter(ctx context.Context, plugin string) error {
	for {
		t.mu.Lock()
		if t.n == 0 || t.plugin == plugin {
			if t.n == 0 {
				t.plugin, t.free = plugin, make(chan struct{})
			}
			t.n++
			t.mu.Unlock()
			return nil
		}
		free := t.free
		t.mu.Unlock()
		select {
		case <-free:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (t *turns) leave() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.n--
	if t.n == 0 {
		close(t.free)
	}
}
