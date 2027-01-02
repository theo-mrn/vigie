package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// misbehaving returns an instance of the misbehave helper in a mode, with
// a hostile environment (kube credentials and tokens to filter out).
func (e *env) misbehaving(t *testing.T, mode string, granted ...string) *Instance {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "misbehave")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mode"), []byte(mode), 0o600); err != nil {
		t.Fatal(err)
	}
	m := parseManifest(t, "misbehave", granted...)
	environ := append(os.Environ(), "KUBECONFIG=/home/me/.kube/config", "KUBERNETES_SERVICE_HOST=10.0.0.1",
		"GITHUB_TOKEN=ghp_secret", "AWS_SECRET_ACCESS_KEY=aws_secret")
	in, err := NewInstance(Config{
		Manifest: m, Granted: granted, Launcher: ExecLauncher{Path: misbehaveBin, Dir: dir}, Shared: e.shared,
		Env: FilterEnv(environ, EnvOptions{Plugin: m.Name, VigieVersion: "0.6.0"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(in.Close)
	return in
}

func compute(ctx context.Context, in *Instance) (protocol.ColumnsComputeResult, error) {
	var res protocol.ColumnsComputeResult
	err := in.Call(ctx, protocol.MethodColumnsCompute, "misbehave.col", protocol.ColumnsComputeParams{
		Column: "misbehave.col", Context: "alpha", Kind: "pods",
		Objects: []protocol.Object{{Ref: protocol.Ref{Kind: "pods", Namespace: "default", Name: "web", UID: "u1"}, ResourceVersion: "1"}},
	}, &res)
	return res, err
}

// alive checks Vigie's side still works: the env's other plugin answers.
func stateOf(in *Instance) State {
	s, _, _ := in.Status()
	return s
}

func TestSupervisorEnvAndLifecycle(t *testing.T) {
	e := newEnv(t)
	in := e.misbehaving(t, "ok")
	if stateOf(in) != StateStopped {
		t.Fatal("started before first use")
	}
	res, err := compute(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	cell := res.Values["u1"].Text
	for _, want := range []string{"VIGIE_PLUGIN=misbehave", "VIGIE_VERSION=0.6.0", "HOME=set", "PATH=set", "cwd=misbehave"} {
		if !strings.Contains(cell, want) {
			t.Errorf("env report %q lacks %q", cell, want)
		}
	}
	for _, leak := range []string{"KUBECONFIG", "KUBERNETES_", "GITHUB_TOKEN", "AWS_SECRET"} {
		if strings.Contains(cell, leak) {
			t.Errorf("env report %q leaks %s", cell, leak)
		}
	}
	if stateOf(in) != StateRunning {
		t.Fatalf("state = %v", stateOf(in))
	}
	caps, ok := in.Capabilities()
	if !ok || !slices.Equal(caps.Columns, []string{"misbehave.col"}) || len(caps.Actions) != 0 {
		t.Fatalf("capabilities = %+v (declared action not served must be dropped)", caps)
	}
	if err := in.Call(t.Context(), protocol.MethodActionPreview, "test.act", protocol.ActionParams{Action: "test.act"}, nil); codeOf(err) != protocol.CodeMethodNotFound {
		t.Fatalf("unserved action: %v", err)
	}
	in.Stop()
	if stateOf(in) != StateStopped {
		t.Fatalf("after Stop: %v", stateOf(in))
	}
	if _, err := compute(t.Context(), in); err != nil { // lazily restarted
		t.Fatal(err)
	}
	if _, _, crashes := in.Status(); crashes != 0 {
		t.Fatalf("a clean stop counted as a crash: %d", crashes)
	}
}

func TestFilterEnvKubeconfigPermission(t *testing.T) {
	environ := []string{"PATH=/bin", "KUBECONFIG=/a", "KUBERNETES_PORT=1", "LANG=C", "TZ=UTC", "LC_ALL=C", "SECRET_TOKEN=x", "HOME=/h"}
	got := FilterEnv(environ, EnvOptions{Plugin: "p", VigieVersion: "1.0.0"})
	for _, kv := range got {
		if strings.HasPrefix(kv, "KUBE") || strings.HasPrefix(kv, "SECRET") {
			t.Fatalf("leaked %s", kv)
		}
	}
	for _, want := range []string{"PATH=/bin", "LANG=C", "TZ=UTC", "LC_ALL=C", "HOME=/h", "VIGIE_PLUGIN=p"} {
		if !slices.Contains(got, want) {
			t.Fatalf("missing %s in %v", want, got)
		}
	}
	got = FilterEnv(environ, EnvOptions{Plugin: "p", Kubeconfig: "/explicit"})
	if !slices.Contains(got, "KUBECONFIG=/explicit") || slices.Contains(got, "KUBECONFIG=/a") {
		t.Fatalf("kubeconfig permission: %v", got)
	}
}

// TestMisbehaviour drives the helper through every failure: Vigie must
// stay up, answer with protocol errors, and supervise the plugin.
func TestSilent(t *testing.T) {
	began := time.Now()
	for d, want := range map[time.Duration]bool{-time.Second: true, 0: true, time.Nanosecond: false} {
		if got := silent(began.Add(d), began); got != want {
			t.Errorf("last message %v after the call began: silent = %v", d, got)
		}
	}
}

func TestMisbehaviour(t *testing.T) {
	t.Run("crash in hook: restart with backoff, disabled after 3 crashes", func(t *testing.T) {
		e := newEnv(t)
		in := e.misbehaving(t, "crash-hook")
		for i := 1; i <= MaxCrashes; i++ {
			if _, err := compute(t.Context(), in); err == nil {
				t.Fatal("crashing hook succeeded")
			}
			waitFor(t, "crash recorded", func() bool { _, _, n := in.Status(); return n == i })
			ev := e.b.nextEvent(t, EventNotify)
			if ev.Plugin != "misbehave" || !strings.Contains(ev.Message, "stopped") {
				t.Fatalf("toast = %+v", ev)
			}
			if i < MaxCrashes {
				_, err := compute(t.Context(), in)
				var perr *protocol.Error
				if codeOf(err) != protocol.CodeUnavailable || !asErr(err, &perr) || perr.Data == nil || perr.Data.RetryAfterMs <= 0 {
					t.Fatalf("during backoff: %v", err)
				}
				time.Sleep(time.Duration(perr.Data.RetryAfterMs+50) * time.Millisecond)
			}
		}
		if stateOf(in) != StateCrashed {
			t.Fatalf("state = %v", stateOf(in))
		}
		if _, err := compute(t.Context(), in); codeOf(err) != protocol.CodeUnavailable {
			t.Fatalf("crashed plugin called: %v", err)
		}
		in.Reset()
		if stateOf(in) != StateStopped {
			t.Fatalf("after reset: %v", stateOf(in))
		}
	})
	t.Run("goroutine panic", func(t *testing.T) {
		e := newEnv(t)
		in := e.misbehaving(t, "panic-hook")
		if _, err := compute(t.Context(), in); err == nil {
			t.Fatal("panicking plugin answered")
		}
		waitFor(t, "crash", func() bool { _, _, n := in.Status(); return n == 1 })
		if logs := strings.Join(in.Logs(200), "\n"); !strings.Contains(logs, "misbehave: boom") {
			t.Fatalf("panic not captured in logs:\n%s", logs)
		}
	})
	t.Run("hang: timeouts, killed after 5 in a row", func(t *testing.T) {
		e := newEnv(t)
		e.shared.limits.TimeoutsMs[protocol.MethodColumnsCompute] = 100
		in := e.misbehaving(t, "hang")
		for i := 0; i < MaxConsecutiveTimeouts; i++ {
			start := time.Now()
			_, err := compute(t.Context(), in)
			if codeOf(err) != protocol.CodeTimeout {
				t.Fatalf("call %d: %v", i, err)
			}
			if d := time.Since(start); d > 2*time.Second {
				t.Fatalf("timeout took %v", d)
			}
		}
		waitFor(t, "kill counted as crash", func() bool { _, _, n := in.Status(); return n == 1 })
	})
	t.Run("busy: timeouts, left alone", func(t *testing.T) {
		e := newEnv(t)
		e.shared.limits.TimeoutsMs[protocol.MethodColumnsCompute] = 100
		in := e.misbehaving(t, "busy")
		for i := range 2 * MaxConsecutiveTimeouts {
			if _, err := compute(t.Context(), in); codeOf(err) != protocol.CodeTimeout {
				t.Fatalf("call %d: %v", i, err)
			}
		}
		if _, _, n := in.Status(); n != 0 || stateOf(in) != StateRunning {
			t.Fatalf("%d crashes, %v", n, stateOf(in))
		}
	})
	t.Run("hang at initialize", func(t *testing.T) {
		e := newEnv(t)
		in := e.misbehaving(t, "hang-init")
		start := time.Now()
		if _, err := compute(t.Context(), in); codeOf(err) != protocol.CodeUnavailable {
			t.Fatalf("err = %v", err)
		}
		if d := time.Since(start); d > protocol.DefaultTimeout(protocol.MethodInitialize)+3*time.Second {
			t.Fatalf("initialize not bounded: %v", d)
		}
		if _, _, n := in.Status(); n != 1 {
			t.Fatalf("crashes = %d", n)
		}
	})
	for _, mode := range []string{"garbage", "oversized", "flood-stdout", "exit-at-start"} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t)
			in := e.misbehaving(t, mode)
			done := make(chan error, 1)
			go func() { _, err := compute(t.Context(), in); done <- err }()
			select {
			case err := <-done:
				if codeOf(err) != protocol.CodeUnavailable {
					t.Fatalf("err = %v", err)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("host blocked by a misbehaving plugin")
			}
			waitFor(t, "crash recorded", func() bool { _, _, n := in.Status(); return n >= 1 })
		})
	}
	t.Run("stderr flood is capped", func(t *testing.T) {
		e := newEnv(t)
		in := e.misbehaving(t, "stderr-flood")
		for i := 0; i < 20; i++ {
			if _, err := compute(t.Context(), in); err != nil {
				t.Fatal(err)
			}
			time.Sleep(50 * time.Millisecond)
		}
		logs := in.Logs(DefaultLogLines)
		if len(logs) > DefaultLogLines {
			t.Fatalf("%d log lines kept", len(logs))
		}
		for _, l := range logs {
			if len(l) > StderrMaxLine+64 {
				t.Fatalf("log line of %d bytes kept", len(l))
			}
		}
		waitFor(t, "drop note", func() bool { return strings.Contains(strings.Join(in.Logs(DefaultLogLines), "\n"), "dropped") })
	})
	t.Run("notify flood is rate-limited", func(t *testing.T) {
		e := newEnv(t)
		e.shared.limits.TimeoutsMs[protocol.MethodColumnsCompute] = 5000
		in := e.misbehaving(t, "notify-flood", "ui:notify")
		if _, err := compute(t.Context(), in); err != nil {
			t.Fatal(err)
		}
		if n := e.b.countEvents(EventNotify); n > protocol.DefaultNotifyBurst+1 {
			t.Fatalf("%d notifications delivered", n)
		}
	})
	t.Run("hostile cells: a clean error, no crash", func(t *testing.T) {
		e := newEnv(t)
		in := e.misbehaving(t, "bad-cells")
		_, err := compute(t.Context(), in)
		if c := codeOf(err); c != 0 && c != protocol.CodeInternalError {
			t.Fatalf("err = %v", err)
		}
		if stateOf(in) != StateRunning {
			t.Fatalf("state = %v", stateOf(in))
		}
	})
}

func asErr(err error, target **protocol.Error) bool {
	return errors.As(err, target)
}
