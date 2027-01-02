package host

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/pkg/sdk"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// TestOnDemand checks that a plugin that starts on demand stops soon after a
// background call, stays after a call made for the user, and that no call is
// lost when it arrives while the plugin stops.
func TestOnDemand(t *testing.T) {
	e := newEnv(t)
	var starts atomic.Int32
	serve := func(ctx context.Context, rwc io.ReadWriteCloser, _ io.Writer) error {
		starts.Add(1)
		p := sdk.New("lazy")
		p.Column("lazy.col", func(sdk.Context, []sdk.Object) (map[string]sdk.Cell, error) { return map[string]sdk.Cell{}, nil })
		p.ProblemDetector("lazy.problems", func(sdk.Context, sdk.ProblemsRequest) ([]sdk.Problem, error) { return nil, nil })
		return p.ServeConn(ctx, rwc)
	}
	m, err := manifest.Parse([]byte(`apiVersion: vigie.dev/v1
name: lazy
version: 0.0.1
protocol: 1
runtime: {type: rpc, entrypoint: ./bin}
activation: {onDemand: true}
contributes:
  columns: [{id: lazy.col, kind: pods, title: LAZY}]
  problemDetectors: [{id: lazy.problems, title: Lazy}]
`))
	if err != nil {
		t.Fatal(err)
	}
	in := e.instance(t, m, nil, InProcessLauncher{Serve: serve}, t.TempDir())
	detect := func() {
		t.Helper()
		var res protocol.ProblemsDetectResult
		if err := in.Call(t.Context(), protocol.MethodProblemsDetect, "lazy.problems", protocol.ProblemsDetectParams{Detector: "lazy.problems", Context: "alpha"}, &res); err != nil {
			t.Fatal(err)
		}
	}
	stopped := func() bool { s, _, _ := in.Status(); return s == StateStopped }

	detect()
	waitFor(t, "stop after a background call", stopped)
	detect()
	in.Rest(t.Context(), 10*time.Second)
	if !stopped() {
		t.Error("Rest returned before the plugin stopped")
	}

	// Calls that race with the end of the process all succeed.
	in.cfg.IdleTimeout = time.Millisecond
	before := starts.Load()
	for i := 0; starts.Load() < before+20; i++ {
		detect()
		time.Sleep(time.Duration(i%4) * time.Millisecond)
	}
	waitFor(t, "stop", stopped)

	// A call that holds the process but is not sent yet keeps it.
	r, err := in.ensure(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if stopped() {
		t.Error("stopped under a call about to be sent")
	}
	in.release(r)
	waitFor(t, "stop after the call", stopped)

	in.cfg.IdleTimeout = DefaultIdleTimeout
	var res protocol.ColumnsComputeResult
	if err := in.Call(t.Context(), protocol.MethodColumnsCompute, "lazy.col", protocol.ColumnsComputeParams{Column: "lazy.col", Context: "alpha", Kind: "pods"}, &res); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2500 * time.Millisecond)
	if stopped() {
		t.Error("stopped while the user looks at its column")
	}
	began := time.Now()
	in.Rest(t.Context(), 10*time.Second)
	if time.Since(began) > time.Second {
		t.Error("Rest waited for a plugin that stays for the user")
	}
	in.mu.Lock()
	if left := time.Until(in.keepUntil); left > onDemandList {
		t.Errorf("kept %v for the cells of a list", left)
	}
	in.mu.Unlock()
	if _, _, crashes := in.Status(); crashes != 0 {
		t.Errorf("%d crashes", crashes)
	}
}
