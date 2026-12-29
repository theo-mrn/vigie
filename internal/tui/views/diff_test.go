package views

import (
	"context"
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/theo-mrn/vigie/internal/core/diff"
	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

// runDiff feeds the view the answer of a command it returned.
func runDiff(t *testing.T, v *DiffView, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatal("no comparison started")
	}
	v.Update(cmd())
}

func diffKey(v *DiffView, k tea.Key) tea.Cmd {
	_, cmd := v.Update(tea.KeyPressMsg(k))
	return cmd
}

func TestDiffViewNavigation(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	var last diff.Request
	f.SetDiffFunc(func(_ context.Context, req diff.Request) (diff.Result, error) {
		last = req
		if req.Name != "" {
			return diff.Result{
				Summary:     "1 structured change(s)",
				Changes:     []diff.ItemChange{{Category: "Images", Field: "api.image", Left: "api:1", Right: "api:2"}},
				UnifiedYAML: "- image: api:1\n+ image: api:2",
			}, nil
		}
		return diff.Result{
			Summary: "1 modified, 0 only-left, 1 only-right",
			NamespaceDiff: []diff.NamespaceEntry{
				{Kind: resource.ConfigMaps.ID(), Name: "same", Status: "equal", Summary: "in sync"},
				{Kind: resource.Deployments.ID(), Name: "api", Status: "modified", Summary: "1 change(s): spec.replicas"},
				{Kind: resource.Deployments.ID(), Name: "new", Status: "only-right", Summary: "only in right"},
			},
			Skipped: []string{"Ingresses (forbidden on x)"},
			Findings: []diff.FindingDelta{{
				Side:    "+",
				Finding: security.Finding{RuleID: "VIG-POD-001", Severity: security.SeverityCritical, Title: "Privileged"},
			}},
		}, nil
	})
	v := NewDiffView(testEnv(t, f, 0))
	runDiff(t, v, v.Init())
	if last.Name != "" || last.Namespace != "payments" || last.LeftContext == last.RightContext {
		t.Fatalf("first comparison = %+v", last)
	}
	out := ansi.Strip(v.View(110, 30))
	for _, want := range []string{"VIG-POD-001", "deploy/api", "only on " + v.rightCtx, "Not compared: Ingresses", "1 identical object hidden"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "cm/same") || strings.Contains(out, "configmaps/same") {
		t.Errorf("identical objects must be hidden by default:\n%s", out)
	}

	// enter compares the object under the cursor; esc comes back to its row.
	diffKey(v, tea.Key{Code: tea.KeyDown})
	runDiff(t, v, diffKey(v, tea.Key{Code: tea.KeyEnter}))
	if last.KindID != resource.Deployments.ID() || last.Name != "new" {
		t.Fatalf("object comparison = %+v", last)
	}
	if out := ansi.Strip(v.View(110, 30)); !strings.Contains(out, "api:1") || strings.Contains(out, "YAML diff\n") {
		t.Errorf("object view:\n%s", out)
	}
	diffKey(v, tea.Key{Code: 'y', Text: "y"})
	if out := ansi.Strip(v.View(110, 30)); !strings.Contains(out, "+ image: api:2") {
		t.Errorf("y must show the YAML diff:\n%s", out)
	}
	runDiff(t, v, diffKey(v, tea.Key{Code: tea.KeyEscape}))
	if last.Name != "" || v.selected() != resource.Deployments.ID()+"/new" {
		t.Fatalf("esc: request %+v, selected %q", last, v.selected())
	}

	// s swaps the sides; o never compares a context with itself.
	l, r := v.leftCtx, v.rightCtx
	runDiff(t, v, diffKey(v, tea.Key{Code: 's', Text: "s"}))
	if last.LeftContext != r || last.RightContext != l {
		t.Errorf("swap = %+v", last)
	}
	for range len(v.contexts) + 1 {
		if cmd := diffKey(v, tea.Key{Code: 'o', Text: "o"}); cmd != nil {
			v.Update(cmd())
		}
		if v.leftCtx == v.rightCtx {
			t.Fatal("o compares a context with itself")
		}
	}
}

func TestDiffViewStartsOnSelection(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	env := testEnv(t, f, 0)
	ref := &resource.Ref{Kind: resource.Deployments.ID(), Namespace: "checkout", Name: "web"}
	if v := NewDiffViewFor(env, ref); v.name != "web" || v.ns != "checkout" {
		t.Errorf("deployment: %s/%s", v.ns, v.name)
	}
	ref.Kind = resource.Secrets.ID() // never compared: falls back to the namespace
	if v := NewDiffViewFor(env, ref); v.name != "" || v.ns != "payments" {
		t.Errorf("secret: %s/%s", v.ns, v.name)
	}
}

// A stale answer (the question changed meanwhile) must be dropped, and an
// error shown as such.
func TestDiffViewStaleAndError(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	v := NewDiffView(testEnv(t, f, 0))
	stale := v.Init()
	f.SetDiffFunc(func(context.Context, diff.Request) (diff.Result, error) {
		return diff.Result{}, errors.New("deployments is forbidden")
	})
	fresh := diffKey(v, tea.Key{Code: 'r', Text: "r"})
	v.Update(stale())
	if !v.Busy() {
		t.Fatal("a stale answer ended the comparison")
	}
	v.Update(fresh())
	if out := ansi.Strip(v.View(100, 20)); !strings.Contains(out, "is forbidden") {
		t.Errorf("error not shown:\n%s", out)
	}
}

func TestTabWindow(t *testing.T) {
	widths := []int{9, 4, 8, 6, 4, 8, 8}
	for _, tc := range []struct{ active, room, lo, hi int }{
		{0, 100, 0, 7}, // everything fits
		{0, 53, 0, 7},  // exactly
		{0, 52, 0, 6},  // one short: the last tab hides behind ›
		{5, 52, 0, 6},
		{6, 52, 1, 7}, // the last tab is active: the window slides
		{0, 5, 0, 1},  // never less than the active tab
		{3, 5, 3, 4},
	} {
		if lo, hi := tabWindow(widths, 1, tc.active, tc.room); lo != tc.lo || hi != tc.hi {
			t.Errorf("tabWindow(active %d, room %d) = [%d,%d), want [%d,%d)", tc.active, tc.room, lo, hi, tc.lo, tc.hi)
		}
	}
	if lo, hi := tabWindow(nil, 1, 0, 10); lo != 0 || hi != 0 {
		t.Error("no tabs")
	}
}

// The tab opens before its informers are synced: it must fill in by itself,
// and only while visible.
func TestExposureTabRefreshesWhileVisible(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	tab := newExposureTab(testEnv(t, f, 0))
	ref := resource.Ref{Kind: resource.Deployments.ID(), Namespace: "payments", Name: "api"}
	tab.SetTarget(Target{Kind: resource.Deployments, Ref: ref, Valid: true}, true, false)
	if tab.synced {
		t.Fatal("a hidden tab must not load")
	}
	tab.Activate()
	tab.synced = false
	tab.Update(TickMsg{})
	if !tab.synced {
		t.Error("a visible tab must reload on tick")
	}
	tab.Deactivate()
	tab.synced = false
	tab.Update(TickMsg{})
	if tab.synced {
		t.Error("a hidden tab must not reload on tick")
	}
}
