package enginetest

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func podRef(t *testing.T, f *Fake, ns, prefix string) resource.Ref {
	t.Helper()
	snap := f.List(engine.Query{Kind: pods(t, f), Namespace: ns})
	for _, r := range snap.Rows {
		if strings.HasPrefix(r.Name, prefix) {
			return resource.Ref{Kind: resource.Pods.ID(), Namespace: r.Namespace, Name: r.Name, UID: r.UID}
		}
	}
	t.Fatalf("no pod %s* in %s", prefix, ns)
	return resource.Ref{}
}

func TestMetricsSeed(t *testing.T) {
	f := New(Deterministic(Epoch)...)
	m, ok := f.Metrics(podRef(t, f, "payments", "worker-"))
	if !ok || len(m.History) != MetricsSamples || m.MemLimitBytes != 256<<20 || m.CPURequestMilli != 100 {
		t.Fatalf("worker metrics: ok=%v %d samples %+v", ok, len(m.History), m)
	}
	if p := m.Current.MemoryBytes * 100 / m.MemLimitBytes; p < 95 {
		t.Fatalf("the leaking worker must be near its memory limit, at %d%%", p)
	}
	if m.History[0].MemoryBytes >= m.Current.MemoryBytes {
		t.Fatal("the worker's memory must grow over the history")
	}
	if len(m.Containers) != 1 {
		t.Fatalf("containers %v", m.Containers)
	}
	// Columns like the engine: after SEC, CPU/MEM always, percentages wide.
	snap := f.List(engine.Query{Kind: pods(t, f), Namespace: "payments"})
	var ids []string
	for _, c := range snap.Columns {
		ids = append(ids, c.ID)
	}
	sec := slices.Index(ids, SecurityColumnID)
	if sec < 0 || ids[sec+1] != MetricsCPUColumnID || ids[sec+2] != MetricsMemColumnID {
		t.Fatalf("metrics columns misplaced: %v", ids)
	}
	for _, c := range snap.Columns {
		if strings.HasPrefix(c.ID, "metrics.") && c.Align != render.AlignRight {
			t.Errorf("%s not right-aligned", c.ID)
		}
		if strings.HasPrefix(c.ID, "metrics.") && strings.Count(c.ID, ".") == 2 && !c.Wide {
			t.Errorf("%s must be wide", c.ID)
		}
	}
	// Pods without usage: "-"; nodes: no request columns.
	if _, ok := f.Metrics(podRef(t, f, "checkout", "cart-")); ok {
		t.Error("a pending pod has no metrics")
	}
	nk, _ := f.LookupKind(resource.Nodes.ID())
	nodes := f.List(engine.Query{Kind: nk})
	for _, c := range nodes.Columns {
		if strings.HasSuffix(c.ID, ".request") {
			t.Errorf("nodes must not have %s", c.ID)
		}
	}
	nm, ok := f.Metrics(resource.Ref{Kind: resource.Nodes.ID(), Name: nodes.Rows[0].Name})
	if !ok || nm.MemLimitBytes == 0 {
		t.Fatal("node metrics carry allocatable in the limit fields")
	}
	f.SetMetricsAvailable(false)
	if _, ok := f.Metrics(podRef(t, f, "payments", "worker-")); ok {
		t.Fatal("unavailable metrics-server")
	}
	if f.MetricsReads() < 4 {
		t.Fatal("reads not counted")
	}
}

func TestMetricsChurn(t *testing.T) {
	f := New(Deterministic(Epoch)...)
	ref := podRef(t, f, "payments", "api-")
	before, _ := f.Metrics(ref)
	f.mu.Lock()
	f.advanceMetricsLocked(f.dataLocked())
	f.mu.Unlock()
	after, _ := f.Metrics(ref)
	if len(after.History) != MetricsSamples || !after.Current.Time.After(before.Current.Time) {
		t.Fatal("churn must append a sample and keep the history bounded")
	}
}

func TestActionParamsResolver(t *testing.T) {
	f := New(Deterministic(Epoch)...)
	ctx := context.Background()
	dk, _ := f.LookupKind("deployments.apps")
	params, err := f.ActionParams(ctx, ActionScale, action.Target{Kind: dk, Refs: []resource.Ref{{Kind: dk.ID(), Namespace: "payments", Name: "api"}}})
	if err != nil || params[0].Default != "3" || !strings.Contains(params[0].Prompt, "currently 3") {
		t.Fatalf("scale: %+v %v", params, err)
	}
	pk := pods(t, f)
	api := podRef(t, f, "payments", "api-")
	params, _ = f.ActionParams(ctx, ActionShell, action.Target{Kind: pk, Refs: []resource.Ref{api}})
	if strings.Join(params[0].Choices, ",") != "api,envoy" {
		t.Fatalf("shell containers: %+v", params)
	}
	params, _ = f.ActionParams(ctx, ActionPortForward, action.Target{Kind: pk, Refs: []resource.Ref{api}})
	var remote action.Param
	for _, p := range params {
		if p.Name == "remotePort" {
			remote = p
		}
	}
	if !slices.Contains(remote.Choices, "8080") || !slices.Contains(remote.Choices, "9901") {
		t.Fatalf("ports: %+v", params)
	}
	sk, _ := f.LookupKind(resource.Secrets.ID())
	secrets := f.List(engine.Query{Kind: sk, Namespace: "payments"})
	sref := resource.Ref{Kind: sk.ID(), Namespace: "payments", Name: secrets.Rows[0].Name}
	params, _ = f.ActionParams(ctx, ActionCopySecret, action.Target{Kind: sk, Refs: []resource.Ref{sref}})
	if len(params[0].Choices) == 0 || params[0].Default != params[0].Choices[0] {
		t.Fatalf("secret keys: %+v", params)
	}
	// The descriptor is not modified.
	for _, d := range f.Actions(pk) {
		if d.ID == ActionShell && len(d.Params[0].Choices) != 0 {
			t.Fatal("ActionParams leaked into the descriptor")
		}
	}
	// Context cancellation is honored with a delay.
	f.SetParamsDelay(1 << 40)
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.ActionParams(cctx, ActionShell, action.Target{Kind: pk, Refs: []resource.Ref{api}}); err == nil {
		t.Fatal("cancelled context must fail")
	}
}

func TestKyvernoFindingsAndBindings(t *testing.T) {
	f := New(Deterministic(Epoch)...)
	var kyverno int
	for _, ns := range []string{"default", "data"} {
		snap := f.List(engine.Query{Kind: pods(t, f), Namespace: ns})
		for _, r := range snap.Rows {
			for _, fd := range f.Findings(resource.Ref{Kind: resource.Pods.ID(), Namespace: r.Namespace, Name: r.Name}) {
				if fd.Source == SourceKyverno {
					kyverno++
				}
			}
		}
	}
	if kyverno == 0 {
		t.Fatal("no Kyverno PolicyReport findings")
	}
	bk, ok := f.LookupKind("clusterrolebindings.rbac.authorization.k8s.io")
	if !ok {
		t.Fatal("no clusterrolebindings kind")
	}
	snap := f.List(engine.Query{Kind: bk})
	var user bool
	for _, r := range snap.Rows {
		d, err := f.Details(resource.Ref{Kind: bk.ID(), Name: r.Name})
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range d.Sections {
			for _, fl := range s.Fields {
				if fl.Link != nil && (fl.Link.Kind == resource.SubjectUser || fl.Link.Kind == resource.SubjectGroup) {
					user = true
				}
			}
		}
	}
	if !user {
		t.Fatal("bindings must link User/Group subjects")
	}
}
