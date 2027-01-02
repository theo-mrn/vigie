package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
)

// rings reports whether a command, or one of its batch, rings the bell.
func rings(cmd tea.Cmd) bool {
	if cmd == nil {
		return false
	}
	switch m := cmd().(type) {
	case tea.RawMsg:
		s, _ := m.Msg.(string)
		return s == "\a"
	case tea.BatchMsg:
		for _, c := range m {
			if rings(c) {
				return true
			}
		}
	}
	return false
}

// The alert is for a pinned context that turns red while Vigie runs: not
// for what was already red at startup, and once per transition.
func TestWatchdogAlertsOnTransition(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	h := newHarness(t, f, Options{})
	h.waitFor("Pods")
	h.stop() // the readings are made here, not by the program
	m := h.m
	m.pinned = []string{enginetest.ContextProd}
	read := func(synced bool, critical int) bool {
		f.SetWatchdogHealth(engine.ContextHealth{Context: enginetest.ContextProd, Connected: true, Synced: synced, Critical: critical})
		return rings(m.refreshWatchdog())
	}
	for i, step := range []struct {
		synced   bool
		critical int
		rings    bool
	}{
		{true, 2, false}, // already red: the baseline
		{true, 0, false},
		{false, 3, false}, // incomplete reading
		{true, 1, true},   // turns red
		{true, 4, false},  // still red
	} {
		if got := read(step.synced, step.critical); got != step.rings {
			t.Errorf("step %d: bell = %v, want %v", i, got, step.rings)
		}
	}
}

func TestPalettePinsAnyContext(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	h := newHarness(t, f, Options{})
	h.waitFor("Pods")
	h.key("ctrl+k")
	h.typeText("pin staging")
	h.waitFor("Watchdog: pin staging")
	h.key("enter")
	h.waitFor("Pinned staging")
	h.key("ctrl+k")
	h.typeText("unpin staging")
	h.waitFor("Watchdog: unpin staging")
	h.key("enter")
	h.waitFor("Unpinned staging")
}
