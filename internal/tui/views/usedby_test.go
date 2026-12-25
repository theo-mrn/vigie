package views

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/core/graph"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
)

func TestUsedByTabAppliesAndNavigation(t *testing.T) {
	tabs := DefaultTabs().All()
	secIdx, ubIdx := -1, -1
	var ubTab Tab
	for i, tb := range tabs {
		if tb.ID() == TabSecurity {
			secIdx = i
		}
		if tb.ID() == TabUsedBy {
			ubIdx = i
			ubTab = tb
		}
	}
	if ubTab == nil || ubIdx <= secIdx {
		t.Fatalf("TabUsedBy must be registered after TabSecurity (sec=%d, ub=%d)", secIdx, ubIdx)
	}
	if ubTab.Applies(Target{Kind: resource.Pods, Valid: true}) {
		t.Fatal("TabUsedBy must not apply to Pods (keeps tab bar compact)")
	}
	if !ubTab.Applies(Target{Kind: resource.Secrets, Valid: true}) {
		t.Fatal("TabUsedBy must apply to Secrets")
	}

	fake := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	s, err := fake.Session()
	if err != nil {
		t.Fatal(err)
	}
	secRef := resource.Ref{Kind: resource.Secrets.ID(), Namespace: "payments", Name: "db-creds"}
	depRef := resource.Ref{Kind: resource.Deployments.ID(), Namespace: "payments", Name: "api"}
	ds := fake.Data(s.Context)
	ds.UsedByData = map[resource.Ref][]graph.Reference{
		secRef: {{Ref: depRef, Relation: "envFrom", Detail: "app"}},
	}
	env := testEnv(t, fake, 0)
	tab := newUsedByTab(env)
	tab.SetTarget(Target{Kind: resource.Secrets, Ref: secRef, Valid: true}, true, true)
	out := ansi.Strip(tab.View(80, 10, true))
	if !strings.Contains(out, "api") || !strings.Contains(out, "envFrom") {
		t.Fatalf("unexpected UsedBy view:\n%s", out)
	}
	handled, cmd := tab.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !handled || cmd == nil {
		t.Fatal("expected Enter to navigate")
	}
	oq, ok := cmd().(msgs.OpenQuery)
	if !ok || oq.Select != "api" || oq.Query.Kind.ID() != resource.Deployments.ID() {
		t.Fatalf("unexpected nav msg: %#v", cmd())
	}
}
