package engine

import (
	"context"
	"errors"
	"testing"

	"k8s.io/client-go/rest"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/action/builtin"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/cluster/clustertest"
)

func TestImpersonationFlow(t *testing.T) {
	if got := NormalizeImpersonateUser("payments/ci"); got != "system:serviceaccount:payments:ci" {
		t.Fatalf("NormalizeImpersonateUser(payments/ci) = %q", got)
	}
	if got := NormalizeImpersonateUser("sa:ops/bot"); got != "system:serviceaccount:ops:bot" {
		t.Fatalf("NormalizeImpersonateUser(sa:ops/bot) = %q", got)
	}
	if got := NormalizeImpersonateUser("alice"); got != "alice" {
		t.Fatalf("NormalizeImpersonateUser(alice) = %q", got)
	}

	var seenImp rest.ImpersonationConfig
	cl := clustertest.NewCluster(secFixtures(), nil)
	kc := clustertest.WriteKubeconfig(t, "alpha")
	eng, err := New(Options{
		Kubeconfig:         kc,
		KubeconfigDiscover: []string{},
		ClientFactory: func(cfg *rest.Config) (cluster.Clients, error) {
			seenImp = cfg.Impersonate
			return cl.Clients(), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	base, err := eng.Session()
	if err != nil || base.ReadOnly || base.Impersonating != "" {
		t.Fatalf("unexpected base session: %+v err=%v", base, err)
	}

	imp, err := eng.Impersonate(t.Context(), "payments/ci", []string{"devs"})
	if err != nil {
		t.Fatal(err)
	}
	if !imp.ReadOnly || imp.Impersonating != "system:serviceaccount:payments:ci" || len(imp.ImpersonateGroups) != 1 || imp.ImpersonateGroups[0] != "devs" {
		t.Fatalf("unexpected impersonated session: %+v", imp)
	}
	if seenImp.UserName != "system:serviceaccount:payments:ci" || len(seenImp.Groups) != 1 || seenImp.Groups[0] != "devs" {
		t.Fatalf("REST Impersonate config not propagated: %+v", seenImp)
	}

	back, err := eng.ClearImpersonation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if back.Impersonating != "" || back.ReadOnly {
		t.Fatalf("expected restored normal session, got %+v", back)
	}
}

// Actions and plugins look sessions up by context name: while impersonating
// they must get the impersonated identity, never the real user's, and
// anything leading to a write must be refused.
func TestImpersonationCoversActionsAndPlugins(t *testing.T) {
	cl := clustertest.NewCluster(secFixtures(), nil)
	reg := action.NewRegistry()
	if err := builtin.Register(reg, builtin.Deps{Sessions: func(context.Context, string) (*cluster.Session, error) { return nil, ErrNoSession }}); err != nil {
		t.Fatal(err)
	}
	eng, err := New(Options{
		Kubeconfig:         clustertest.WriteKubeconfig(t, "alpha"),
		KubeconfigDiscover: []string{},
		ClientFactory:      func(*rest.Config) (cluster.Clients, error) { return cl.Clients(), nil },
		Actions:            reg,
		Executor:           action.NewExecutor(reg, action.ExecutorOptions{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	e := eng.(*engine)

	if _, err := eng.Impersonate(t.Context(), "payments/ci", nil); err != nil {
		t.Fatal(err)
	}
	const want = "system:serviceaccount:payments:ci"
	s, err := e.ClusterSession(t.Context(), "alpha")
	if err != nil || s.Impersonate.User != want {
		t.Fatalf("action session runs as %q (err=%v), want %q", s.Impersonate.User, err, want)
	}
	ps, ok := pluginBackend{e: e}.Session("alpha")
	if !ok || ps.Impersonate.User != want {
		t.Fatalf("plugin session does not impersonate (ok=%v)", ok)
	}
	if !(pluginBackend{e: e}).Guard("alpha").ReadOnly {
		t.Fatal("plugins may write while impersonating")
	}
	st, _ := e.current()
	if !e.sessionOpen(st) {
		t.Fatal("the active impersonated session is reported closed")
	}
	for _, p := range []action.Plan{
		{Action: action.Descriptor{ID: builtin.IDEdit, WriteIntent: true}},
		{Action: action.Descriptor{ID: "x", Destructive: true}},
		{Action: action.Descriptor{ID: "x", Writes: true}},
	} {
		if _, err := eng.Execute(t.Context(), p); !errors.Is(err, ErrReadOnly) {
			t.Errorf("Execute(%+v) = %v, want ErrReadOnly", p.Action, err)
		}
	}

	if _, err := eng.ClearImpersonation(t.Context()); err != nil {
		t.Fatal(err)
	}
	s, err = e.ClusterSession(t.Context(), "alpha")
	if err != nil || s.Impersonate.Active() {
		t.Fatalf("impersonation survives ClearImpersonation: %+v err=%v", s.Impersonate, err)
	}
	if e.sessionOpen(st) {
		t.Fatal("the closed impersonated session is reported open")
	}
}
