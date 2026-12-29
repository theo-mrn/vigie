package engine

import (
	"context"
	"sync"
	"time"
)

const (
	watchdogRefreshInterval = 5 * time.Second
	// watchdogSyncInterval applies until the first complete read: the
	// informers of a context just opened are still listing.
	watchdogSyncInterval = 500 * time.Millisecond
	watchdogRetryBackoff = 30 * time.Second
)

// ContextHealth is the Watchdog summary of one pinned kubeconfig context.
type ContextHealth struct {
	Context   string
	Active    bool
	Connected bool
	Synced    bool
	Critical  int
	Warning   int
	Err       string
}

type watchdogEntry struct {
	health   ContextHealth
	lastTry  time.Time
	inflight bool
}

type watchdogState struct {
	mu      sync.Mutex
	entries map[string]*watchdogEntry
}

// WatchdogStatus returns cached problem counts for each context in contexts
// without blocking on the network. Non-active contexts are lazily opened and
// refreshed in background goroutines tracked by e.wg.
func (e *engine) WatchdogStatus(contexts []string) []ContextHealth {
	if len(contexts) == 0 {
		return nil
	}
	now := e.now()
	activeSt, _ := e.current()
	activeName := ""
	// The impersonated identity may see less: watch the context as the real
	// user instead, like any other pinned context.
	if activeSt != nil && !activeSt.impersonating {
		activeName = activeSt.name
	}
	out := make([]ContextHealth, 0, len(contexts))
	var toRefresh []string

	e.watchdog.mu.Lock()
	if e.watchdog.entries == nil {
		e.watchdog.entries = map[string]*watchdogEntry{}
	}
	for _, name := range contexts {
		if name == "" {
			continue
		}
		if name == activeName && activeSt != nil {
			rep := e.Problems(AllNamespaces)
			h := ContextHealth{
				Context:   name,
				Active:    true,
				Connected: true,
				Synced:    rep.Synced,
				Critical:  rep.Summary.Critical,
				Warning:   rep.Summary.Warning,
			}
			ent := e.watchdog.entries[name]
			if ent == nil {
				ent = &watchdogEntry{}
				e.watchdog.entries[name] = ent
			}
			ent.health = h
			ent.lastTry = now
			out = append(out, h)
			continue
		}
		ent := e.watchdog.entries[name]
		if ent == nil {
			ent = &watchdogEntry{health: ContextHealth{Context: name}}
			e.watchdog.entries[name] = ent
		}
		out = append(out, ent.health)
		wait := watchdogRefreshInterval
		switch {
		case ent.health.Err != "":
			wait = watchdogRetryBackoff
		case !ent.health.Synced:
			wait = watchdogSyncInterval
		}
		if !ent.inflight && (ent.lastTry.IsZero() || now.Sub(ent.lastTry) >= wait) {
			ent.inflight = true
			ent.lastTry = now
			toRefresh = append(toRefresh, name)
		}
	}
	e.watchdog.mu.Unlock()

	for _, name := range toRefresh {
		e.spawnWatchdogRefresh(name)
	}
	return out
}

func (e *engine) spawnWatchdogRefresh(name string) {
	e.mu.RLock()
	if e.closed {
		e.mu.RUnlock()
		e.watchdog.mu.Lock()
		if ent := e.watchdog.entries[name]; ent != nil {
			ent.inflight = false
		}
		e.watchdog.mu.Unlock()
		return
	}
	e.wg.Add(1)
	e.mu.RUnlock()

	go func() {
		defer e.wg.Done()
		defer func() {
			e.watchdog.mu.Lock()
			if ent := e.watchdog.entries[name]; ent != nil {
				ent.inflight = false
			}
			e.watchdog.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(e.ctx, e.opts.ConnectTimeout)
		defer cancel()
		sess, err := e.mgr.Open(ctx, name)
		if err != nil {
			e.watchdog.mu.Lock()
			if ent := e.watchdog.entries[name]; ent != nil {
				ent.health = ContextHealth{Context: name, Err: err.Error()}
			}
			e.watchdog.mu.Unlock()
			return
		}
		e.mu.Lock()
		st := e.stateForLocked(name, sess)
		id := e.id
		e.mu.Unlock()

		rep := e.withPluginProblems(st, e.detectProblems(st, id, AllNamespaces, e.now()))
		e.watchdog.mu.Lock()
		if ent := e.watchdog.entries[name]; ent != nil {
			ent.health = ContextHealth{
				Context:   name,
				Connected: true,
				Synced:    rep.Synced,
				Critical:  rep.Summary.Critical,
				Warning:   rep.Summary.Warning,
			}
		}
		e.watchdog.mu.Unlock()
	}()
}
