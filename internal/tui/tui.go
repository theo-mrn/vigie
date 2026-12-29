// Package tui is Vigie's terminal UI (Bubble Tea v2). It talks to the
// cluster only through engine.Engine (ADR 0002): every call that takes a
// context runs in a tea.Cmd, cache reads are inline, and the UI never
// handles raw Kubernetes objects.
package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/adrg/xdg"
	"github.com/charmbracelet/colorprofile"

	"github.com/theo-mrn/vigie/internal/core/audit"
	"github.com/theo-mrn/vigie/internal/core/engine"
)

// Options configure the UI.
type Options struct {
	// Namespace to open; "" means the context's default namespace.
	Namespace string
	// AllNamespaces starts on every namespace (-A).
	AllNamespaces bool
	// Theme is dark, light, high-contrast or auto/"" (from the terminal background).
	Theme string
	// Icons is auto, nerd or ascii (--no-icons).
	Icons string
	// Keys overrides bindings by name ("palette", "filter"…) or action
	// ("pod.delete", "delete").
	Keys map[string][]string
	// Wide starts with wide columns shown.
	Wide bool
	// Version is shown in the help overlay.
	Version string
	// RefreshInterval is the minimum delay between two redraws of a list
	// caused by engine notifications (default 100ms, §5.3).
	RefreshInterval time.Duration
	// Audit is read by the audit view (palette "Audit log"); nil shows an
	// empty state.
	Audit audit.Reader
	// Aliases are palette aliases from the config ("dp: deployments"):
	// ":dp" opens what the alias names (a kind, a view or a command).
	Aliases map[string]string
	// PinnedContexts lists contexts pinned by default in the Watchdog.
	PinnedContexts []string
	// StateDir holds state.json (palette history, panel split, wide mode,
	// last kind per context). Run defaults it to $XDG_STATE_HOME/vigie;
	// NewModel leaves "" as is, which disables persistence. "-" disables
	// it in Run too.
	StateDir string
}

// DefaultRefreshInterval is the default list redraw throttle.
const DefaultRefreshInterval = 100 * time.Millisecond

// Run starts the UI and blocks until the user quits or ctx is cancelled.
func Run(ctx context.Context, eng engine.Engine, opts Options) error {
	if eng == nil {
		return errors.New("tui: nil engine")
	}
	profile := colorprofile.Detect(os.Stdout, os.Environ())
	switch opts.StateDir {
	case "":
		opts.StateDir = filepath.Join(xdg.StateHome, "vigie")
	case "-":
		opts.StateDir = ""
	}
	m, err := newModel(ctx, eng, opts, time.Now, profile)
	if err != nil {
		return err
	}
	defer m.Close()
	defer func() { _ = m.flushState() }() // best effort: the UI is gone
	p := tea.NewProgram(m, tea.WithContext(ctx))
	if _, err := p.Run(); err != nil {
		if errors.Is(err, tea.ErrProgramKilled) && ctx.Err() != nil {
			return nil // cancelled by the caller: a normal exit
		}
		return fmt.Errorf("tui: %w", err)
	}
	return nil
}
