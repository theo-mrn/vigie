package tui

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/charmbracelet/colorprofile"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/tui/components/modal"
)

func executedIDs(f *enginetest.Fake) []string {
	var out []string
	for _, p := range f.Executed() {
		out = append(out, p.Action.ID)
	}
	return out
}

func TestFlowDeleteYesNo(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(fixedNow())...)
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key("d")
	h.waitFor("This cannot be undone")
	h.key("n") // cancel first
	h.waitFor("⏎  containers")
	if len(f.Executed()) != 0 {
		t.Fatal("cancel must not execute")
	}
	h.key("d")
	h.waitFor("This cannot be undone")
	h.key("y")
	h.waitFor("Pods (5)", "Deleted pod payments/api-cd4dcnnpd-2wxh7")
	if got := executedIDs(f); len(got) != 1 || got[0] != enginetest.ActionDelete {
		t.Fatalf("executed %v", got)
	}
}

func TestFlowBulkDelete(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(fixedNow())...)
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key("space")
	h.key("space")
	h.waitFor("2 marked")
	h.key("d")
	h.waitFor("Delete 2 pods")
	h.key("y")
	h.waitFor("Pods (4)", "Deleted 2 pods")
}

func TestFlowCopyYAML(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(fixedNow())...)
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key("Y")
	h.waitFor("YAML of payments/")
}

func TestFlowScaleWithParams(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(fixedNow())...)
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key(":")
	h.typeText("deploy")
	h.key("enter")
	h.waitFor("Deployments (")
	h.key("S")
	// The default comes from eng.ActionParams: the current replica count.
	h.waitFor("currently 3", "› 3", "⏎ continue")
	h.key("backspace")
	h.typeText("5")
	h.key("enter")
	h.waitFor("+  replicas: 5")
	h.key("y")
	h.waitFor("Scaled payments/api to 5 replicas", "3/5")
}

func TestFlowShellTerminal(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(fixedNow())...)
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key("s")
	// Containers come from eng.ActionParams: a picker, the first one
	// preselected; typing filters.
	h.waitFor("Container", "api", "envoy", "2 choices")
	h.typeText("env")
	h.waitFor("1/2")
	h.key("enter")
	h.waitFor("Shell session in api-cd4dcnnpd-2wxh7/envoy closed")
}

func TestFlowParamsSingleChoiceSkipsPrompt(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(fixedNow())...)
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key("j")
	h.key("j")
	h.key("j") // worker: one container
	h.key("s")
	h.waitFor("Shell session in worker-")
}

func TestFlowParamsFallbackOnError(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(fixedNow())...)
	f.SetParamsFunc(func(context.Context, action.Descriptor, action.Target) ([]action.Param, error) {
		return nil, errors.New("apiserver timeout")
	})
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key("s")
	h.waitFor("Defaults could not be resolved: apiserver timeout", "› auto")
	h.key("enter")
	h.waitFor("Shell session in api-cd4dcnnpd-2wxh7 closed")
}

func TestFlowParamsSpinnerThenCancel(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(fixedNow())...)
	f.SetParamsDelay(time.Hour)
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key("s")
	h.waitFor("Resolving parameters")
	h.key("esc")
	h.waitGone("Resolving parameters")
}

func TestFlowProtectedTypeName(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(fixedNow())...)
	h := newHarness(t, f, Options{})
	h.waitFor("Pods (")
	h.key("c")
	h.typeText("prod")
	h.waitFor("prod-eu")
	h.key("enter")
	h.waitFor("PROD", "protected context")
	h.key("d")
	h.waitFor("api-cd4dcnnpd-2wxh7", "Type")
	h.key("enter") // empty: refused
	h.waitFor("Type")
	if len(f.Executed()) != 0 {
		t.Fatal("TypeName must not execute without the name")
	}
	h.typeText("api-cd4dcnnpd-2wxh7")
	h.key("enter")
	h.waitFor("Deleted pod payments/api-cd4dcnnpd-2wxh7")
}

func TestFlowNamespaceSwitch(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(fixedNow())...)
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key("n")
	h.typeText("checkout")
	h.key("enter")
	h.waitFor("ns checkout", "web-")
}

func TestFlowReadOnlyBlocked(t *testing.T) {
	f := enginetest.New(enginetest.WithNow(fixedNow()), enginetest.WithReadOnly())
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)", "READ-ONLY")
	h.key("ctrl+k")
	h.typeText("delete")
	h.waitFor("› delete", "No matching command")
	h.key("esc")
	h.waitFor("⏎  containers")
	if len(f.Executed()) != 0 {
		t.Fatal("nothing must execute in read-only mode")
	}
}

func TestDrillAndBack(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(fixedNow())...)
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key(":")
	h.typeText("deploy")
	h.key("enter")
	h.waitFor("Deployments (")
	h.key("enter")
	h.waitFor("deploy/api", "Pods (3)")
	h.key("enter")
	h.waitFor("Containers (", "po/api-")
	h.key("esc")
	h.waitFor("Pods (3)")
	h.key("esc")
	h.waitFor("Deployments (")
}

// TestNextPlanConfirms checks that a follow-up plan opens a new dialog.
func TestNextPlanConfirms(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(fixedNow())...)
	m, err := newModel(context.Background(), f, Options{Theme: "dark"}, fixedNow, colorprofile.TrueColor)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	next := action.Plan{Action: action.Descriptor{ID: enginetest.ActionEdit, Title: "Edit", Writes: true}, Confirm: action.ConfirmYesNo,
		Preview: action.Preview{Summary: "Apply", Diff: "-a\n+b\n"}}
	m.handleResult(action.Plan{}, action.Result{Next: &next})
	if _, ok := m.modal.(*modal.Confirm); !ok {
		t.Fatalf("modal = %T", m.modal)
	}
}

func TestSmallTerminal(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(fixedNow())...)
	m, err := newModel(context.Background(), f, Options{Theme: "dark"}, fixedNow, colorprofile.ANSI)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	m.width, m.height = 40, 10
	if got := m.Render(); !contains(got, "needs at least") {
		t.Errorf("tiny terminal: %q", got)
	}
}

func contains(s, sub string) bool { return len(sub) == 0 || indexOf(s, sub) >= 0 }

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
