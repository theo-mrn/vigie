package main

import (
	"testing"

	"go.uber.org/goleak"

	"github.com/theo-mrn/vigie/pkg/sdk"
	"github.com/theo-mrn/vigie/pkg/sdk/sdktest"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

func newHost(t *testing.T) *sdktest.Host {
	t.Helper()
	return sdktest.New(t, newPlugin(), sdktest.Options{Manifest: sdktest.LoadManifest(t, "vigie-plugin.yaml")})
}

func TestManifest(t *testing.T) {
	m := sdktest.LoadManifest(t, "vigie-plugin.yaml")
	if ws := m.Warnings(); len(ws) > 0 {
		t.Fatalf("manifest warnings: %v", ws)
	}
}

func TestTeamLabel(t *testing.T) {
	h := newHost(t)
	objs := []sdk.Object{
		sdktest.MustObject(t, "pods", `{"metadata":{"name":"ok","namespace":"a","labels":{"team":"payments"}}}`),
		sdktest.MustObject(t, "pods", `{"metadata":{"name":"bare","namespace":"a"}}`),
		sdktest.MustObject(t, "pods", `{"metadata":{"name":"blank","namespace":"a","labels":{"team":" "}}}`),
		sdktest.MustObject(t, "pods", `{"metadata":{"name":"owned","namespace":"a","ownerReferences":[{"kind":"ReplicaSet","name":"x"}]}}`),
	}
	fs, err := h.CheckRule("policy.team-label", objs...)
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) != 2 || fs[0].Target.Name != "bare" || fs[1].Target.Name != "blank" {
		t.Fatalf("findings: %+v", fs)
	}
	if fs[0].RuleID != "policy.team-label" || fs[0].Severity != sdk.SeverityMedium || fs[0].Fix == "" {
		t.Fatalf("finding: %+v", fs[0])
	}

	d := sdktest.MustObject(t, "deployments.apps", `{"metadata":{"name":"api","namespace":"a"}}`)
	if fs, err := h.CheckRule("policy.team-label", d); err != nil || len(fs) != 1 {
		t.Fatalf("deployments: %+v %v", fs, err)
	}
}

func TestInternalRegistry(t *testing.T) {
	h := newHost(t)
	pod := sdktest.MustObject(t, "pods", `{"metadata":{"name":"web","namespace":"a"},"spec":{
		"initContainers":[{"name":"init","image":"busybox:1.36"}],
		"containers":[
			{"name":"app","image":"registry.internal/shop/web:1.4"},
			{"name":"port","image":"registry.internal:5000/shop/sidecar:2"},
			{"name":"lookalike","image":"registry.internal.evil.io/shop/web:1.4"},
			{"name":"nested","image":"ghcr.io/registry.internal/x:1"},
			{"name":"hub","image":"nginx"}
		]}}`)
	fs, err := h.CheckRule("policy.internal-registry", pod)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"container init uses image busybox:1.36 from outside registry.internal":                                "image: registry.internal/busybox:1.36",
		"container lookalike uses image registry.internal.evil.io/shop/web:1.4 from outside registry.internal": "image: registry.internal/shop/web:1.4",
		"container nested uses image ghcr.io/registry.internal/x:1 from outside registry.internal":             "image: registry.internal/registry.internal/x:1",
		"container hub uses image nginx from outside registry.internal":                                        "image: registry.internal/nginx",
	}
	if len(fs) != len(want) {
		t.Fatalf("findings: %+v", fs)
	}
	for _, f := range fs {
		if fix, ok := want[f.Title]; !ok || f.Fix != fix || f.Severity != sdk.SeverityHigh {
			t.Errorf("unexpected finding %q (fix %q)", f.Title, f.Fix)
		}
	}

	d := sdktest.MustObject(t, "deployments.apps", `{"metadata":{"name":"api","namespace":"a"},
		"spec":{"template":{"spec":{"containers":[{"name":"api","image":"docker.io/library/api:1"}]}}}}`)
	if fs, err := h.CheckRule("policy.internal-registry", d); err != nil || len(fs) != 1 || fs[0].Target.Kind != "deployments.apps" {
		t.Fatalf("deployments: %+v %v", fs, err)
	}
}

func TestCompliantBatchHasNoFindings(t *testing.T) {
	h := newHost(t)
	var objs []sdk.Object
	for _, name := range []string{"a", "b", "c"} {
		objs = append(objs, sdktest.MustObject(t, "pods", `{"metadata":{"name":"`+name+`","namespace":"x","labels":{"team":"core"}},
			"spec":{"containers":[{"name":"c","image":"registry.internal/core/`+name+`:1"}]}}`))
	}
	for _, rule := range []string{"policy.team-label", "policy.internal-registry"} {
		if fs, err := h.CheckRule(rule, objs...); err != nil || len(fs) != 0 {
			t.Fatalf("%s: %+v %v", rule, fs, err)
		}
	}
}
