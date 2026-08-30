//go:build integration

package engine

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/plugin"
	pluginbuiltin "github.com/theo-mrn/vigie/internal/core/plugin/builtin"
	"github.com/theo-mrn/vigie/internal/core/plugin/plugintest"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// TestIntegrationPlugins runs the example company-policy plugin and the
// built-in pods plugin against the kind cluster (skipped when unreachable).
func TestIntegrationPlugins(t *testing.T) {
	dir := buildExamples(t, "company-policy")
	st := plugintest.NewStore(t.TempDir())
	st.Add(t, filepath.Join(dir, "company-policy"))
	if err := st.Grant("company-policy"); err != nil {
		t.Fatal(err)
	}
	builtins, err := pluginbuiltin.Plugins()
	if err != nil {
		t.Fatal(err)
	}
	reg := action.NewRegistry()
	mgr := plugin.New(plugin.Options{Store: st, Actions: reg, Builtins: builtins, VigieVersion: "0.6.0"})
	eng, err := New(Options{Context: kindContext, Actions: reg, Plugins: mgr, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Skipf("kind cluster %s unreachable: %v", kindContext, err)
	}
	defer eng.Close()
	pods := waitSnap(t, eng, Query{Kind: resource.Pods, Namespace: "payments"}, func(s Snapshot) bool {
		if !s.Synced || len(s.Rows) == 0 {
			return false
		}
		c, ok := cellOf(s, pluginbuiltin.LastRestartColumn, s.Rows[0].Name)
		return ok && !c.Pending
	})
	if !slices.ContainsFunc(pods.Columns, func(c render.Column) bool { return c.ID == pluginbuiltin.LastRestartColumn }) {
		t.Fatal("plugin column missing")
	}
	ref := pods.Rows[0].Ref(pods.Kind)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		for _, f := range eng.Findings(ref) {
			if strings.HasPrefix(f.Source, "plugin:company-policy") {
				return
			}
		}
		eng.List(Query{Kind: resource.Pods, Namespace: "payments"})
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("no company-policy finding on %s", ref)
}
