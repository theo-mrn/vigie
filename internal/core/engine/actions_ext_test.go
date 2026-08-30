package engine

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/action/builtin"
	"github.com/theo-mrn/vigie/internal/core/portforward"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestSecretValueFreshGet(t *testing.T) {
	env := newEnv(t, nil, nil)
	ctx := context.Background()
	ref := resource.Ref{Kind: resource.Secrets.ID(), Namespace: "payments", Name: "db-credentials"}
	v, err := env.e.SecretValue(ctx, ref, "password")
	if err != nil || v != secretValue {
		t.Fatalf("SecretValue = %q, %v", v, err)
	}
	if _, err := env.e.SecretValue(ctx, ref, "nope"); err == nil {
		t.Fatal("unknown key: want an error")
	}
	if _, err := env.e.SecretValue(ctx, ref, ""); err == nil {
		t.Fatal("several keys and no key given: want an error")
	}
	if _, err := env.e.SecretValue(ctx, resource.Ref{Kind: resource.Pods.ID(), Namespace: "payments", Name: "x"}, "k"); err == nil {
		t.Fatal("not a secret: want an error")
	}
}

func TestClusterSessionOpensOtherContext(t *testing.T) {
	env := newEnv(t, nil, nil)
	var ca ClusterAccess = env.e
	s, err := ca.ClusterSession(context.Background(), "beta")
	if err != nil || s == nil || s.Context != "beta" {
		t.Fatalf("ClusterSession(beta) = %v, %v", s, err)
	}
	if info, _ := env.e.Session(); info.Context != "alpha" {
		t.Fatalf("active context changed to %q", info.Context)
	}
	if _, err := ca.ClusterSession(context.Background(), "missing"); err == nil {
		t.Fatal("unknown context: want an error")
	}
}

func TestPortForwardsLifecycle(t *testing.T) {
	env := newEnv(t, nil, nil)
	if got := env.e.PortForwards(); len(got) != 0 {
		t.Fatalf("PortForwards = %v", got)
	}
	if err := env.e.StopPortForward("pf-1"); !errors.Is(err, portforward.ErrNotFound) {
		t.Fatalf("StopPortForward unknown = %v", err)
	}
	if first, again := env.e.PortForwarder(), env.e.PortForwarder(); first != again {
		t.Fatal("PortForwarder must return the same manager")
	}
	env.e.Close()
	if _, err := env.e.PortForwarder().Start(portforward.Request{RemotePort: 80}); !errors.Is(err, portforward.ErrClosed) {
		t.Fatalf("Start after Close = %v", err)
	}
}

func TestActionsHideInternal(t *testing.T) {
	reg := action.NewRegistry()
	if err := builtin.Register(reg, builtin.Deps{Sessions: nil}); err == nil {
		t.Fatal("Register without sessions: want an error")
	}
	env := newEnv(t, func(o *Options) {
		o.Actions = reg
	}, nil)
	ca := env.e
	if err := builtin.Register(reg, builtin.Deps{Sessions: ca.ClusterSession}); err != nil {
		t.Fatal(err)
	}
	if _, ok := reg.Get(builtin.IDEditApply); !ok {
		t.Fatal("edit-apply must be registered")
	}
	for _, d := range env.e.Actions(resource.Deployments) {
		if builtin.IsInternal(d.ID) {
			t.Fatalf("internal action %s listed", d.ID)
		}
	}
}

func TestActionParamsResolvers(t *testing.T) {
	reg := action.NewRegistry()
	env := newEnv(t, func(o *Options) { o.Actions = reg }, nil)
	if err := builtin.Register(reg, builtin.Deps{Sessions: env.e.ClusterSession}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// Warm the caches the resolvers read from.
	secrets := Query{Kind: resource.Secrets, Namespace: "payments"}
	waitList(t, env.e, secrets, synced)
	waitList(t, env.e, Query{Kind: resource.Deployments, Namespace: "payments"}, synced)
	waitList(t, env.e, Query{Kind: resource.Pods, Namespace: "payments"}, synced)

	kind := func(k resource.Kind) resource.Kind { rk, _ := env.e.LookupKind(k.ID()); return rk }
	tests := []struct {
		id      string
		kind    resource.Kind
		ref     resource.Ref
		param   string
		def     string
		choices []string
	}{
		{builtin.IDScale, kind(resource.Deployments), resource.Ref{Namespace: "payments", Name: "api"}, "replicas", "1", nil},
		{builtin.IDCopySecret, kind(resource.Secrets), resource.Ref{Namespace: "payments", Name: "db-credentials"}, "key", "password",
			[]string{"password", "username"}},
		{builtin.IDShell, kind(resource.Pods), resource.Ref{Namespace: "payments", Name: "api-1"}, "container", "app", []string{"app"}},
	}
	for _, tt := range tests {
		tt.ref.Kind = tt.kind.ID()
		ps, err := env.e.ActionParams(ctx, tt.id, action.Target{Kind: tt.kind, Refs: []resource.Ref{tt.ref}})
		if err != nil {
			t.Fatalf("%s: %v", tt.id, err)
		}
		var got *action.Param
		for i := range ps {
			if ps[i].Name == tt.param {
				got = &ps[i]
			}
		}
		if got == nil || got.Default != tt.def || !slices.Equal(got.Choices, tt.choices) {
			t.Errorf("%s: %s = %+v, want default %q choices %v", tt.id, tt.param, got, tt.def, tt.choices)
		}
		for _, c := range got.Choices {
			if c == secretValue {
				t.Fatal("secret value leaked")
			}
		}
	}
	// Errors fall back to the static parameters.
	ps, err := env.e.ActionParams(ctx, builtin.IDShell, action.Target{Kind: resource.Pods,
		Refs: []resource.Ref{{Kind: resource.Pods.ID(), Namespace: "payments", Name: "ghost"}}})
	if err == nil || len(ps) != 1 || ps[0].Default != builtin.Auto {
		t.Fatalf("missing pod: %+v, %v", ps, err)
	}
	// Actions without a resolver return their static parameters.
	if ps, err := env.e.ActionParams(ctx, builtin.IDCopyName, action.Target{Kind: resource.Pods}); err != nil || ps != nil {
		t.Fatalf("copy-name: %+v, %v", ps, err)
	}
	if _, err := env.e.ActionParams(ctx, "nope", action.Target{}); err == nil {
		t.Fatal("unknown action: want an error")
	}
}
