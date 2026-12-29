package plugin

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestTurns checks that plugins run one at a time, and that the calls to the
// one that has the turn do not wait.
func TestTurns(t *testing.T) {
	var ts turns
	if err := ts.enter(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	if err := ts.enter(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := ts.enter(ctx, "b"); err == nil {
		t.Fatal("b runs with a")
	}
	ts.leave()
	ts.leave()

	var running atomic.Int32
	var wg sync.WaitGroup
	for _, p := range []string{"a", "b", "c", "d"} {
		wg.Go(func() {
			for range 50 {
				if err := ts.enter(t.Context(), p); err != nil {
					t.Error(err)
					return
				}
				if n := running.Add(1); n != 1 {
					t.Errorf("%d plugins at once", n)
				}
				running.Add(-1)
				ts.leave()
			}
		})
	}
	wg.Wait()
}
