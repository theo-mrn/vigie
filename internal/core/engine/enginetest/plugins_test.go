package enginetest

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func pluginFake(d time.Duration) *Fake {
	return New(append(Deterministic(Epoch), WithPlugins(d))...)
}

func pluginState(t *testing.T, f *Fake, name string) engine.PluginState {
	t.Helper()
	for _, in := range f.Plugins() {
		if in.Name == name {
			return in.State
		}
	}
	t.Fatalf("no plugin %s", name)
	return 0
}

func TestNoPluginsByDefault(t *testing.T) {
	f := New(Deterministic(Epoch)...)
	defer f.Close()
	if f.UIEvents() != nil || len(f.Plugins()) != 0 || len(f.Commands()) != 0 || len(f.Views()) != 0 || len(f.StatusSegments()) != 0 {
		t.Fatal("plugins are opt-in: the default fake has none")
	}
	if len(f.DetailTabs(ApplicationKind)) != 0 {
		t.Fatal("no contributed tab without plugins")
	}
}

func TestPluginSeed(t *testing.T) {
	f := pluginFake(0)
	defer f.Close()
	names := []string{}
	for _, in := range f.Plugins() {
		names = append(names, in.Name)
	}
	if !slices.Equal(names, []string{PluginArgo, PluginPolicy, PluginDebug, PluginCost}) {
		t.Fatalf("plugins %v", names)
	}
	if pluginState(t, f, PluginDebug) != engine.PluginNeedsGrant || pluginState(t, f, PluginCost) != engine.PluginCrashed {
		t.Fatal("seed states")
	}
	if tabs := f.DetailTabs(ApplicationKind); len(tabs) != 1 || tabs[0].ID != TabArgoHistory {
		t.Fatalf("tabs %v", tabs)
	}
	c, err := f.RenderTab(context.Background(), TabArgoHistory, resource.Ref{Kind: ApplicationKind.ID(), Namespace: "argocd", Name: "payments"})
	if err != nil || len(c.Lines) == 0 {
		t.Fatalf("history: %v %v", c, err)
	}
	snap, err := f.ViewRows(context.Background(), ViewArgoApps)
	if err != nil || len(snap.Rows) != 3 {
		t.Fatalf("view rows: %d %v", len(snap.Rows), err)
	}
	snap = f.List(engine.Query{Kind: ApplicationKind, Namespace: "argocd"})
	if !slices.ContainsFunc(snap.Columns, func(c render.Column) bool { return c.ID == ColumnArgoSync }) {
		t.Fatal("argo-helper contributes a column to applications")
	}
}

func TestPluginColumnsPendingUntilResolved(t *testing.T) {
	f := pluginFake(-1)
	defer f.Close()
	snap := f.List(engine.Query{Kind: ApplicationKind, Namespace: "argocd"})
	i := slices.IndexFunc(snap.Columns, func(c render.Column) bool { return c.ID == ColumnArgoSync })
	if i < 0 || !snap.Rows[0].Cells[i].Pending {
		t.Fatal("cells start pending")
	}
	f.ResolvePluginColumns()
	snap = f.List(engine.Query{Kind: ApplicationKind, Namespace: "argocd"})
	if snap.Rows[0].Cells[i].Pending || snap.Rows[0].Cells[i].Text == "" {
		t.Fatalf("resolved cell %+v", snap.Rows[0].Cells[i])
	}
}

func TestPluginGrantAndEnable(t *testing.T) {
	f := pluginFake(0)
	defer f.Close()
	if err := f.GrantPlugin(PluginDebug); err != nil {
		t.Fatal(err)
	}
	if pluginState(t, f, PluginDebug) != engine.PluginStopped {
		t.Fatal("grant: NeedsGrant → Stopped")
	}
	for _, in := range f.Plugins() {
		for _, p := range in.Permissions {
			if in.Name == PluginDebug && !p.Granted {
				t.Fatalf("%s not granted", p.Raw)
			}
		}
	}
	if err := f.SetPluginEnabled(PluginArgo, false); err != nil {
		t.Fatal(err)
	}
	if pluginState(t, f, PluginArgo) != engine.PluginDisabled {
		t.Fatal("disable")
	}
	for _, c := range f.Commands() {
		if c.Source == contrib.Plugin(PluginArgo) {
			t.Fatal("a disabled plugin contributes nothing")
		}
	}
	if len(f.StatusSegments()) != 0 || len(f.DetailTabs(ApplicationKind)) != 0 {
		t.Fatal("disabled: no segment, no tab")
	}
	for _, d := range f.Actions(ApplicationKind) {
		if d.ID == ActionArgoRollback {
			t.Fatal("disabled: no action")
		}
	}
	if err := f.SetPluginEnabled(PluginArgo, true); err != nil {
		t.Fatal(err)
	}
	if pluginState(t, f, PluginArgo) != engine.PluginStopped {
		t.Fatal("enable → Stopped")
	}
	if err := f.GrantPlugin("nope"); err == nil {
		t.Fatal("unknown plugin")
	}
}

func TestPluginLazyStart(t *testing.T) {
	f := pluginFake(0)
	defer f.Close()
	if pluginState(t, f, PluginPolicy) != engine.PluginStopped {
		t.Fatal("company-policy starts on demand")
	}
	r, err := f.RunCommand(context.Background(), CommandPolicyExp, action.Target{})
	if err != nil || r.Output == "" {
		t.Fatalf("export: %v %v", r, err)
	}
	if pluginState(t, f, PluginPolicy) != engine.PluginRunning {
		t.Fatal("running after first use")
	}
	if runs := f.CommandRuns(); len(runs) != 1 || runs[0].ID != CommandPolicyExp {
		t.Fatalf("runs %v", runs)
	}
}

func TestPluginUIEvents(t *testing.T) {
	f := pluginFake(0)
	defer f.Close()
	ch := f.UIEvents()
	if ch == nil {
		t.Fatal("plugins: an event channel")
	}
	src := contrib.Plugin(PluginArgo)
	f.Notify(src, "warn", "drift")
	id := f.RequestConfirm(src, "Rollback?", "", nil, time.Time{})
	f.OpenURL(src, "https://argocd.internal")
	f.WriteClipboard(src, "text")
	want := []engine.UIEventKind{engine.EventNotify, engine.EventConfirm, engine.EventOpenURL, engine.EventClipboard}
	for i, k := range want {
		select {
		case ev := <-ch:
			if ev.Kind != k || ev.Source != src {
				t.Fatalf("event %d: %+v", i, ev)
			}
			if k == engine.EventConfirm && (ev.ID != id || !ev.Deadline.Equal(Epoch.Add(5*time.Minute))) {
				t.Fatalf("confirm %+v", ev)
			}
		case <-time.After(time.Second):
			t.Fatalf("event %d missing", i)
		}
	}
	f.RespondConfirm(id, true)
	if a := f.ConfirmAnswers(); len(a) != 1 || a[0] != (ConfirmAnswer{ID: id, OK: true}) {
		t.Fatalf("answers %v", a)
	}
}

func TestRollbackPlan(t *testing.T) {
	p := RollbackPlan("checkout", true)
	if p.Confirm != action.ConfirmTypeName || p.ConfirmText != "checkout" || p.Preview.Diff == "" {
		t.Fatalf("protected rollback %+v", p)
	}
	if p := RollbackPlan("checkout", false); p.Confirm == action.ConfirmTypeName {
		t.Fatal("unprotected: yes/no")
	}
}
