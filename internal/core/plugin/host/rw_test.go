package host

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	k8stesting "k8s.io/client-go/testing"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// actions returns what reached the API server through the dynamic client.
func (e *env) actions(verb string) []k8stesting.Action {
	var out []k8stesting.Action
	for _, a := range e.cl.Dynamic.Actions() {
		if a.GetVerb() == verb {
			out = append(out, a)
		}
	}
	return out
}

// TestGetLive: the cache answers a plain get, never a live one.
func TestGetLive(t *testing.T) {
	e := newEnv(t)
	a, _ := e.bareAPI(t, "k8s:read:pods")
	if _, err := e.sess.Cache().List(resource.Pods, "default"); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); !cached(e.sess, resource.Pods, "default"); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the cache did not sync")
		}
	}
	for live, want := range map[bool]int{false: 0, true: 1} {
		e.cl.Dynamic.ClearActions()
		res, err := call(a, protocol.MethodK8sGet, protocol.K8sGetParams{Context: "alpha", Kind: "pods", Namespace: "default", Name: "web", Live: live})
		if err != nil || res.(protocol.K8sGetResult).Object.Name != "web" {
			t.Fatalf("live %v: %+v, %v", live, res, err)
		}
		if n := len(e.actions("get")); n != want {
			t.Errorf("live %v: %d requests to the API server, want %d", live, n, want)
		}
	}
}

func TestPatchStatus(t *testing.T) {
	e := newEnv(t)
	e.b.confirmWith(true)
	a, _ := e.bareAPI(t, "k8s:write:pods")
	p := protocol.K8sPatchParams{Context: "alpha", Kind: "pods", Namespace: "default", Name: "web", PatchType: protocol.PatchMerge,
		Patch: json.RawMessage(`{"status":{"reason":"x"}}`), Subresource: "scale"}
	if _, err := call(a, protocol.MethodK8sPatch, p); codeOf(err) != protocol.CodeInvalidParams {
		t.Fatalf("another subresource: %v", err)
	}
	p.Subresource = protocol.SubresourceStatus
	if _, err := call(a, protocol.MethodK8sPatch, p); err != nil {
		t.Fatal(err)
	}
	ps := e.actions("patch")
	if len(ps) == 0 {
		t.Fatal("nothing was patched")
	}
	for _, p := range ps { // the dry run too
		if p.GetSubresource() != "status" {
			t.Errorf("patched %q", p.GetSubresource())
		}
	}
}

// TestApplyClusterScoped: plugins set a default namespace without knowing
// which kinds have none.
func TestApplyClusterScoped(t *testing.T) {
	e := newEnv(t)
	e.b.confirmWith(true)
	a, _ := e.bareAPI(t, "k8s:write:namespaces")
	_, _ = call(a, protocol.MethodK8sApply, protocol.K8sApplyParams{Context: "alpha", Kind: "namespaces",
		Object: json.RawMessage(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"n","namespace":"default"}}`)})
	ps := e.actions("patch")
	if len(ps) == 0 {
		t.Fatal("nothing was applied")
	}
	if p := ps[0].(k8stesting.PatchAction); p.GetNamespace() != "" || strings.Contains(string(p.GetPatch()), `"namespace"`) {
		t.Errorf("applied in %q: %s", p.GetNamespace(), p.GetPatch())
	}
}
