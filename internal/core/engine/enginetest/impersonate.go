package enginetest

import (
	"context"
	"slices"

	"github.com/theo-mrn/vigie/internal/core/engine"
)

// Impersonate implements engine.Engine.
func (f *Fake) Impersonate(_ context.Context, user string, groups []string) (engine.SessionInfo, error) {
	norm := engine.NormalizeImpersonateUser(user)
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.contexts[f.active]; !ok {
		return engine.SessionInfo{}, engine.ErrNoSession
	}
	f.impersonateUser = norm
	f.impersonateGroups = slices.Clone(groups)
	f.sessionID++
	return f.sessionLocked()
}

// ClearImpersonation implements engine.Engine.
func (f *Fake) ClearImpersonation(_ context.Context) (engine.SessionInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.contexts[f.active]; !ok {
		return engine.SessionInfo{}, engine.ErrNoSession
	}
	f.impersonateUser = ""
	f.impersonateGroups = nil
	f.sessionID++
	return f.sessionLocked()
}
