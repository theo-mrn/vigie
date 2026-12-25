package views

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
)

func TestRevisionsTabApplies(t *testing.T) {
	tabs := DefaultTabs()
	var revTab Tab
	for _, tb := range tabs.All() {
		if tb.ID() == TabRevisions {
			revTab = tb
			break
		}
	}
	if revTab == nil {
		t.Fatal("TabRevisions not registered in DefaultTabs")
	}

	for _, tc := range []struct {
		name string
		tg   Target
		want bool
	}{
		{"invalid", Target{Kind: resource.Deployments, Valid: false}, false},
		{"pseudo", Target{Kind: resource.Deployments, Pseudo: true, Valid: true}, false},
		{"deployment", Target{Kind: resource.Deployments, Valid: true}, true},
		{"statefulset", Target{Kind: resource.StatefulSets, Valid: true}, true},
		{"daemonset", Target{Kind: resource.DaemonSets, Valid: true}, true},
		{"pod", Target{Kind: resource.Pods, Valid: true}, false},
		{"replicaset", Target{Kind: resource.ReplicaSets, Valid: true}, false},
		{"service", Target{Kind: resource.Services, Valid: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := revTab.Applies(tc.tg); got != tc.want {
				t.Fatalf("Applies(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestRevisionsTabNavigationDiffAndRollback(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	deployRef := resource.Ref{Kind: resource.Deployments.ID(), Namespace: "payments", Name: "api", UID: "uid-api"}
	s, err := f.Session()
	if err != nil {
		t.Fatal(err)
	}
	data := f.Data(s.Context)
	data.RevisionsData = map[resource.Ref][]render.Revision{
		deployRef: {
			{
				Number:       3,
				Name:         "api-v3",
				Current:      true,
				Created:      enginetest.Epoch.Add(-10 * time.Minute),
				Images:       []string{"nginx:1.27"},
				ChangeCause:  "bad rollout",
				TemplateYAML: "spec:\n  containers:\n  - image: nginx:1.27\n    name: app\n",
			},
			{
				Number:       2,
				Name:         "api-v2",
				Current:      false,
				Created:      enginetest.Epoch.Add(-1 * time.Hour),
				Images:       []string{"nginx:1.26"},
				ChangeCause:  "fix timeout",
				TemplateYAML: "spec:\n  containers:\n  - image: nginx:1.26\n    name: app\n",
			},
			{
				Number:       1,
				Name:         "api-v1",
				Current:      false,
				Created:      enginetest.Epoch.Add(-2 * time.Hour),
				Images:       []string{"nginx:1.25"},
				ChangeCause:  "initial",
				TemplateYAML: "spec:\n  containers:\n  - image: nginx:1.25\n    name: app\n",
			},
		},
	}
	rollbackDesc := action.Descriptor{ID: rollbackActionID, Title: "Rollback", Key: "u", Writes: true}
	data.Actions[resource.Deployments.ID()] = append(data.Actions[resource.Deployments.ID()], rollbackDesc)

	env := testEnv(t, f, 0)
	tab := newRevisionsTab(env)
	tg := Target{Kind: resource.Deployments, Ref: deployRef, Row: render.Row{UID: deployRef.UID, ResourceVersion: "10"}, Valid: true}
	tab.SetTarget(tg, true, true)

	// Initial selection is current revision (rev 3).
	out := ansi.Strip(tab.View(100, 20, true))
	for _, want := range []string{"REV", "STATE", "IMAGES", "CAUSE", "AGE", "* current", "nginx:1.27", "bad rollout"} {
		if !strings.Contains(out, want) {
			t.Fatalf("view missing %q:\n%s", want, out)
		}
	}

	// Pressing u on current revision emits a toast, not RunAction.
	uKey := tea.KeyPressMsg{Code: 'u', Text: "u"}
	if !tab.ClaimsKey(uKey) {
		t.Fatal("tab must claim u key")
	}
	handled, cmd := tab.HandleKey(uKey)
	if !handled || cmd == nil {
		t.Fatal("expected u to be handled")
	}
	if _, ok := cmd().(msgs.Toast); !ok {
		t.Fatalf("expected Toast on current revision, got %T", cmd())
	}

	// Move down to rev 2 and verify diff vs current.
	tab.HandleKey(tea.KeyPressMsg{Code: 'j', Text: "j"})
	out = ansi.Strip(tab.View(100, 20, true))
	if !strings.Contains(out, "-  - image: nginx:1.27") || !strings.Contains(out, "+  - image: nginx:1.26") {
		t.Fatalf("expected diff vs current in view:\n%s", out)
	}

	// Toggle view mode with v -> diff vs previous (rev 2 vs rev 1).
	vKey := tea.KeyPressMsg{Code: 'v', Text: "v"}
	if !tab.ClaimsKey(vKey) {
		t.Fatal("tab must claim v key")
	}
	tab.HandleKey(vKey)
	out = ansi.Strip(tab.View(100, 20, true))
	if !strings.Contains(out, "diff vs previous") || !strings.Contains(out, "-  - image: nginx:1.25") || !strings.Contains(out, "+  - image: nginx:1.26") {
		t.Fatalf("expected diff vs previous in view:\n%s", out)
	}

	// Toggle view mode again -> template YAML.
	tab.HandleKey(vKey)
	out = ansi.Strip(tab.View(100, 20, true))
	if !strings.Contains(out, "template YAML") || !strings.Contains(out, "nginx:1.26") {
		t.Fatalf("expected template YAML in view:\n%s", out)
	}

	// Pressing u on non-current revision emits RunAction with revision param "2".
	handled, cmd = tab.HandleKey(uKey)
	if !handled || cmd == nil {
		t.Fatal("expected rollback command")
	}
	ra, ok := cmd().(msgs.RunAction)
	if !ok {
		t.Fatalf("expected msgs.RunAction, got %T", cmd())
	}
	if ra.Action.ID != rollbackActionID {
		t.Fatalf("action ID = %q, want %q", ra.Action.ID, rollbackActionID)
	}
	if ra.Target == nil || ra.Target.Params["revision"] != "2" || ra.Target.Refs[0] != deployRef {
		t.Fatalf("unexpected target: %+v", ra.Target)
	}

	// Pressing enter also triggers rollback.
	handled, cmd = tab.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !handled || cmd == nil {
		t.Fatal("expected enter to trigger rollback")
	}
	if ra, ok := cmd().(msgs.RunAction); !ok || ra.Target.Params["revision"] != "2" {
		t.Fatalf("enter did not emit expected RunAction: %#v", cmd())
	}
}
