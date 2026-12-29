package tui

import (
	"testing"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
	"github.com/theo-mrn/vigie/internal/tui/palette"
)

// Plugins are asked about the namespace on screen, from the first one,
// whatever the view Vigie starts on.
func TestEngineKnowsNamespace(t *testing.T) {
	for name, tc := range map[string]struct {
		opts Options
		want string
	}{
		"every one": {Options{AllNamespaces: true}, engine.AllNamespaces},
		"one":       {Options{Namespace: "payments"}, "payments"},
	} {
		f := enginetest.New(enginetest.Deterministic(fixedNow())...)
		f.SetNamespace("stale")
		h := newHarness(t, f, tc.opts)
		if got := f.ShownNamespace(); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
		h.tm.Send(msgs.SwitchNamespace{Namespace: "kube-system"})
		h.waitFor("ns kube-system")
		if got := f.ShownNamespace(); got != "kube-system" {
			t.Errorf("%s, then kube-system: %q", name, got)
		}
	}
}

// The alias a plugin gives to its view opens it.
func TestContribViewAlias(t *testing.T) {
	f := enginetest.New(append(enginetest.Deterministic(fixedNow()), enginetest.WithPlugins(0))...)
	for _, e := range (palette.ContribViewsSource{}).Entries(palette.Context{Engine: f}) {
		if e.Hint == ":syncs" {
			return
		}
	}
	t.Error("no entry for the alias :syncs")
}
