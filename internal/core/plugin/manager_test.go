package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/plugin/host"
	"github.com/theo-mrn/vigie/internal/core/plugin/plugintest"
	"github.com/theo-mrn/vigie/internal/core/plugin/store"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
)

func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	goleak.VerifyTestMain(m)
}

const manifestTpl = `apiVersion: vigie.dev/v1
name: %s
version: 1.0.0
protocol: 1
%s
runtime:
  type: %s
  entrypoint: ./bin/plugin
permissions: [k8s:read:pods]
contributes:
  columns:
    - {id: %s, kind: pods, title: COL}
  actions:
    - {id: %s, title: Act, kinds: [pods]}
  rules:
    - {id: %s, title: Rule, severity: low, kinds: [pods]}
  commands:
    - {id: %s, title: Cmd}
  statusSegments:
    - {id: %s, title: Seg, refreshSeconds: 5}
`

type ids struct{ col, act, rule, cmd, seg string }

func mkManifest(t *testing.T, name, runtime, vigie string, i ids) *manifest.Manifest {
	t.Helper()
	if vigie != "" {
		vigie = "vigie: \"" + vigie + "\""
	}
	m, err := manifest.Parse(fmt.Appendf(nil, manifestTpl, name, vigie, runtime, i.col, i.act, i.rule, i.cmd, i.seg))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func defaultIDs(name string) ids {
	return ids{col: name + ".col", act: name + ".act", rule: name + ".rule", cmd: name + ".cmd", seg: name + ".seg"}
}

// installed returns an Installed plugin with an existing entrypoint.
func installed(t *testing.T, m *manifest.Manifest, status store.Status, enabled bool) store.Installed {
	t.Helper()
	dir := t.TempDir()
	ep := dir + "/plugin"
	if err := os.WriteFile(ep, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	ins := store.Installed{Name: m.Name, Dir: dir, Manifest: m, Entrypoint: ep, Status: status,
		Lock: store.LockEntry{Version: m.Version, Enabled: enabled}}
	if status == store.StatusOK {
		ins.Lock.Granted = m.Permissions
	}
	return ins
}

type fixture struct {
	st  *plugintest.Store
	b   *plugintest.Backend
	reg action.Registry
	m   *Manager
}

func newFixture(t *testing.T, mutate func(*Options), plugins ...store.Installed) *fixture {
	t.Helper()
	f := &fixture{st: plugintest.NewStore(t.TempDir()), b: plugintest.NewBackend(), reg: action.NewRegistry()}
	for _, p := range plugins {
		f.st.Set(p)
	}
	opts := Options{Store: f.st, Actions: f.reg, Executor: action.NewExecutor(f.reg, action.ExecutorOptions{}), VigieVersion: "0.6.0"}
	if mutate != nil {
		mutate(&opts)
	}
	f.m = New(opts)
	if err := f.m.Attach(f.b); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.m.Close)
	return f
}

func (f *fixture) info(t *testing.T, name string) Info {
	t.Helper()
	for _, in := range f.m.Plugins() {
		if in.Name == name {
			return in
		}
	}
	t.Fatalf("plugin %s not listed", name)
	return Info{}
}

func TestDiscoverStates(t *testing.T) {
	ok := mkManifest(t, "ok", "rpc", "", defaultIDs("ok"))
	cases := []struct {
		name   string
		ins    store.Installed
		opts   func(*Options)
		state  State
		detail string
	}{
		{"enabled and granted", installed(t, ok, store.StatusOK, true), nil, StateStopped, ""},
		{"never granted", func() store.Installed {
			i := installed(t, ok, store.StatusNeedsGrant, false)
			i.NewPerms = []string{"k8s:read:pods"}
			return i
		}(), nil, StateNeedsGrant, "k8s:read:pods"},
		{"files changed", installed(t, ok, store.StatusHashMismatch, true), nil, StateNeedsGrant, "changed"},
		{"invalid manifest", func() store.Installed {
			i := installed(t, ok, store.StatusInvalid, true)
			i.Detail = "bad manifest"
			return i
		}(), nil, StateInvalid, "bad manifest"},
		{"missing binary", installed(t, ok, store.StatusMissingBinary, true), nil, StateInvalid, "executable"},
		{"disabled", installed(t, ok, store.StatusOK, false), nil, StateDisabled, "disabled"},
		{"disabled in config", installed(t, ok, store.StatusOK, true), func(o *Options) { o.Disabled = []string{"ok"} }, StateDisabled, "config.yaml"},
		{"unsigned refused", installed(t, ok, store.StatusOK, true), func(o *Options) { o.RequireSigned = true }, StateInvalid, "unsigned"},
		{"wasm", installed(t, mkManifest(t, "ok", "wasm", "", defaultIDs("ok")), store.StatusOK, true), nil, StateStopped, ""},
		{"incompatible vigie", installed(t, mkManifest(t, "ok", "rpc", ">=9.0.0", defaultIDs("ok")), store.StatusOK, true), nil, StateInvalid, "requires Vigie"},
		{"dev build satisfies any constraint", installed(t, mkManifest(t, "ok", "rpc", ">=9.0.0", defaultIDs("ok")), store.StatusOK, true),
			func(o *Options) { o.VigieVersion = "dev" }, StateStopped, ""},
		{"pre-release satisfies any constraint", installed(t, mkManifest(t, "ok", "rpc", ">=9.0.0", defaultIDs("ok")), store.StatusOK, true),
			func(o *Options) { o.VigieVersion = "0.7.0-rc.1" }, StateStopped, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, c.opts, c.ins)
			in := f.info(t, "ok")
			if in.State != c.state || !strings.Contains(in.StateDetail, c.detail) {
				t.Fatalf("state = %v %q, want %v containing %q", in.State, in.StateDetail, c.state, c.detail)
			}
			_, registered := f.reg.Get("ok.act")
			if registered != (c.state == StateStopped) {
				t.Fatalf("action registered = %v in state %v", registered, c.state)
			}
			if got := len(f.m.Columns("pods")); got != map[bool]int{true: 1, false: 0}[c.state == StateStopped] {
				t.Fatalf("columns = %d in state %v", got, c.state)
			}
			if len(in.Permissions) != 1 || in.Permissions[0].Risk != "low" || in.Permissions[0].Summary == "" {
				t.Fatalf("permissions = %+v", in.Permissions)
			}
		})
	}
}

func TestCollisions(t *testing.T) {
	alpha := mkManifest(t, "alpha", "rpc", "", ids{col: "shared.col", act: "pod.delete", rule: "shared.rule", cmd: "alpha.cmd", seg: "security"})
	beta := mkManifest(t, "beta", "rpc", "", ids{col: "shared.col", act: "beta.act", rule: "shared.rule", cmd: "alpha.cmd", seg: "beta.seg"})
	for _, m := range []*manifest.Manifest{alpha, beta} {
		m.Contributes.ProblemDetectors = []manifest.ProblemDetector{{ID: "shared.failed", Title: "Failed"}}
	}
	f := &fixture{st: plugintest.NewStore(t.TempDir()), b: plugintest.NewBackend(), reg: action.NewRegistry()}
	f.st.Set(installed(t, beta, store.StatusOK, true))
	f.st.Set(installed(t, alpha, store.StatusOK, true))
	if err := f.reg.Register(builtinAction{id: "pod.delete"}); err != nil {
		t.Fatal(err)
	}
	f.b.Reserve(ContribStatusSegments, "", "security")
	f.m = New(Options{Store: f.st, Actions: f.reg, VigieVersion: "0.6.0"})
	if err := f.m.Attach(f.b); err != nil {
		t.Fatal(err)
	}
	defer f.m.Close()

	a, b := f.info(t, "alpha"), f.info(t, "beta")
	for _, want := range []string{`action "pod.delete" refused: the ID is reserved by Vigie`, `status segment "security" refused`} {
		if !strings.Contains(a.StateDetail, want) {
			t.Errorf("alpha detail %q lacks %q", a.StateDetail, want)
		}
	}
	for _, want := range []string{`column "shared.col" refused: already provided by plugin alpha`, `rule "shared.rule"`, `command "alpha.cmd"`, `"shared.failed" refused`} {
		if !strings.Contains(b.StateDetail, want) {
			t.Errorf("beta detail %q lacks %q", b.StateDetail, want)
		}
	}
	if a.Contributions[ContribColumns] != 1 || a.Contributions[ContribActions] != 0 || b.Contributions[ContribColumns] != 0 || b.Contributions[ContribActions] != 1 {
		t.Fatalf("counts alpha=%v beta=%v", a.Contributions, b.Contributions)
	}
	cols := f.m.Columns("pods")
	if len(cols) != 1 || cols[0].Plugin != "alpha" {
		t.Fatalf("columns = %+v", cols)
	}
	if act, _ := f.reg.Get("pod.delete"); act.Descriptor().Source != contrib.Builtin {
		t.Fatal("plugin replaced a built-in action")
	}
	if act, ok := f.reg.Get("beta.act"); !ok || act.Descriptor().Source != contrib.Plugin("beta") {
		t.Fatal("beta action not registered with its source")
	}
	rules, _ := f.m.SecurityFor("alpha-ctx")
	if len(rules) != 1 || rules[0].Source() != contrib.Plugin("alpha") || !rules[0].Applies(resource.Pods) {
		t.Fatalf("rules = %+v", rules)
	}

	// Disabling alpha frees its IDs: beta gets them.
	if err := f.m.Disable("alpha"); err != nil {
		t.Fatal(err)
	}
	if cols := f.m.Columns("pods"); len(cols) != 1 || cols[0].Plugin != "beta" {
		t.Fatalf("after disable: %+v", cols)
	}
	if f.info(t, "alpha").State != StateDisabled {
		t.Fatal("alpha not disabled")
	}
	if err := f.m.Enable("alpha"); err != nil {
		t.Fatal(err)
	}
	if cols := f.m.Columns("pods"); len(cols) != 1 || cols[0].Plugin != "alpha" {
		t.Fatalf("after enable: %+v", cols)
	}
	if changed, _, _ := f.b.Counts(); changed < 3 {
		t.Fatalf("ContributionsChanged called %d times", changed)
	}
}

func TestGrantRegisters(t *testing.T) {
	m := mkManifest(t, "late", "rpc", "", defaultIDs("late"))
	f := newFixture(t, nil, installed(t, m, store.StatusNeedsGrant, false))
	if f.info(t, "late").State != StateNeedsGrant || len(f.m.Commands()) != 0 {
		t.Fatal("registered before the grant")
	}
	if _, ok := f.reg.Get(host.InternalActionID("late", "write")); ok {
		t.Fatal("write actions registered before the grant")
	}
	if err := f.m.Grant("late"); err != nil {
		t.Fatal(err)
	}
	in := f.info(t, "late")
	if in.State != StateStopped || !in.Permissions[0].Granted {
		t.Fatalf("after grant: %+v", in)
	}
	if len(f.m.Commands()) != 1 || len(f.m.Segments()) != 1 || len(f.m.ActionIDs()) != 1 {
		t.Fatal("contributions not registered after the grant")
	}
	if _, ok := f.reg.Get(host.InternalActionID("late", "write")); !ok {
		t.Fatal("write actions not registered")
	}
	if err := f.m.Grant("nope"); err == nil {
		t.Fatal("granted an unknown plugin")
	}
	if err := f.m.Disable("late"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.reg.Get("late.act"); ok {
		t.Fatal("action kept after disable")
	}
	if _, ok := f.reg.Get(host.InternalActionID("late", "write")); ok {
		t.Fatal("write actions kept after disable")
	}
}

func TestUnavailablePluginErrors(t *testing.T) {
	m := mkManifest(t, "ghost", "rpc", "", defaultIDs("ghost"))
	f := newFixture(t, nil, installed(t, m, store.StatusNeedsGrant, false))
	if err := f.m.Call(context.Background(), "ghost", "columns/compute", "ghost.col", nil, nil); err == nil {
		t.Fatal("called a plugin needing a grant")
	}
	if _, err := f.m.RunCommand(context.Background(), "ghost.cmd", action.Target{}); err == nil {
		t.Fatal("ran a command of a plugin needing a grant")
	}
	if err := f.m.Enable("unknown"); err == nil {
		t.Fatal("enabled an unknown plugin")
	}
}

// builtinAction is a built-in action for collision tests.
type builtinAction struct{ id string }

func (a builtinAction) Descriptor() action.Descriptor {
	return action.Descriptor{ID: a.id, Title: a.id, Source: contrib.Builtin}
}
func (builtinAction) Applies(resource.Kind) bool { return true }
func (builtinAction) Preview(context.Context, action.Target) (action.Preview, error) {
	return action.Preview{}, nil
}
func (builtinAction) Run(context.Context, action.Target) (action.Result, error) {
	return action.Result{}, nil
}

func TestSetSettings(t *testing.T) {
	a, b := installed(t, mkManifest(t, "a", "rpc", "", defaultIDs("a")), store.StatusOK, true), installed(t, mkManifest(t, "b", "rpc", "", defaultIDs("b")), store.StatusOK, true)
	f := newFixture(t, func(o *Options) { o.Settings = map[string]json.RawMessage{"a": []byte(`{"x":1}`)} }, a, b)
	inst := func(name string) *host.Instance {
		f.m.mu.RLock()
		defer f.m.mu.RUnlock()
		return f.m.entries[name].inst
	}
	ia, ib := inst("a"), inst("b")
	set := func(s string) {
		t.Helper()
		if err := f.m.SetSettings(map[string]json.RawMessage{"a": []byte(s)}); err != nil {
			t.Fatal(err)
		}
	}
	set(`{"x":1}`)
	if inst("a") != ia {
		t.Error("the same settings must not restart the plugin")
	}
	set(`{"x":2}`)
	if inst("a") == ia || inst("b") != ib {
		t.Error("only the plugin whose settings changed must be restarted")
	}
	if len(f.m.Columns("pods")) != 2 {
		t.Error("the contributions must stay")
	}
}
