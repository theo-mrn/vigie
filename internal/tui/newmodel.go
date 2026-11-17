package tui

import (
	"context"
	"errors"
	"time"

	"github.com/charmbracelet/colorprofile"

	"github.com/theo-mrn/vigie/internal/core/engine"
)

// NewModel builds the root model without starting a program, so that it can
// be driven by another tea.Program: the end-to-end tests (test/e2e) run it
// with teatest against a real engine. Run is the entry point of the binary.
// The caller must Close the model.
func NewModel(ctx context.Context, eng engine.Engine, opts Options, profile colorprofile.Profile) (*Model, error) {
	if eng == nil {
		return nil, errors.New("tui: nil engine")
	}
	return newModel(ctx, eng, opts, time.Now, profile)
}
