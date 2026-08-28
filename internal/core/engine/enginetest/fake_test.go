package enginetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

var _ engine.Engine = (*Fake)(nil)

func pods(t *testing.T, f *Fake) resource.Kind {
	t.Helper()
	k, ok := f.LookupKind(resource.Pods.ID())
	if !ok {
		t.Fatal("no pods kind")
	}
	return k
}

func TestSessionAndSwitch(t *testing.T) {
	f := New()
	s, err := f.Session()
	if err != nil || s.Context != ContextDev {
		t.Fatalf("session %+v %v", s, err)
	}
	p, err := f.SwitchContext(context.Background(), ContextProd)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Protected || p.ID == s.ID {
		t.Fatalf("prod session %+v", p)
	}
	snap := f.List(engine.Query{Kind: pods(t, f), Namespace: "payments"})
	if snap.SessionID != p.ID {
		t.Error("snapshot must carry the new session ID")
	}
	if _, err := f.SwitchContext(context.Background(), "nope"); err == nil {
		t.Error("unknown context must fail")
	}
	slow := New(WithSwitchDelay(time.Hour))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := slow.SwitchContext(ctx, ContextProd); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("switch must honor ctx: %v", err)
	}
}

func TestSubscribeNotifyUnsubscribe(t *testing.T) {
	f := New()
	k := pods(t, f)
	ch, unsub := f.Subscribe(engine.Query{Kind: k, Namespace: "payments"})
	snap := f.List(engine.Query{Kind: k, Namespace: "payments"})
	if !snap.Synced || len(snap.Rows) == 0 {
		t.Fatalf("snapshot %+v", snap)
	}
	for range 3 { // coalesced: never blocks
		f.SetCell(k.ID(), snap.Rows[0].UID, "status", render.Cell{Text: "Evicted"})
	}
	select {
	case c := <-ch:
		if c.SessionID != snap.SessionID {
			t.Errorf("change session %d", c.SessionID)
		}
	case <-time.After(time.Second):
		t.Fatal("no notification")
	}
	if got := f.List(engine.Query{Kind: k, Namespace: "payments"}).Rows[0]; got.Health != render.HealthBad && got.Cells[2].Text != "Evicted" {
		t.Errorf("row not updated: %+v", got)
	}
	unsub()
	if _, ok := <-ch; ok {
		t.Error("unsubscribe must close the channel")
	}
	if f.SubscriberCount(k.ID()) != 0 {
		t.Error("subscriber leaked")
	}
}

func TestQueryFilters(t *testing.T) {
	f := New()
	k := pods(t, f)
	all := f.List(engine.Query{Kind: k, Namespace: engine.AllNamespaces})
	ns := f.List(engine.Query{Kind: k, Namespace: "payments"})
	sel := f.List(engine.Query{Kind: k, Namespace: "payments", LabelSelector: "app=api"})
	if len(all.Rows) <= len(ns.Rows) || len(ns.Rows) <= len(sel.Rows) || len(sel.Rows) != 3 {
		t.Errorf("all=%d ns=%d sel=%d", len(all.Rows), len(ns.Rows), len(sel.Rows))
	}
	dk, _ := f.LookupKind("deployments.apps")
	q, ok := f.Drill(resource.Ref{Kind: dk.ID(), Namespace: "payments", Name: "api"})
	if !ok || q.Kind.ID() != k.ID() || q.LabelSelector != "app=api" {
		t.Errorf("drill %+v %v (from %s)", q, ok, dk.ID())
	}
	cr, _ := f.LookupKind("clusterroles.rbac.authorization.k8s.io")
	if !f.List(engine.Query{Kind: cr}).Forbidden {
		t.Error("clusterroles must be forbidden")
	}
}

func TestPlanModes(t *testing.T) {
	f := New()
	k := pods(t, f)
	ref := f.List(engine.Query{Kind: k, Namespace: "payments"}).Rows[0].Ref(k)
	ctx := context.Background()
	target := action.Target{Context: ContextDev, Kind: k, Refs: []resource.Ref{ref}}

	p, err := f.Plan(ctx, ActionCopyName, target)
	if err != nil || p.Confirm != action.ConfirmNone {
		t.Errorf("copy: %+v %v", p.Confirm, err)
	}
	p, _ = f.Plan(ctx, ActionDelete, target)
	if p.Confirm != action.ConfirmYesNo || p.Preview.Summary == "" {
		t.Errorf("delete dev: %+v", p)
	}
	if _, err := f.SwitchContext(ctx, ContextProd); err != nil {
		t.Fatal(err)
	}
	pk := pods(t, f)
	rows := f.List(engine.Query{Kind: pk, Namespace: "payments"}).Rows
	pt := action.Target{Context: ContextProd, Kind: pk, Refs: []resource.Ref{rows[0].Ref(pk)}}
	p, _ = f.Plan(ctx, ActionDelete, pt)
	if p.Confirm != action.ConfirmTypeName || p.ConfirmText != rows[0].Name {
		t.Errorf("delete prod: %+v", p)
	}
	pt.Refs = append(pt.Refs, rows[1].Ref(pk))
	if p, _ = f.Plan(ctx, ActionDelete, pt); p.Blocked == "" {
		t.Error("bulk delete on prod must be blocked")
	}

	ro := New(WithReadOnly())
	for _, d := range ro.Actions(pods(t, ro)) {
		if d.Writes {
			t.Errorf("read-only lists write action %s", d.ID)
		}
	}
}

func TestExecute(t *testing.T) {
	f := New()
	k := pods(t, f)
	q := engine.Query{Kind: k, Namespace: "payments"}
	rows := f.List(q).Rows
	ctx := context.Background()
	p, _ := f.Plan(ctx, ActionDelete, action.Target{Kind: k, Refs: []resource.Ref{rows[0].Ref(k)}})
	r, err := f.Execute(ctx, p)
	if err != nil || r.Message == "" {
		t.Fatalf("delete: %+v %v", r, err)
	}
	if len(f.List(q).Rows) != len(rows)-1 {
		t.Error("delete must remove the row")
	}
	p, _ = f.Plan(ctx, ActionShell, action.Target{Kind: k, Refs: []resource.Ref{rows[1].Ref(k)}})
	r, _ = f.Execute(ctx, p)
	if r.Terminal == nil || r.Then == nil {
		t.Fatal("shell must hand over the terminal")
	}
	if err := r.Terminal.Run(); err != nil {
		t.Fatal(err)
	}
	if after, err := r.Then(ctx, nil); err != nil || after.Message == "" {
		t.Errorf("then: %+v %v", after, err)
	}
	if len(f.Executed()) != 2 {
		t.Errorf("executed %d", len(f.Executed()))
	}
}

func TestLargeDataset(t *testing.T) {
	rows := GeneratePods(10000, Epoch)
	if len(rows) != 10000 {
		t.Fatalf("%d rows", len(rows))
	}
	f := NewLarge(10000, Epoch)
	if n := len(f.List(engine.Query{Kind: pods(t, f), Namespace: engine.AllNamespaces}).Rows); n < 10000 {
		t.Errorf("large fake lists %d pods", n)
	}
}
