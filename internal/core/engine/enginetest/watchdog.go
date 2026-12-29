package enginetest

import "github.com/theo-mrn/vigie/internal/core/engine"

// SetWatchdogHealth sets the health reported by WatchdogStatus for ctx.
func (f *Fake) SetWatchdogHealth(h engine.ContextHealth) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.watchdog == nil {
		f.watchdog = map[string]engine.ContextHealth{}
	}
	f.watchdog[h.Context] = h
}

// WatchdogStatus implements engine.Engine.
func (f *Fake) WatchdogStatus(contexts []string) []engine.ContextHealth {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]engine.ContextHealth, 0, len(contexts))
	for _, name := range contexts {
		if h, ok := f.watchdog[name]; ok {
			h.Active = name == f.active
			out = append(out, h)
			continue
		}
		out = append(out, engine.ContextHealth{
			Context:   name,
			Active:    name == f.active,
			Connected: f.contexts[name] != nil,
			Synced:    f.contexts[name] != nil,
		})
	}
	return out
}
