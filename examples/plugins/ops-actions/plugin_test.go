package main

import (
	"net/url"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/theo-mrn/vigie/pkg/sdk"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
	"github.com/theo-mrn/vigie/pkg/sdk/sdktest"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

const deploy = `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"api","namespace":"shop","uid":"d1",
"annotations":{"ops.example.com/acknowledged-note":"stale"}},"spec":{"replicas":2}}`

func newHost(t *testing.T, opts sdktest.Options) *sdktest.Host {
	t.Helper()
	t.Setenv("USER", "jane")
	opts.Manifest = sdktest.LoadManifest(t, "vigie-plugin.yaml")
	if opts.Session.Context == "" {
		opts.Session = protocol.SessionInfo{Context: "prod-eu", Namespace: "shop"}
	}
	return sdktest.New(t, newPlugin(defaultGrafana), opts)
}

func TestManifest(t *testing.T) {
	m := sdktest.LoadManifest(t, "vigie-plugin.yaml")
	if ws := m.Warnings(); len(ws) > 0 {
		t.Fatalf("manifest warnings: %v", ws)
	}
}

func TestOpenInGrafana(t *testing.T) {
	h := newHost(t, sdktest.Options{})
	pod := sdktest.MustObject(t, "pods", `{"metadata":{"name":"api-7d9-x2","namespace":"shop",
		"ownerReferences":[{"kind":"ReplicaSet","name":"api-7d9"}]}}`)
	res, err := h.RunAction("grafana.open", []sdk.Object{pod}, nil)
	if err != nil {
		t.Fatal(err)
	}
	urls := h.OpenedURLs()
	if len(urls) != 1 {
		t.Fatalf("urls: %v", urls)
	}
	u, _ := url.Parse(urls[0])
	if u.Host != "grafana.example.com" || u.Query().Get("var-workload") != "api-7d9" ||
		u.Query().Get("var-cluster") != "prod-eu" || u.Query().Get("var-namespace") != "shop" {
		t.Fatalf("url: %s", urls[0])
	}
	if res.Message != "Opened Grafana for api-7d9-x2" {
		t.Fatal(res.Message)
	}
	if len(h.Prompts()) != 0 {
		t.Fatal("a read-only action needs no confirmation")
	}
}

func TestOpenOutsideTheNetworkPermissionIsRefused(t *testing.T) {
	h := sdktest.New(t, newPlugin("https://grafana.example.com/dashboards/x"), sdktest.Options{
		Manifest: sdktest.LoadManifest(t, "vigie-plugin.yaml"),
	})
	pod := sdktest.MustObject(t, "pods", `{"metadata":{"name":"p","namespace":"shop"}}`)
	_, err := h.RunAction("grafana.open", []sdk.Object{pod}, nil)
	if protocol.CodeOf(err) != protocol.CodePermissionDenied {
		t.Fatalf("got %v", err)
	}
}

func TestAcknowledgeGoesThroughHostConfirmation(t *testing.T) {
	h := newHost(t, sdktest.Options{})
	d := h.AddObjectJSON("deployments.apps", deploy)
	res, err := h.RunAction("ops.ack", []sdk.Object{d}, map[string]string{"note": "looking into it"})
	if err != nil {
		t.Fatal(err)
	}
	// One confirmation, showing the host-computed diff from the dry run.
	prompts := h.Prompts()
	if len(prompts) != 1 || prompts[0].Kind != sdktest.PromptAction ||
		!strings.Contains(prompts[0].Diff, `+      "ops.example.com/acknowledged-by": "jane"`) {
		t.Fatalf("prompts: %+v", prompts)
	}
	// One audited write, covered by that confirmation.
	w := h.Writes()
	if len(w) != 1 || w[0].Prompted || w[0].Reason != "Acknowledge shop/api" {
		t.Fatalf("writes: %+v", w)
	}
	got, _ := h.Object("deployments.apps", "shop", "api")
	ann := got.Annotations()
	if ann["ops.example.com/acknowledged-by"] != "jane" || ann["ops.example.com/acknowledged-note"] != "looking into it" {
		t.Fatalf("annotations: %v", ann)
	}
	if n := h.Notifications(); len(n) != 1 || n[0].Level != "success" || res.Message != "Acknowledged api" {
		t.Fatalf("notify: %+v / %q", n, res.Message)
	}
}

func TestAcknowledgeRemovesStaleNote(t *testing.T) {
	h := newHost(t, sdktest.Options{})
	d := h.AddObjectJSON("deployments.apps", deploy)
	if _, err := h.RunAction("ops.ack", []sdk.Object{d}, nil); err != nil {
		t.Fatal(err)
	}
	got, _ := h.Object("deployments.apps", "shop", "api")
	if _, ok := got.Annotations()["ops.example.com/acknowledged-note"]; ok {
		t.Fatal("stale note kept")
	}
}

func TestAcknowledgeDeclinedOrReadOnly(t *testing.T) {
	h := newHost(t, sdktest.Options{Confirm: func(sdktest.Prompt) bool { return false }})
	d := h.AddObjectJSON("deployments.apps", deploy)
	if _, err := h.RunAction("ops.ack", []sdk.Object{d}, nil); protocol.CodeOf(err) != protocol.CodeRejected {
		t.Fatalf("declined: %v", err)
	}
	if len(h.Writes()) != 0 {
		t.Fatal("nothing must be written")
	}

	ro := newHost(t, sdktest.Options{Session: protocol.SessionInfo{Context: "prod-eu", ReadOnly: true}})
	d = ro.AddObjectJSON("deployments.apps", deploy)
	if _, err := ro.RunAction("ops.ack", []sdk.Object{d}, nil); protocol.CodeOf(err) != protocol.CodeReadOnly {
		t.Fatalf("read-only: %v", err)
	}
}

func TestAcknowledgeSeveral(t *testing.T) {
	h := newHost(t, sdktest.Options{})
	a := h.AddObjectJSON("deployments.apps", deploy)
	b := h.AddObjectJSON("deployments.apps", strings.Replace(deploy, `"api"`, `"web"`, 1))
	res, err := h.RunAction("ops.ack", []sdk.Object{a, b}, nil)
	if err != nil || res.Message != "Acknowledged api, web" {
		t.Fatalf("%+v %v", res, err)
	}
	if w := h.Writes(); len(w) != 2 || w[0].Prompted || w[1].Prompted {
		t.Fatalf("both writes covered by the single confirmation: %+v", w)
	}
}
