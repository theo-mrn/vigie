package action

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/internal/core/audit"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// memAudit is an in-memory audit.Logger.
type memAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
	err     error
}

func (m *memAudit) Record(_ context.Context, e audit.Entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	m.entries = append(m.entries, e)
	return nil
}

func (m *memAudit) all() []audit.Entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]audit.Entry(nil), m.entries...)
}

func (m *memAudit) last(t *testing.T) audit.Entry {
	t.Helper()
	all := m.all()
	if len(all) == 0 {
		t.Fatal("no audit entry")
	}
	return all[len(all)-1]
}

// policy is a mutable per-context guard.
type policy struct {
	mu     sync.Mutex
	guards map[string]Guard
}

func (p *policy) set(ctx string, g Guard) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.guards == nil {
		p.guards = map[string]Guard{}
	}
	p.guards[ctx] = g
}

func (p *policy) guard(ctx string) Guard {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.guards[ctx]
}

type harness struct {
	reg    Registry
	audit  *memAudit
	policy *policy
	exec   Executor
	now    time.Time
}

func newHarness(t *testing.T, globalRO bool, actions ...*fakeAction) *harness {
	t.Helper()
	h := &harness{reg: NewRegistry(), audit: &memAudit{}, policy: &policy{}}
	h.now = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	var tick atomic.Int64
	for _, a := range actions {
		if err := h.reg.Register(a); err != nil {
			t.Fatal(err)
		}
	}
	h.exec = NewExecutor(h.reg, ExecutorOptions{
		Guard:          h.policy.guard,
		GlobalReadOnly: globalRO,
		Audit:          h.audit,
		Session:        func(ctx string) (string, string) { return "cluster-of-" + ctx, "user@" + ctx },
		Clock:          func() time.Time { return h.now.Add(time.Duration(tick.Add(1)) * 5 * time.Millisecond) },
	})
	return h
}

func pods(names ...string) []resource.Ref {
	out := make([]resource.Ref, len(names))
	for i, n := range names {
		out[i] = resource.Ref{Kind: "pods", Namespace: "web", Name: n}
	}
	return out
}

func podTarget(ctx string, names ...string) Target {
	return Target{Context: ctx, Kind: resource.Pods, Refs: pods(names...)}
}

func TestPlanGuardRails(t *testing.T) {
	type flags struct{ writes, destructive, multi bool }
	tests := []struct {
		name     string
		flags    flags
		guard    Guard
		globalRO bool
		refs     []string
		blocked  string
		confirm  ConfirmMode
		text     string
	}{
		{"read action", flags{}, Guard{}, false, []string{"a"}, "", ConfirmNone, ""},
		{"read action, global read-only", flags{}, Guard{}, true, []string{"a"}, "", ConfirmNone, ""},
		{"read action, context read-only", flags{}, Guard{ReadOnly: true}, false, []string{"a"}, "", ConfirmNone, ""},
		{"read action, protected", flags{multi: true}, Guard{Protected: true}, false, []string{"a", "b"}, "", ConfirmNone, ""},
		{"write", flags{writes: true}, Guard{}, false, []string{"a"}, "", ConfirmYesNo, ""},
		{"destructive", flags{destructive: true}, Guard{}, false, []string{"a"}, "", ConfirmYesNo, ""},
		{"write, global read-only", flags{writes: true}, Guard{}, true, []string{"a"}, BlockedReadOnly, ConfirmYesNo, ""},
		{"destructive without Writes, global read-only", flags{destructive: true}, Guard{}, true, []string{"a"}, BlockedReadOnly, ConfirmYesNo, ""},
		{"write, context read-only", flags{writes: true}, Guard{ReadOnly: true}, false, []string{"a"}, BlockedContextReadOnly, ConfirmYesNo, ""},
		{"write, protected", flags{writes: true}, Guard{Protected: true}, false, []string{"a"}, "", ConfirmTypeName, "a"},
		{"destructive, protected", flags{writes: true, destructive: true}, Guard{Protected: true}, false, []string{"api-1"}, "", ConfirmTypeName, "api-1"},
		{"bulk destructive, unprotected", flags{writes: true, destructive: true, multi: true}, Guard{}, false, []string{"a", "b"}, "", ConfirmYesNo, ""},
		{"bulk destructive, protected", flags{writes: true, destructive: true, multi: true}, Guard{Protected: true}, false, []string{"a", "b"}, BlockedBulkProtected, ConfirmTypeName, "prod"},
		{"bulk write (not destructive), protected", flags{writes: true, multi: true}, Guard{Protected: true}, false, []string{"a", "b"}, "", ConfirmTypeName, "prod"},
		{"write, protected and read-only", flags{writes: true}, Guard{Protected: true, ReadOnly: true}, false, []string{"a"}, BlockedContextReadOnly, ConfirmTypeName, "a"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &fakeAction{desc: Descriptor{ID: "x", Writes: tt.flags.writes, Destructive: tt.flags.destructive, Multi: tt.flags.multi}}
			h := newHarness(t, tt.globalRO, a)
			h.policy.set("prod", tt.guard)
			p, err := h.exec.Plan(context.Background(), "x", podTarget("prod", tt.refs...))
			if err != nil {
				t.Fatal(err)
			}
			if p.Blocked != tt.blocked || p.Confirm != tt.confirm || p.ConfirmText != tt.text {
				t.Fatalf("plan = {blocked %q confirm %d text %q}, want {%q %d %q}", p.Blocked, p.Confirm, p.ConfirmText, tt.blocked, tt.confirm, tt.text)
			}
			wantPreview := int32(1)
			if tt.blocked != "" {
				wantPreview = 0
			}
			if got := a.previews.Load(); got != wantPreview {
				t.Fatalf("Preview called %d times, want %d", got, wantPreview)
			}
			if tt.blocked == "" && p.Preview.Summary == "" {
				t.Fatal("missing preview")
			}
			if a.runs.Load() != 0 || len(h.audit.all()) != 0 {
				t.Fatal("Plan must never run nor audit")
			}

			// Executing the plan as returned: blocked plans are refused (and
			// audited when they write), the others run.
			_, err = h.exec.Execute(context.Background(), p)
			writes := tt.flags.writes || tt.flags.destructive
			switch {
			case tt.blocked != "":
				if !errors.Is(err, ErrBlocked) || a.runs.Load() != 0 {
					t.Fatalf("blocked plan executed: err=%v runs=%d", err, a.runs.Load())
				}
				if writes && h.audit.last(t).Result != audit.ResultBlocked {
					t.Fatal("blocked write not audited as blocked")
				}
			default:
				if err != nil || a.runs.Load() != 1 {
					t.Fatalf("err=%v runs=%d", err, a.runs.Load())
				}
				if n := len(h.audit.all()); (n == 1) != writes {
					t.Fatalf("%d audit entries for writes=%v", n, writes)
				}
			}
		})
	}
}

func TestPlanValidation(t *testing.T) {
	scale := &fakeAction{
		desc:  Descriptor{ID: "deploy.scale", Writes: true, Params: []Param{{Name: "replicas"}, {Name: "reason", Default: "manual"}}},
		kinds: []string{"deployments.apps"},
	}
	del := &fakeAction{desc: Descriptor{ID: "pod.delete", Writes: true, Destructive: true}, kinds: []string{"pods"}}
	node := &fakeAction{desc: Descriptor{ID: "node.cordon", Writes: true}, kinds: []string{"nodes"}}
	h := newHarness(t, false, scale, del, node)
	dep := func(params map[string]string) Target {
		return Target{Context: "c", Kind: resource.Deployments, Params: params,
			Refs: []resource.Ref{{Kind: "deployments.apps", Namespace: "web", Name: "api"}}}
	}
	tests := []struct {
		name string
		id   string
		t    Target
		want error
		msg  string
	}{
		{"unknown action", "nope", podTarget("c", "a"), ErrUnknownAction, ""},
		{"not applicable", "pod.delete", dep(nil), ErrNotApplicable, ""},
		{"no context", "pod.delete", podTarget("", "a"), ErrInvalidTarget, "no context"},
		{"no refs", "pod.delete", podTarget("c"), ErrInvalidTarget, "no object"},
		{"multi not allowed", "pod.delete", podTarget("c", "a", "b"), ErrInvalidTarget, "multi-selection"},
		{"empty name", "pod.delete", podTarget("c", ""), ErrInvalidTarget, "no name"},
		{"ref kind mismatch", "pod.delete", Target{Context: "c", Kind: resource.Pods, Refs: []resource.Ref{{Kind: "secrets", Namespace: "web", Name: "s"}}}, ErrInvalidTarget, "is not a pods"},
		{"namespaced without namespace", "pod.delete", Target{Context: "c", Kind: resource.Pods, Refs: []resource.Ref{{Name: "a"}}}, ErrInvalidTarget, "no namespace"},
		{"missing param", "deploy.scale", dep(nil), ErrInvalidTarget, `missing parameter "replicas"`},
		{"empty param", "deploy.scale", dep(map[string]string{"replicas": ""}), ErrInvalidTarget, `missing parameter "replicas"`},
		{"unknown param", "deploy.scale", dep(map[string]string{"replicas": "2", "force": "true"}), ErrInvalidTarget, `unknown parameter "force"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := h.exec.Plan(context.Background(), tt.id, tt.t)
			if !errors.Is(err, tt.want) || !strings.Contains(fmt.Sprint(err), tt.msg) {
				t.Fatalf("err = %v, want %v containing %q", err, tt.want, tt.msg)
			}
		})
	}

	// Defaults are filled, ref kinds completed, cluster-scoped refs accepted.
	p, err := h.exec.Plan(context.Background(), "deploy.scale", dep(map[string]string{"replicas": "3"}))
	if err != nil {
		t.Fatal(err)
	}
	if p.Target.Params["replicas"] != "3" || p.Target.Params["reason"] != "manual" {
		t.Fatalf("params = %v", p.Target.Params)
	}
	p, err = h.exec.Plan(context.Background(), "node.cordon", Target{Context: "c", Kind: resource.Nodes, Refs: []resource.Ref{{Name: "n1"}}})
	if err != nil {
		t.Fatal(err)
	}
	if p.Target.Refs[0].Kind != "nodes" || p.Action.ID != "node.cordon" {
		t.Fatalf("plan = %+v", p)
	}
	if len(h.audit.all()) != 0 {
		t.Fatal("Plan audited")
	}
}

func TestPlanPreviewTimeoutAndErrors(t *testing.T) {
	slow := &fakeAction{desc: Descriptor{ID: "slow", Writes: true}, previewFn: func(ctx context.Context, _ Target) (Preview, error) {
		<-ctx.Done()
		return Preview{}, ctx.Err()
	}}
	broken := &fakeAction{desc: Descriptor{ID: "broken"}, previewFn: func(context.Context, Target) (Preview, error) {
		panic("boom")
	}}
	reg := NewRegistry()
	_ = reg.Register(slow)
	_ = reg.Register(broken)
	exec := NewExecutor(reg, ExecutorOptions{PreviewTimeout: 20 * time.Millisecond})
	if _, err := exec.Plan(context.Background(), "slow", podTarget("c", "a")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if _, err := exec.Plan(context.Background(), "broken", podTarget("c", "a")); !errors.Is(err, ErrPanic) {
		t.Fatalf("err = %v", err)
	}
}

func TestExecuteAuditsWrites(t *testing.T) {
	del := &fakeAction{desc: Descriptor{
		ID: "argo.sync", Title: "Sync app", Writes: true, Source: contrib.Plugin("argo"),
		Params: []Param{{Name: "token"}, {Name: "prune"}},
	}}
	h := newHarness(t, false, del)
	tgt := podTarget("dev", "a")
	tgt.Params = map[string]string{"token": "s3cr3t", "prune": "true"}
	p, err := h.exec.Plan(context.Background(), "argo.sync", tgt)
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.exec.Execute(context.Background(), p)
	if err != nil || res.Message != "done" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e := h.audit.last(t)
	want := audit.Entry{
		Time: h.now.Add(5 * time.Millisecond), K8sUser: "user@dev", Context: "dev", Cluster: "cluster-of-dev",
		ActionID: "argo.sync", Title: "Sync app", Source: "plugin:argo", Targets: pods("a"),
		Params: map[string]string{"token": audit.Redacted, "prune": "true"}, Result: audit.ResultOK, DurationMS: 5,
	}
	e.Version = ""
	if fmt.Sprint(e) != fmt.Sprint(want) {
		t.Fatalf("entry\n got %+v\nwant %+v", e, want)
	}
	if got := del.lastTarget().Params["token"]; got != "s3cr3t" {
		t.Fatalf("action must receive the real param, got %q", got)
	}
}

func TestExecuteOutcomes(t *testing.T) {
	errBoom := errors.New("boom")
	tests := []struct {
		name   string
		run    func(context.Context, Target) (Result, error)
		cancel bool
		want   audit.Result
		errIs  error
	}{
		{"ok", nil, false, audit.ResultOK, nil},
		{"error", func(context.Context, Target) (Result, error) { return Result{}, errBoom }, false, audit.ResultError, errBoom},
		{"cancelled while running", func(ctx context.Context, _ Target) (Result, error) {
			return Result{}, fmt.Errorf("wrapped: %w", context.Canceled)
		}, false, audit.ResultCancelled, context.Canceled},
		{"cancelled before running", nil, true, audit.ResultCancelled, context.Canceled},
		{"panic", func(context.Context, Target) (Result, error) { panic("kaboom") }, false, audit.ResultError, ErrPanic},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &fakeAction{desc: Descriptor{ID: "w", Writes: true}, runFn: tt.run}
			h := newHarness(t, false, a)
			p, err := h.exec.Plan(context.Background(), "w", podTarget("c", "a"))
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			if tt.cancel {
				cancel()
			}
			defer cancel()
			_, err = h.exec.Execute(ctx, p)
			if tt.errIs == nil && err != nil || tt.errIs != nil && !errors.Is(err, tt.errIs) {
				t.Fatalf("err = %v, want %v", err, tt.errIs)
			}
			e := h.audit.last(t)
			if e.Result != tt.want {
				t.Fatalf("audit result %q, want %q", e.Result, tt.want)
			}
			if (tt.errIs != nil) != (e.Error != "") {
				t.Fatalf("audit error %q", e.Error)
			}
			if tt.cancel && a.runs.Load() != 0 {
				t.Fatal("ran with a cancelled context")
			}
		})
	}
}

func TestExecuteRejectsTamperedPlans(t *testing.T) {
	newActions := func() (*fakeAction, *fakeAction, *fakeAction) {
		return &fakeAction{desc: Descriptor{ID: "pod.delete", Writes: true, Destructive: true, Multi: true}, kinds: []string{"pods"}},
			&fakeAction{desc: Descriptor{ID: "copy.name", Multi: true}},
			&fakeAction{desc: Descriptor{ID: "deploy.scale", Writes: true, Params: []Param{{Name: "replicas"}}}, kinds: []string{"deployments.apps"}}
	}
	tests := []struct {
		name string
		// setup returns the plan to execute, possibly after changing the policy.
		setup   func(t *testing.T, h *harness) Plan
		errIs   error
		audited bool // expect a "blocked" audit entry
	}{
		{
			name: "context became read-only after Plan",
			setup: func(t *testing.T, h *harness) Plan {
				p := mustPlan(t, h, "pod.delete", podTarget("c", "a"))
				h.policy.set("c", Guard{ReadOnly: true})
				return p
			},
			errIs: ErrBlocked, audited: true,
		},
		{
			name: "UI cleared Blocked on a read-only context",
			setup: func(t *testing.T, h *harness) Plan {
				h.policy.set("c", Guard{ReadOnly: true})
				p := mustPlan(t, h, "pod.delete", podTarget("c", "a"))
				p.Blocked = ""
				return p
			},
			errIs: ErrBlocked, audited: true,
		},
		{
			name: "UI kept a Blocked plan the policy now allows",
			setup: func(t *testing.T, h *harness) Plan {
				h.policy.set("c", Guard{ReadOnly: true})
				p := mustPlan(t, h, "pod.delete", podTarget("c", "a"))
				h.policy.set("c", Guard{})
				return p
			},
			errIs: ErrBlocked, audited: true,
		},
		{
			name: "confirmation downgraded to none",
			setup: func(t *testing.T, h *harness) Plan {
				p := mustPlan(t, h, "pod.delete", podTarget("c", "a"))
				p.Confirm = ConfirmNone
				return p
			},
			errIs: ErrStalePlan, audited: true,
		},
		{
			name: "descriptor flags rewritten by the UI",
			setup: func(t *testing.T, h *harness) Plan {
				p := mustPlan(t, h, "pod.delete", podTarget("c", "a"))
				p.Action.Writes, p.Action.Destructive, p.Confirm = false, false, ConfirmNone
				return p
			},
			errIs: ErrStalePlan, audited: true,
		},
		{
			name: "context became protected after Plan",
			setup: func(t *testing.T, h *harness) Plan {
				p := mustPlan(t, h, "pod.delete", podTarget("c", "a"))
				h.policy.set("c", Guard{Protected: true})
				return p
			},
			errIs: ErrStalePlan, audited: true,
		},
		{
			name: "confirm text swapped on a protected context",
			setup: func(t *testing.T, h *harness) Plan {
				h.policy.set("c", Guard{Protected: true})
				p := mustPlan(t, h, "pod.delete", podTarget("c", "a"))
				p.Target.Refs = pods("b")
				return p
			},
			errIs: ErrStalePlan, audited: true,
		},
		{
			name: "selection widened to a bulk delete on a protected context",
			setup: func(t *testing.T, h *harness) Plan {
				h.policy.set("c", Guard{Protected: true})
				p := mustPlan(t, h, "pod.delete", podTarget("c", "a"))
				p.Target.Refs = pods("a", "b", "c")
				return p
			},
			errIs: ErrBlocked, audited: true,
		},
		{
			name: "target moved to another (read-only) context",
			setup: func(t *testing.T, h *harness) Plan {
				h.policy.set("prod", Guard{ReadOnly: true})
				p := mustPlan(t, h, "pod.delete", podTarget("dev", "a"))
				p.Target.Context = "prod"
				return p
			},
			errIs: ErrBlocked, audited: true,
		},
		{
			name: "action swapped for a non-applicable kind",
			setup: func(t *testing.T, h *harness) Plan {
				p := mustPlan(t, h, "pod.delete", podTarget("c", "a"))
				p.Target.Kind = resource.Secrets
				p.Target.Refs = []resource.Ref{{Kind: "secrets", Namespace: "web", Name: "s"}}
				return p
			},
			errIs: ErrNotApplicable, audited: true,
		},
		{
			name: "parameter injected",
			setup: func(t *testing.T, h *harness) Plan {
				p := mustPlan(t, h, "deploy.scale", Target{Context: "c", Kind: resource.Deployments,
					Refs: []resource.Ref{{Kind: "deployments.apps", Namespace: "web", Name: "api"}}, Params: map[string]string{"replicas": "2"}})
				p.Target.Params["grace"] = "0"
				return p
			},
			errIs: ErrInvalidTarget, audited: true,
		},
		{
			name: "action ID rewritten to an unknown action",
			setup: func(t *testing.T, h *harness) Plan {
				p := mustPlan(t, h, "pod.delete", podTarget("c", "a"))
				p.Action.ID = "pod.nuke"
				return p
			},
			errIs: ErrUnknownAction, audited: false,
		},
		{
			name: "action unregistered after Plan",
			setup: func(t *testing.T, h *harness) Plan {
				p := mustPlan(t, h, "pod.delete", podTarget("c", "a"))
				h.reg.Unregister("pod.delete")
				return p
			},
			errIs: ErrUnknownAction, audited: false,
		},
		{
			name: "read action ID swapped for a write action",
			setup: func(t *testing.T, h *harness) Plan {
				p := mustPlan(t, h, "copy.name", podTarget("c", "a"))
				p.Action.ID = "pod.delete"
				return p
			},
			errIs: ErrStalePlan, audited: true,
		},
		{
			name: "hand-made plan without Plan",
			setup: func(*testing.T, *harness) Plan {
				return Plan{Action: Descriptor{ID: "pod.delete"}, Target: podTarget("c", "a")}
			},
			errIs: ErrStalePlan, audited: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			del, cp, scale := newActions()
			h := newHarness(t, false, del, cp, scale)
			p := tt.setup(t, h)
			res, err := h.exec.Execute(context.Background(), p)
			if !errors.Is(err, tt.errIs) {
				t.Fatalf("err = %v, want %v", err, tt.errIs)
			}
			if res.Message != "" || res.Then != nil || res.Next != nil || res.Terminal != nil {
				t.Fatalf("refused plan returned %+v", res)
			}
			if del.runs.Load()+cp.runs.Load()+scale.runs.Load() != 0 {
				t.Fatal("a refused plan ran")
			}
			entries := h.audit.all()
			if tt.audited {
				if len(entries) != 1 || entries[0].Result != audit.ResultBlocked || entries[0].Error == "" {
					t.Fatalf("audit = %+v", entries)
				}
			} else if len(entries) != 0 {
				t.Fatalf("unexpected audit %+v", entries)
			}
		})
	}
}

func TestExecuteGlobalReadOnlyRefusesPlansFromElsewhere(t *testing.T) {
	a := &fakeAction{desc: Descriptor{ID: "w", Writes: true}}
	permissive := newHarness(t, false, a)
	p := mustPlan(t, permissive, "w", podTarget("c", "a"))
	strict := newHarness(t, true)
	if err := strict.reg.Register(a); err != nil {
		t.Fatal(err)
	}
	if _, err := strict.exec.Execute(context.Background(), p); !errors.Is(err, ErrBlocked) {
		t.Fatalf("err = %v", err)
	}
	if a.runs.Load() != 0 || strict.audit.last(t).Result != audit.ResultBlocked {
		t.Fatal("global read-only bypassed")
	}
}

func TestExecuteTypeNameConfirmAccepted(t *testing.T) {
	a := &fakeAction{desc: Descriptor{ID: "pod.delete", Writes: true, Destructive: true}}
	h := newHarness(t, false, a)
	h.policy.set("prod", Guard{Protected: true})
	p := mustPlan(t, h, "pod.delete", podTarget("prod", "api-1"))
	if p.Confirm != ConfirmTypeName || p.ConfirmText != "api-1" {
		t.Fatalf("plan %+v", p)
	}
	if _, err := h.exec.Execute(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	// A stronger confirmation than required is fine.
	h.policy.set("prod", Guard{})
	if _, err := h.exec.Execute(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if a.runs.Load() != 2 {
		t.Fatal("runs")
	}
}

func TestThenIsAudited(t *testing.T) {
	var thenCalls atomic.Int32
	errEditor := errors.New("editor failed")
	edit := &fakeAction{desc: Descriptor{ID: "pod.edit", Writes: true}}
	edit.runFn = func(context.Context, Target) (Result, error) {
		return Result{
			Message: "opening editor",
			Then: func(_ context.Context, termErr error) (Result, error) {
				thenCalls.Add(1)
				if termErr != nil {
					return Result{}, termErr
				}
				return Result{
					Message: "edited",
					Then:    func(context.Context, error) (Result, error) { return Result{Message: "nested"}, nil },
				}, nil
			},
		}, nil
	}
	h := newHarness(t, false, edit)
	p := mustPlan(t, h, "pod.edit", podTarget("c", "a"))
	res, err := h.exec.Execute(context.Background(), p)
	if err != nil || res.Then == nil {
		t.Fatalf("res=%+v err=%v", res, err)
	}

	r2, err := res.Then(context.Background(), nil)
	if err != nil || r2.Message != "edited" || r2.Then == nil {
		t.Fatalf("then: %+v %v", r2, err)
	}
	r3, err := r2.Then(context.Background(), nil)
	if err != nil || r3.Message != "nested" {
		t.Fatalf("nested then: %+v %v", r3, err)
	}
	if _, err := res.Then(context.Background(), errEditor); !errors.Is(err, errEditor) {
		t.Fatalf("then error: %v", err)
	}

	entries := h.audit.all()
	want := []struct {
		phase  audit.Phase
		result audit.Result
	}{
		{audit.PhaseRun, audit.ResultOK},
		{audit.PhaseThen, audit.ResultOK},
		{audit.PhaseThen, audit.ResultOK},
		{audit.PhaseThen, audit.ResultError},
	}
	if len(entries) != len(want) {
		t.Fatalf("got %d entries: %+v", len(entries), entries)
	}
	for i, w := range want {
		if entries[i].Phase != w.phase || entries[i].Result != w.result || entries[i].ActionID != "pod.edit" {
			t.Errorf("entry %d = %+v, want %v", i, entries[i], w)
		}
	}

	// The policy changed while the editor was open: the continuation is refused.
	res, err = h.exec.Execute(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	h.policy.set("c", Guard{ReadOnly: true})
	before := thenCalls.Load()
	if _, err := res.Then(context.Background(), nil); !errors.Is(err, ErrBlocked) {
		t.Fatalf("then after read-only: %v", err)
	}
	if thenCalls.Load() != before {
		t.Fatal("continuation ran on a read-only context")
	}
	if e := h.audit.last(t); e.Phase != audit.PhaseThen || e.Result != audit.ResultBlocked {
		t.Fatalf("last entry %+v", e)
	}
}

func TestThenPanicAndCancel(t *testing.T) {
	a := &fakeAction{desc: Descriptor{ID: "exec", Writes: true}}
	a.runFn = func(context.Context, Target) (Result, error) {
		return Result{Then: func(context.Context, error) (Result, error) { panic("then boom") }}, nil
	}
	h := newHarness(t, false, a)
	res, err := h.exec.Execute(context.Background(), mustPlan(t, h, "exec", podTarget("c", "a")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := res.Then(context.Background(), nil); !errors.Is(err, ErrPanic) {
		t.Fatalf("err = %v", err)
	}
	if e := h.audit.last(t); e.Result != audit.ResultError {
		t.Fatalf("entry %+v", e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := res.Then(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if e := h.audit.last(t); e.Result != audit.ResultCancelled {
		t.Fatalf("entry %+v", e)
	}
}

func TestNextPlanIsPreparedAndRevalidated(t *testing.T) {
	apply := &fakeAction{desc: Descriptor{ID: "pod.apply", Writes: true}}
	edit := &fakeAction{desc: Descriptor{ID: "pod.edit"}}
	edit.runFn = func(_ context.Context, tg Target) (Result, error) {
		return Result{Then: func(context.Context, error) (Result, error) {
			// The action hands back a bare follow-up plan: no guard rails set.
			return Result{Next: &Plan{Action: Descriptor{ID: "pod.apply"}, Target: tg, Preview: Preview{Diff: "-a\n+b"}}}, nil
		}}, nil
	}
	ghost := &fakeAction{desc: Descriptor{ID: "ghost"}}
	ghost.runFn = func(_ context.Context, tg Target) (Result, error) {
		return Result{Next: &Plan{Action: Descriptor{ID: "missing"}, Target: tg}}, nil
	}
	h := newHarness(t, false, apply, edit, ghost)
	h.policy.set("prod", Guard{Protected: true})

	res, err := h.exec.Execute(context.Background(), mustPlan(t, h, "pod.edit", podTarget("prod", "api")))
	if err != nil {
		t.Fatal(err)
	}
	r2, err := res.Then(context.Background(), nil)
	if err != nil || r2.Next == nil {
		t.Fatalf("then: %+v %v", r2, err)
	}
	next := *r2.Next
	if next.Confirm != ConfirmTypeName || next.ConfirmText != "api" || next.Preview.Diff != "-a\n+b" || !next.Action.Writes || next.Blocked != "" {
		t.Fatalf("next plan not prepared: %+v", next)
	}
	if apply.runs.Load() != 0 {
		t.Fatal("Next ran without going through Execute")
	}
	if _, err := h.exec.Execute(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	if apply.runs.Load() != 1 {
		t.Fatal("Next did not run")
	}
	// The read-only edit action is not audited; the apply is.
	entries := h.audit.all()
	if len(entries) != 1 || entries[0].ActionID != "pod.apply" {
		t.Fatalf("audit = %+v", entries)
	}

	// A follow-up naming an unknown action comes back blocked.
	res, err = h.exec.Execute(context.Background(), mustPlan(t, h, "ghost", podTarget("dev", "x")))
	if err != nil || res.Next == nil || !strings.Contains(res.Next.Blocked, "unknown action") {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if _, err := h.exec.Execute(context.Background(), *res.Next); !errors.Is(err, ErrUnknownAction) {
		t.Fatalf("err = %v", err)
	}
}

func TestAuditFailureIsReported(t *testing.T) {
	a := &fakeAction{desc: Descriptor{ID: "w", Writes: true}}
	h := newHarness(t, false, a)
	h.audit.err = errors.New("disk full")
	res, err := h.exec.Execute(context.Background(), mustPlan(t, h, "w", podTarget("c", "a")))
	if !errors.Is(err, ErrAudit) || res.Message != "done" || a.runs.Load() != 1 {
		t.Fatalf("res=%+v err=%v runs=%d", res, err, a.runs.Load())
	}
	// Refusals with a broken audit log report both problems.
	h.policy.set("c", Guard{ReadOnly: true})
	p := Plan{Action: Descriptor{ID: "w"}, Target: podTarget("c", "a"), Confirm: ConfirmYesNo}
	if _, err := h.exec.Execute(context.Background(), p); !errors.Is(err, ErrBlocked) || !errors.Is(err, ErrAudit) {
		t.Fatalf("err = %v", err)
	}
}

func TestNilOptions(t *testing.T) {
	reg := NewRegistry()
	a := &fakeAction{desc: Descriptor{ID: "w", Writes: true}}
	_ = reg.Register(a)
	exec := NewExecutor(reg, ExecutorOptions{})
	p, err := exec.Plan(context.Background(), "w", podTarget("c", "a"))
	if err != nil || p.Confirm != ConfirmYesNo {
		t.Fatalf("p=%+v err=%v", p, err)
	}
	if _, err := exec.Execute(context.Background(), p); err != nil {
		t.Fatal(err)
	}
}

func TestGuardFromPolicy(t *testing.T) {
	if GuardFromPolicy(nil) != nil {
		t.Fatal("nil policy")
	}
	g := GuardFromPolicy(func(name string) (map[string]string, bool, bool) {
		return nil, name == "prod", name == "ro"
	})
	if g("prod") != (Guard{Protected: true}) || g("ro") != (Guard{ReadOnly: true}) || g("dev") != (Guard{}) {
		t.Fatal("GuardFromPolicy")
	}
}

func TestExecutorConcurrent(t *testing.T) {
	a := &fakeAction{desc: Descriptor{ID: "w", Writes: true, Destructive: true, Multi: true}}
	h := newHarness(t, false, a)
	var wg sync.WaitGroup
	for w := range 16 {
		wg.Go(func() {
			ctxName := fmt.Sprintf("c%d", w%4)
			for i := range 50 {
				if w == 0 && i%10 == 0 {
					h.policy.set("c1", Guard{ReadOnly: i%20 == 0})
				}
				p, err := h.exec.Plan(context.Background(), "w", podTarget(ctxName, "a"))
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = h.exec.Execute(context.Background(), p)
			}
		})
	}
	wg.Wait()
	if got := len(h.audit.all()); got != 16*50 {
		t.Fatalf("got %d audit entries, want %d (every attempt is audited)", got, 16*50)
	}
}

func mustPlan(t *testing.T, h *harness, id string, tg Target) Plan {
	t.Helper()
	p, err := h.exec.Plan(context.Background(), id, tg)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestWriteIntentBlockedInReadOnly(t *testing.T) {
	edit := &fakeAction{desc: Descriptor{ID: "x.edit", Title: "Edit", WriteIntent: true}}
	tests := []struct {
		name     string
		globalRO bool
		guard    Guard
		blocked  string
	}{
		{"writable", false, Guard{}, ""},
		{"global read-only", true, Guard{}, BlockedReadOnly},
		{"context read-only", false, Guard{ReadOnly: true}, BlockedContextReadOnly},
		{"protected only", false, Guard{Protected: true}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, tt.globalRO, edit)
			h.policy.set("c", tt.guard)
			p, err := h.exec.Plan(context.Background(), "x.edit", podTarget("c", "a"))
			if err != nil {
				t.Fatal(err)
			}
			if p.Blocked != tt.blocked {
				t.Fatalf("Blocked = %q, want %q", p.Blocked, tt.blocked)
			}
			if p.Confirm != ConfirmNone {
				t.Fatalf("Confirm = %v, want none (WriteIntent never asks)", p.Confirm)
			}
		})
	}
}

// previewedAction ties its run to the confirmed preview.
type previewedAction struct {
	fakeAction
	tokens []string
}

func (a *previewedAction) RunPreviewed(_ context.Context, _ Target, token string) (Result, error) {
	a.tokens = append(a.tokens, token)
	return Result{}, nil
}

func TestExecutePassesThePreviewToken(t *testing.T) {
	h := newHarness(t, false)
	a := &previewedAction{fakeAction: fakeAction{desc: Descriptor{ID: "p", Writes: true}}}
	a.previewFn = func(context.Context, Target) (Preview, error) { return Preview{Token: "t1"}, nil }
	if err := h.reg.Register(a); err != nil {
		t.Fatal(err)
	}
	p, err := h.exec.Plan(t.Context(), "p", podTarget("dev", "a"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.exec.Execute(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	p.Preview.Token = "" // nothing previewed: the plain Run
	if _, err := h.exec.Execute(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if len(a.tokens) != 1 || a.tokens[0] != "t1" || a.runs.Load() != 1 {
		t.Fatalf("tokens = %v, plain runs = %d", a.tokens, a.runs.Load())
	}
}
