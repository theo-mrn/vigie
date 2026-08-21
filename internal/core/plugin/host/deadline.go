package host

import (
	"context"
	"sync"
	"time"
)

// workTimer is the work deadline of a hook that may wait for the user
// (action/run, command/run). It can be paused while a confirmation is
// displayed (ADR 0007 #3): the user decision has its own 5-minute bound.
type workTimer struct {
	mu        sync.Mutex
	remaining time.Duration
	started   time.Time
	timer     *time.Timer
	paused    int
	fire      func()
	stopped   bool
}

func newWorkTimer(d time.Duration, fire func()) *workTimer {
	w := &workTimer{remaining: d, started: time.Now(), fire: fire}
	w.timer = time.AfterFunc(d, fire)
	return w
}

// pause suspends the countdown (nested pauses are counted).
func (w *workTimer) pause() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return
	}
	if w.paused == 0 && w.timer.Stop() {
		w.remaining -= time.Since(w.started)
	}
	w.paused++
}

// resume restarts the countdown when the last pause ends.
func (w *workTimer) resume() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped || w.paused == 0 {
		return
	}
	w.paused--
	if w.paused == 0 {
		w.started = time.Now()
		w.timer = time.AfterFunc(max(w.remaining, 0), w.fire)
	}
}

func (w *workTimer) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
	w.timer.Stop()
}

// errWorkDeadline is the cause of a context cancelled by a workTimer.
var errWorkDeadline = context.DeadlineExceeded
