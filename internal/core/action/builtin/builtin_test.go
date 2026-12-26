package builtin

import (
	"context"
	"errors"
	"reflect"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/bundle"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/config"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestRegisterAll(t *testing.T) {
	reg := action.NewRegistry()
	err := Register(reg, Deps{
		Sessions:     func(context.Context, string) (*cluster.Session, error) { return nil, errors.New("x") },
		PortForwards: &fakeForwarder{},
		Bundle:       func(context.Context, string, resource.Ref) (bundle.Result, error) { return bundle.Result{}, nil },
		Commands:     []config.CommandPlugin{{ID: "stern", AppliesTo: []string{"pods"}, Command: "stern"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		IDDelete: "d", IDDeleteForce: "", IDScale: "S", IDRestart: "r",
		IDRollback: "u", IDPause: "p", IDResume: "R",
		IDCordon: "C", IDUncordon: "U", IDDrain: "D", IDNodeDebug: "x",
		IDEdit: "e", IDEditApply: "", IDShell: "s", IDPodDebug: "x", IDPodCP: "",
		IDPortForward: "p", IDCopyName: "", IDCopyYAML: "Y", IDCopySecret: "",
		IDIncidentBundle: "E", IDTriggerCron: "t", "cmd.stern": "",
	}
	for id, key := range want {
		a, ok := reg.Get(id)
		if !ok {
			t.Fatalf("%s not registered", id)
		}
		d := a.Descriptor()
		if d.Key != key || d.ID != id || d.Title == "" {
			t.Errorf("%s: descriptor %+v", id, d)
		}
		if id != "cmd.stern" && d.Source != contrib.Builtin {
			t.Errorf("%s: source %q", id, d.Source)
		}
	}
	if !IsInternal(IDEditApply) || IsInternal(IDEdit) {
		t.Fatal("IsInternal mismatch")
	}
	// Write flags as documented.
	writes := map[string]bool{}
	for _, a := range reg.For(resource.Pods) {
		d := a.Descriptor()
		writes[d.ID] = d.Writes || d.Destructive
	}
	if !writes[IDDelete] || writes[IDShell] || writes[IDPortForward] || writes[IDEdit] || !writes[IDEditApply] || !writes[IDPodDebug] || !writes[IDPodCP] || writes[IDIncidentBundle] {
		t.Fatalf("writes = %v", writes)
	}

	// Without a forwarder, no port-forward action; a duplicate T1 id fails.
	reg = action.NewRegistry()
	err = Register(reg, Deps{
		Sessions: func(context.Context, string) (*cluster.Session, error) { return nil, errors.New("x") },
		Commands: []config.CommandPlugin{{ID: "a", AppliesTo: []string{"*"}}, {ID: "a", AppliesTo: []string{"*"}}},
	})
	if err == nil {
		t.Fatal("duplicate command id: want an error")
	}
	if _, ok := reg.Get(IDPortForward); ok {
		t.Fatal("port-forward registered without a forwarder")
	}
	if _, ok := reg.Get("cmd.a"); !ok {
		t.Fatal("first command must still be registered")
	}
}

func TestFriendlyErrors(t *testing.T) {
	gr := schema.GroupResource{Resource: "pods"}
	o := op{verb: "delete", resource: "pods", namespace: "payments", name: "api-1"}
	cases := map[error]string{
		apierrors.NewForbidden(gr, "api-1", errors.New("rbac")):           "forbidden: you cannot delete pods in payments",
		apierrors.NewNotFound(gr, "api-1"):                                "pods payments/api-1 not found (deleted meanwhile?)",
		apierrors.NewUnauthorized("expired"):                              "unauthorized",
		apierrors.NewConflict(gr, "api-1", errors.New("modified")):        "was modified meanwhile",
		apierrors.NewTooManyRequests("budget", 1):                         "disruption budget",
		apierrors.NewTimeoutError("slow", 1):                              "timed out",
		context.DeadlineExceeded:                                          "timed out: delete pods payments/api-1",
		apierrors.NewInvalid(schema.GroupKind{Kind: "Pod"}, "api-1", nil): "invalid pods payments/api-1",
		errors.New("boom"):                                                "delete pods payments/api-1: boom",
	}
	for in, want := range cases {
		got := friendly(in, o)
		wantContains(t, got.Error(), want)
		if !errors.Is(got, in) {
			t.Errorf("%v: cause lost", in)
		}
	}
	if friendly(nil, o) != nil {
		t.Fatal("nil error")
	}
	nodeOp := op{verb: "cordon", resource: "nodes", name: "n1"}
	wantContains(t, friendly(apierrors.NewForbidden(gr, "n1", errors.New("x")), nodeOp).Error(), "cannot cordon nodes cluster-wide")
}

func TestSplitWords(t *testing.T) {
	cases := map[string][]string{
		"vim":                         {"vim"},
		"  code   --wait ":            {"code", "--wait"},
		`emacs -nw "my file"`:         {"emacs", "-nw", "my file"},
		`a 'b c' d\ e "f\"g" 'h\i'`:   {"a", "b c", "d e", `f"g`, `h\i`},
		`"" x`:                        {"", "x"},
		`/Applications/My\ Editor -w`: {"/Applications/My Editor", "-w"},
	}
	for in, want := range cases {
		got, err := splitWords(in)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("splitWords(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{`"open`, `'open`} {
		if _, err := splitWords(bad); err == nil {
			t.Errorf("splitWords(%q): want an error", bad)
		}
	}
}

func TestHelpers(t *testing.T) {
	if safeFileName("deployment-a/b c") != "deployment-a_b_c" {
		t.Fatal(safeFileName("deployment-a/b c"))
	}
	if kindLabel(resource.Deployments) != "deployment" || kindLabel(resource.Kind{GVR: schema.GroupVersionResource{Resource: "things"}}) != "things" {
		t.Fatal("kindLabel")
	}
	if plural(1, "pod") != "1 pod" || plural(2, "pod") != "2 pods" {
		t.Fatal("plural")
	}
	for _, v := range []string{"yes", "true", "Y", "1"} {
		if b, err := parseBool("x", v); err != nil || !b {
			t.Fatalf("parseBool(%q)", v)
		}
	}
	if _, err := parseBool("x", "maybe"); err == nil {
		t.Fatal("parseBool(maybe)")
	}
	if u := unifiedDiff("a", "b", "x\n", "x\n"); u != "" {
		t.Fatalf("equal diff = %q", u)
	}
	wantContains(t, unifiedDiff("a", "b", "x", "y"), "--- a", "+++ b", "-x", "+y")
}
