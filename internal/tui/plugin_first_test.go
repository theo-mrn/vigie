package tui

import (
	"testing"

	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
)

// An empty list names the namespaces that do have such objects.
func TestEmptyListNamesOtherNamespaces(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "nowhere"})
	h.waitFor("No pods in nowhere", "Found in ", "(n to switch)")
}

// A custom resource opens on the tab of its plugin, until another is chosen.
func TestCustomResourceOpensOnPluginTab(t *testing.T) {
	f := enginetest.New(append(enginetest.Deterministic(fixedNow()), enginetest.WithPlugins(0))...)
	h := newHarnessSized(t, f, Options{AllNamespaces: true}, 160, 40)
	h.waitFor("Pods (")
	h.command("applications")
	h.waitFor("Applications (")
	h.waitFor("Sync history of payments")
	h.key("tab")
	h.key("]") // Details, next to it
	h.waitFor("Name          payments")
	h.key("tab")
	h.key("down")
	h.waitFor("Name          checkout") // the chosen tab stays
}
