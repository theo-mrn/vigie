package enginetest

import (
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/graph"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Exposure implements engine.Engine.
func (f *Fake) Exposure(ref resource.Ref) engine.ExposureResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.contexts[f.active]
	if !ok {
		return engine.ExposureResult{SessionID: f.sessionID, Err: engine.ErrNoSession}
	}
	if rep, ok := e.data.ExposureData[ref]; ok {
		return engine.ExposureResult{SessionID: f.sessionID, Report: rep, Synced: true}
	}
	return engine.ExposureResult{
		SessionID: f.sessionID,
		Synced:    true,
		Report: graph.ExposureReport{
			Target:  ref,
			Summary: "Not exposed (no matching Service)",
			NetPol:  graph.NetPolSummary{IngressMode: "open", EgressMode: "open"},
		},
	}
}
