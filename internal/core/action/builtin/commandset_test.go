package builtin

import (
	"context"
	"slices"
	"testing"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/config"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func noSessions(context.Context, string) (*cluster.Session, error) { return nil, nil }

func TestCommandSetReplace(t *testing.T) {
	reg := action.NewRegistry()
	if err := Register(reg, Deps{Sessions: noSessions}); err != nil {
		t.Fatal(err)
	}
	set, err := NewCommandSet(reg, Deps{Sessions: noSessions})
	if err != nil {
		t.Fatal(err)
	}
	stern := config.CommandPlugin{ID: "stern", AppliesTo: []string{"pods"}, Command: "stern"}
	dive := config.CommandPlugin{ID: "dive", AppliesTo: []string{"pods"}, Command: "dive"}
	steps := []struct {
		name string
		cmds []config.CommandPlugin
		want []string
	}{
		{"initial", []config.CommandPlugin{stern}, []string{"cmd.stern"}},
		{"same list is a no-op", []config.CommandPlugin{stern}, []string{"cmd.stern"}},
		{"add and keep", []config.CommandPlugin{stern, dive}, []string{"cmd.stern", "cmd.dive"}},
		{"remove", []config.CommandPlugin{dive}, []string{"cmd.dive"}},
		{"empty", nil, nil},
	}
	for _, s := range steps {
		if err := set.Replace(s.cmds); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		var got []string
		for _, a := range reg.For(resource.Pods) {
			if id := a.Descriptor().ID; len(id) > 4 && id[:4] == CommandIDPrefix {
				got = append(got, id)
			}
		}
		slices.Sort(got)
		want := slices.Clone(s.want)
		slices.Sort(want)
		if !slices.Equal(got, want) || !slices.Equal(set.IDs(), s.want) {
			t.Fatalf("%s: registered %v (set %v), want %v", s.name, got, set.IDs(), s.want)
		}
		if _, ok := reg.Get(IDShell); !ok {
			t.Fatalf("%s: built-in actions must stay registered", s.name)
		}
	}
	// A changed definition with the same ID replaces the old action.
	if err := set.Replace([]config.CommandPlugin{stern}); err != nil {
		t.Fatal(err)
	}
	stern.Title = "Tail logs"
	if err := set.Replace([]config.CommandPlugin{stern}); err != nil {
		t.Fatal(err)
	}
	if a, ok := reg.Get("cmd.stern"); !ok || a.Descriptor().Title != "Tail logs" {
		t.Fatalf("updated command not registered: %+v", a)
	}
}

func TestCommandSetDuplicate(t *testing.T) {
	reg := action.NewRegistry()
	set, err := NewCommandSet(reg, Deps{Sessions: noSessions})
	if err != nil {
		t.Fatal(err)
	}
	c := config.CommandPlugin{ID: "x", AppliesTo: []string{"*"}, Command: "x"}
	if err := set.Replace([]config.CommandPlugin{c, c}); err == nil {
		t.Fatal("duplicate ID must be reported")
	}
	if got := set.IDs(); !slices.Equal(got, []string{"cmd.x"}) {
		t.Fatalf("ids = %v", got)
	}
	if _, err := NewCommandSet(nil, Deps{Sessions: noSessions}); err == nil {
		t.Fatal("nil registry must fail")
	}
	if _, err := NewCommandSet(reg, Deps{}); err == nil {
		t.Fatal("missing sessions must fail")
	}
}
