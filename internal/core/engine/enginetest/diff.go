package enginetest

import (
	"context"

	"github.com/theo-mrn/vigie/internal/core/diff"
)

// SetDiffFunc sets a custom handler for Diff in tests.
func (f *Fake) SetDiffFunc(fn func(context.Context, diff.Request) (diff.Result, error)) {
	f.mu.Lock()
	f.diffFn = fn
	f.mu.Unlock()
}

// Diff implements engine.Engine.
func (f *Fake) Diff(ctx context.Context, req diff.Request) (diff.Result, error) {
	f.mu.Lock()
	fn := f.diffFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return diff.Result{
		LeftContext:  req.LeftContext,
		RightContext: req.RightContext,
		KindID:       req.KindID,
		Namespace:    req.Namespace,
		Name:         req.Name,
		Summary:      "No drift detected",
	}, nil
}
