package host

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/pkg/sdk"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// inproc is an SDK plugin served in-process over the real protocol.
type inproc struct {
	mu       sync.Mutex
	watches  []*sdk.Watch
	events   chan sdk.WatchEvent
	watchErr chan error
}

func (p *inproc) serve(ctx context.Context, rwc io.ReadWriteCloser, stderr io.Writer) error {
	pl := sdk.New("inproc", sdk.WithLogger(slog.New(slog.NewJSONHandler(stderr, nil))))
	pl.Column("misbehave.col", func(ctx sdk.Context, objs []sdk.Object) (map[string]sdk.Cell, error) {
		w, err := ctx.Host().K8sWatch(ctx, "pods", sdk.WatchOptions{Namespace: "default"})
		if err != nil {
			select {
			case p.watchErr <- err:
			default:
			}
			return nil, err
		}
		p.mu.Lock()
		p.watches = append(p.watches, w)
		p.mu.Unlock()
		go func() {
			for ev := range w.Events() {
				p.events <- ev
			}
			select {
			case p.watchErr <- w.Err():
			default:
			}
		}()
		return map[string]sdk.Cell{}, nil
	})
	pl.Action("test.act", sdk.ActionFuncs{
		Preview: func(ctx sdk.Context, t sdk.Target) (sdk.Preview, error) {
			_, err := ctx.Host().K8sPatch(ctx, "pods", "default", t.Objects[0].Name,
				sdk.MergePatch(map[string]any{"metadata": map[string]any{"labels": map[string]string{"acked": "yes"}}}), sdk.WriteOptions{DryRun: true})
			return sdk.Preview{Summary: "ack"}, err
		},
		Run: func(ctx sdk.Context, t sdk.Target) (sdk.Result, error) {
			_, err := ctx.Host().K8sPatch(ctx, "pods", "default", t.Objects[0].Name,
				sdk.MergePatch(map[string]any{"metadata": map[string]any{"labels": map[string]string{"acked": "yes"}}}), sdk.WriteOptions{Reason: "ack"})
			return sdk.Result{Message: "acked"}, err
		},
	})
	return pl.ServeConn(ctx, rwc)
}

func TestInProcessWatchPreviewRun(t *testing.T) {
	e := newEnv(t)
	// The pods informer runs (as when the user looks at pods).
	waitFor(t, "pods synced", func() bool {
		_, st := e.sess.Cache().ListWithStatus(resource.Pods, "")
		return st.Synced
	})
	p := &inproc{events: make(chan sdk.WatchEvent, 64), watchErr: make(chan error, 4)}
	m := parseManifest(t, "inproc", "k8s:read:pods", "k8s:write:pods")
	in := e.instance(t, m, []string{"k8s:read:pods", "k8s:write:pods"}, InProcessLauncher{Serve: p.serve}, t.TempDir())

	// Watch: initial objects, then changes.
	var res protocol.ColumnsComputeResult
	if err := in.Call(t.Context(), protocol.MethodColumnsCompute, "misbehave.col", protocol.ColumnsComputeParams{Column: "misbehave.col", Context: "alpha", Kind: "pods"}, &res); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for len(seen) < 2 {
		ev := <-p.events
		seen[ev.Object.Name] = ev.Type == protocol.EventAdded && ev.Object.HasContent()
	}
	if !seen["web"] || !seen["db"] {
		t.Fatalf("initial events = %v", seen)
	}
	if _, err := e.cl.Kube.CoreV1().Pods("default").Create(t.Context(), testPod("new", nil), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	for ev := range p.events {
		if ev.Object.Name == "new" && ev.Type == protocol.EventAdded {
			break
		}
	}
	// Max watches.
	e.shared.limits.MaxWatches = 1
	in.limits.MaxWatches = 1
	if err := in.Call(t.Context(), protocol.MethodColumnsCompute, "misbehave.col", protocol.ColumnsComputeParams{Column: "misbehave.col", Context: "alpha", Kind: "pods"}, &res); err == nil {
		t.Fatal("second watch accepted over the limit")
	}
	if err := <-p.watchErr; codeOf(err) != protocol.CodeLimitExceeded {
		t.Fatalf("watch limit: %v", err)
	}
	// Context switch closes the watches of the previous context.
	in.ContextChanged(protocol.SessionInfo{Context: "beta"})
	if err := <-p.watchErr; codeOf(err) != protocol.CodeCancelled {
		t.Fatalf("watch after context switch: %v", err)
	}

	// Preview collects the diff of the dry-run write; nothing is written.
	target := protocol.Object{Ref: protocol.Ref{Kind: "pods", Namespace: "default", Name: "web"}}
	res1, err := in.Preview(t.Context(), protocol.ActionParams{Action: "test.act", Context: "alpha", Kind: "pods", Targets: []protocol.Object{target}})
	if err != nil {
		t.Fatal(err)
	}
	pv, diffs := res1.Preview, res1.Diffs
	if len(res1.Writes) != 1 {
		t.Fatalf("previewed writes = %v", res1.Writes)
	}
	if pv.Summary != "ack" || len(diffs) != 1 || !strings.Contains(diffs[0], "+    acked: \"yes\"") {
		t.Fatalf("preview = %+v diffs = %q", pv, diffs)
	}
	got, _ := e.cl.Dynamic.Resource(podsGVR).Namespace("default").Get(t.Context(), "web", getOpts)
	if got.GetLabels()["acked"] != "" {
		t.Fatal("dry run wrote")
	}
	// Run with a token covering the target: no prompt, audited.
	token, release, err := e.shared.NewRunToken(RunScope{Plugin: "inproc", Action: "test.act", Context: "alpha", Writes: true, Targets: []protocol.Ref{target.Ref}})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	var rr protocol.RunResult
	if err := in.Call(t.Context(), protocol.MethodActionRun, "test.act", protocol.ActionParams{Action: "test.act", Context: "alpha", Kind: "pods", Targets: []protocol.Object{target}, RunToken: token}, &rr); err != nil {
		t.Fatal(err)
	}
	if n := e.b.countEvents(EventConfirm); n != 0 {
		t.Fatalf("%d prompts for a covered write", n)
	}
	got, _ = e.cl.Dynamic.Resource(podsGVR).Namespace("default").Get(t.Context(), "web", getOpts)
	if got.GetLabels()["acked"] != "yes" {
		t.Fatal("run did not write")
	}
	au := e.audit.all()
	if len(au) != 1 || au[0].Source != "plugin:inproc" || au[0].Params["reason"] != "ack" {
		t.Fatalf("audit = %+v", au)
	}
}
