package main

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/config"
	"github.com/theo-mrn/vigie/internal/core/engine"
)

func commandIDs(reg action.Registry, ids ...string) map[string]bool {
	out := map[string]bool{}
	for _, id := range ids {
		_, out[id] = reg.Get(id)
	}
	return out
}

// TestConfigReloadReplacesCommands checks that T1 command plugins follow
// the config file: a valid reload swaps them, an invalid one keeps them.
func TestConfigReloadReplacesCommands(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := func(id string) string {
		return "plugins:\n  commands:\n    - id: " + id + "\n      appliesTo: [pods]\n      command: echo\n"
	}
	write(cmd("first"))
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: config.NewLive(cfg), cfgPath: path, actions: action.NewRegistry()}
	var eng atomic.Pointer[engine.Engine]
	a.commands = registerBuiltinActions(a.actions, a.cfg, &eng)
	if got := commandIDs(a.actions, "cmd.first", "pod.shell"); !got["cmd.first"] || !got["pod.shell"] {
		t.Fatalf("initial registration: %v", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errs := make(chan error, 4)
	a.watchConfig(ctx, func(err error) { errs <- err })

	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	write(cmd("second"))
	waitFor("cmd.second", func() bool {
		got := commandIDs(a.actions, "cmd.first", "cmd.second")
		return got["cmd.second"] && !got["cmd.first"]
	})

	write("plugins:\n  commands: [ { id: \"bad id\" } ]\n")
	select {
	case <-errs:
	case <-time.After(10 * time.Second):
		t.Fatal("invalid config not reported")
	}
	if got := commandIDs(a.actions, "cmd.second"); !got["cmd.second"] {
		t.Fatal("an invalid config must keep the previous commands")
	}
}
