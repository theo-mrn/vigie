package views

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/keys"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

func testEnv(t *testing.T, f *enginetest.Fake, refresh time.Duration) *Env {
	t.Helper()
	s, err := f.Session()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &Env{
		Engine: f, Theme: theme.MustNew(theme.Dark, colorprofile.TrueColor, true, theme.IconsAuto),
		Keys: keys.Default(), Now: func() time.Time { return enginetest.Epoch }, Session: s,
		Namespace: "payments", Refresh: refresh, Tabs: DefaultTabs(), Ctx: ctx,
	}
}

func podList(t *testing.T, env *Env) *ListView {
	t.Helper()
	k, _ := env.Engine.LookupKind(resource.Pods.ID())
	v := NewListView(env, engine.Query{Kind: k, Namespace: "payments"})
	v.Init()
	t.Cleanup(v.Close)
	return v
}

func cell(v *ListView, row int, col string) string {
	cols := v.Table().Columns()
	rows := v.Table().Rows()
	for i, c := range cols {
		if c.ID == col {
			return rows[row].Cells[i].Text
		}
	}
	return ""
}

// TestStaleSessionDropped checks that a notification of another session is
// ignored and that one of the current session reloads the rows.
func TestStaleSessionDropped(t *testing.T) {
	f := enginetest.New(enginetest.WithNow(enginetest.Epoch))
	env := testEnv(t, f, 0)
	v := podList(t, env)
	first := v.Table().Rows()[0]
	f.SetCell(resource.Pods.ID(), first.UID, "status", render.Cell{Text: "Evicted", Health: render.HealthBad})

	v.Update(changeMsg{view: v.ID(), change: engine.Change{SessionID: env.Session.ID + 1}})
	if got := cell(v, 0, "status"); got == "Evicted" {
		t.Fatal("a stale-session change must not reload")
	}
	v.Update(changeMsg{view: v.ID() + 99, change: engine.Change{SessionID: env.Session.ID}})
	if got := cell(v, 0, "status"); got == "Evicted" {
		t.Fatal("a change for another view must be ignored")
	}
	v.Update(changeMsg{view: v.ID(), change: engine.Change{SessionID: env.Session.ID}})
	if got := cell(v, 0, "status"); got != "Evicted" {
		t.Fatalf("status = %q after a current change", got)
	}
}

// TestStaleSnapshotIgnored: once the engine serves another session, a
// reload must keep the old rows until the root switches.
func TestStaleSnapshotIgnored(t *testing.T) {
	f := enginetest.New(enginetest.WithNow(enginetest.Epoch))
	env := testEnv(t, f, 0)
	v := podList(t, env)
	n := v.Table().Total()
	if _, err := f.SwitchContext(context.Background(), enginetest.ContextProd); err != nil {
		t.Fatal(err)
	}
	v.reload()
	if v.Table().Total() != n {
		t.Fatalf("rows replaced by another session's snapshot: %d → %d", n, v.Table().Total())
	}
}

// TestThrottle checks that bursts of changes are coalesced into one
// scheduled refresh.
func TestThrottle(t *testing.T) {
	f := enginetest.New(enginetest.WithNow(enginetest.Epoch))
	env := testEnv(t, f, time.Hour)
	v := podList(t, env)
	first := v.Table().Rows()[0]
	f.SetCell(resource.Pods.ID(), first.UID, "status", render.Cell{Text: "Evicted"})
	for range 5 {
		v.Update(changeMsg{view: v.ID(), change: engine.Change{SessionID: env.Session.ID}})
	}
	if !v.pending {
		t.Fatal("a refresh must be scheduled")
	}
	if cell(v, 0, "status") == "Evicted" {
		t.Fatal("throttled: no reload before the interval")
	}
	v.Update(refreshMsg{view: v.ID()})
	if v.pending || cell(v, 0, "status") != "Evicted" {
		t.Fatal("the scheduled refresh must reload")
	}
}

func TestSubscriptionLifecycle(t *testing.T) {
	f := enginetest.New(enginetest.WithNow(enginetest.Epoch))
	env := testEnv(t, f, 0)
	k, _ := f.LookupKind(resource.Pods.ID())
	v := NewListView(env, engine.Query{Kind: k, Namespace: "payments"})
	v.Init()
	if f.SubscriberCount(k.ID()) != 1 {
		t.Fatalf("subscribers = %d", f.SubscriberCount(k.ID()))
	}
	wait := v.wait()
	v.Close()
	if f.SubscriberCount(k.ID()) != 0 {
		t.Fatal("close must unsubscribe")
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- wait() }()
	select {
	case msg := <-done:
		if msg != nil {
			t.Fatalf("wait after close returned %#v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("wait command leaked after close")
	}
}

func TestStates(t *testing.T) {
	f := enginetest.New(enginetest.WithNow(enginetest.Epoch))
	env := testEnv(t, f, 0)
	for _, tc := range []struct {
		kind, want string
		busy       bool
	}{
		{"clusterroles.rbac.authorization.k8s.io", "Forbidden", false},
		{"persistentvolumes", "Loading", true},
	} {
		k, ok := f.LookupKind(tc.kind)
		if !ok {
			t.Fatalf("no kind %s", tc.kind)
		}
		v := NewListView(env, engine.Query{Kind: k})
		v.Init()
		if out := v.View(100, 20); !strings.Contains(out, tc.want) {
			t.Errorf("%s: view lacks %q", tc.kind, tc.want)
		}
		if v.Busy() != tc.busy {
			t.Errorf("%s: busy = %v", tc.kind, v.Busy())
		}
		v.Close()
	}
	f.SetListError(resource.Pods.ID(), context.DeadlineExceeded)
	v := podList(t, env)
	if out := v.View(100, 20); !strings.Contains(out, "deadline exceeded") {
		t.Error("list error not shown")
	}
}

func TestEnterAndEsc(t *testing.T) {
	f := enginetest.New(enginetest.WithNow(enginetest.Epoch))
	env := testEnv(t, f, 0)
	v := podList(t, env)
	v.View(120, 30)
	_, cmd := v.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("enter on a pod must open its containers")
	}
	if _, ok := cmd().(msgs.OpenContainers); !ok {
		t.Fatalf("enter → %#v", cmd())
	}
	_, cmd = v.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if _, ok := cmd().(msgs.Pop); !ok {
		t.Fatalf("esc → %#v", cmd())
	}

	dk, _ := f.LookupKind("deployments.apps")
	d := NewListView(env, engine.Query{Kind: dk, Namespace: "payments"})
	d.Init()
	defer d.Close()
	_, cmd = d.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	oq, ok := cmd().(msgs.OpenQuery)
	if !ok || oq.Query.Kind.ID() != resource.Pods.ID() || oq.Query.LabelSelector == "" {
		t.Fatalf("enter on a deployment → %#v", cmd())
	}
}

func TestFilterCapturesKeys(t *testing.T) {
	f := enginetest.New(enginetest.WithNow(enginetest.Epoch))
	env := testEnv(t, f, 0)
	v := podList(t, env)
	v.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	if !v.Capturing() {
		t.Fatal("/ must start filtering")
	}
	for _, r := range "crash" {
		v.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	if v.Table().Len() != 1 {
		t.Fatalf("filter crash → %d rows", v.Table().Len())
	}
	v.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if v.Capturing() || v.Table().Filter() != "crash" {
		t.Fatal("enter keeps the filter and stops capturing")
	}
	v.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if v.Table().Filter() != "" {
		t.Fatal("esc clears the filter first")
	}
}
