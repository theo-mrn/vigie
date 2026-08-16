package sdktest_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/theo-mrn/vigie/pkg/sdk"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
	"github.com/theo-mrn/vigie/pkg/sdk/sdktest"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// recorder is a testing.TB that records failures instead of failing, to
// test the fake host's own checks.
type recorder struct {
	testing.TB
	errs []string
}

func (r *recorder) Errorf(format string, args ...any) {
	r.errs = append(r.errs, fmt.Sprintf(format, args...))
}

func TestManifestMismatchesAreReported(t *testing.T) {
	m, err := manifest.Parse([]byte(`apiVersion: vigie.dev/v1
name: mismatch
version: 1.0.0
protocol: 1
runtime: {type: rpc, entrypoint: x}
contributes:
  columns: [{id: declared, kind: pods, title: D}]
`))
	if err != nil {
		t.Fatal(err)
	}
	p := sdk.New("mismatch")
	p.Column("served", func(sdk.Context, []sdk.Object) (map[string]sdk.Cell, error) { return nil, nil })
	rec := &recorder{TB: t}
	h := sdktest.New(rec, p, sdktest.Options{Manifest: m})
	h.Close()
	joined := strings.Join(rec.errs, "\n")
	for _, want := range []string{"plugin serves columns/served, which the manifest does not declare", "manifest declares columns/declared but the plugin does not serve it"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
	if _, err := h.ComputeColumn("served", "pods"); err == nil {
		t.Fatal("undeclared column must be refused")
	}
}

func TestHandleOverridesAfterPermissionCheck(t *testing.T) {
	newPlugin := func() *sdk.Plugin {
		p := sdk.New("ov")
		p.Command("c", func(ctx sdk.Context, _ sdk.Invocation) (sdk.Result, error) {
			o, err := ctx.Host().K8sGet(ctx, "pods", "default", "x")
			return sdk.Result{Message: o.Field("status.phase")}, err
		})
		return p
	}
	h := sdktest.New(t, newPlugin(), sdktest.Options{Permissions: []string{"k8s:read:pods"}})
	h.Handle(protocol.MethodK8sGet, func(json.RawMessage) (any, error) {
		return protocol.K8sGetResult{Object: protocol.Object{
			Ref: protocol.Ref{Kind: "pods", Name: "x"}, Raw: json.RawMessage(`{"status":{"phase":"Scripted"}}`),
		}}, nil
	})
	if res, err := h.RunCommand("c"); err != nil || res.Message != "Scripted" {
		t.Fatalf("%+v %v", res, err)
	}
	denied := sdktest.New(t, newPlugin(), sdktest.Options{})
	denied.Handle(protocol.MethodK8sGet, func(json.RawMessage) (any, error) { t.Fatal("override reached without permission"); return nil, nil })
	if _, err := denied.RunCommand("c"); protocol.CodeOf(err) != protocol.CodePermissionDenied {
		t.Fatalf("got %v", err)
	}
}

func TestInvalidKindAndContext(t *testing.T) {
	p := sdk.New("k")
	p.Command("c", func(ctx sdk.Context, inv sdk.Invocation) (sdk.Result, error) {
		_, err := ctx.Host().K8sList(ctx, inv.Namespace, sdk.ListOptions{})
		return sdk.Result{}, err
	})
	h := sdktest.New(t, p, sdktest.Options{Permissions: []string{"k8s:read:*"}})
	// The namespace doubles as the kind here: "default" is a valid kind ID
	// syntactically, "Pods" is not.
	if _, err := h.RunCommand("c"); err != nil {
		t.Fatal(err)
	}
	if err := h.ChangeContext(protocol.SessionInfo{Context: "test", Namespace: "Pods"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.RunCommand("c"); protocol.CodeOf(err) != protocol.CodeInvalidTarget {
		t.Fatalf("got %v", err)
	}
}

// A complete test of a column plugin with the fake host.
func Example() {
	p := sdk.New("argo-helper")
	p.Column("argo.sync", func(ctx sdk.Context, objs []sdk.Object) (map[string]sdk.Cell, error) {
		out := map[string]sdk.Cell{}
		for _, o := range objs {
			out[o.UID] = sdk.Cell{Text: o.Field("status.sync.status")}
		}
		return out, nil
	})

	t := &testing.T{} // in a real test, the *testing.T of the test function
	h := sdktest.New(t, p, sdktest.Options{Permissions: []string{"k8s:read:applications.argoproj.io"}})
	defer h.Close()
	app := sdktest.MustObject(t, "applications.argoproj.io",
		`{"metadata":{"name":"payments","uid":"a1"},"status":{"sync":{"status":"OutOfSync"}}}`)
	cells, err := h.ComputeColumn("argo.sync", "applications.argoproj.io", app)
	_ = err
	_ = cells["a1"].Text // "OutOfSync"
}
