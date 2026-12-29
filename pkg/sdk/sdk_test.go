package sdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/theo-mrn/vigie/pkg/sdk"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
	"github.com/theo-mrn/vigie/pkg/sdk/sdktest"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

const testManifest = `apiVersion: vigie.dev/v1
name: kitchen-sink
version: 1.0.0
protocol: 1
runtime: {type: rpc, entrypoint: ./kitchen-sink}
permissions:
  - k8s:read:pods
  - k8s:write:deployments.apps
  - k8s:read:secrets
  - k8s:exec
  - network:https://grafana.example.com/d
  - ui:notify
  - ui:confirm
  - clipboard
contributes:
  columns:
    - {id: ks.phase, kind: pods, title: PHASE}
    - {id: ks.replicas, kind: deployments.apps, title: REPL}
  actions:
    - {id: ks.scale, title: Scale, kinds: [deployments.apps], writes: true, multi: true}
    - {id: ks.remove, title: Remove, kinds: [deployments.apps], destructive: true}
    - {id: ks.open, title: Open, kinds: [pods]}
  detailTabs:
    - {id: ks.tab, title: Tab, kinds: [pods]}
  rules:
    - {id: ks.rule, title: Rule, severity: low, kinds: [pods]}
  findingsProviders:
    - {id: ks.provider, title: Provider}
  commands:
    - {id: ks.cmd, title: Command}
  views:
    - id: ks.view
      title: View
      columns: [{id: name, title: NAME}, {id: n, title: N}]
  statusSegments:
    - {id: ks.status, title: Status}
`

func mustManifest(t *testing.T) *manifest.Manifest {
	t.Helper()
	m, err := manifest.Parse([]byte(testManifest))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

const (
	podJSON    = `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"web-1","namespace":"default","uid":"p1","labels":{"app":"web","app.kubernetes.io/name":"web"}},"spec":{"containers":[{"name":"c","image":"nginx:1.27"}]},"status":{"phase":"Running","restarts":3,"ready":true}}`
	deployJSON = `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"api","namespace":"default","uid":"d1"},"spec":{"replicas":2}}`
	deploy2    = `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"other","namespace":"default","uid":"d2"},"spec":{"replicas":1}}`
	secretJSON = `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"db","namespace":"default"},"data":{"password":"aHVudGVyMg=="}}`
)

// kitchenSink registers one handler per contribution; host API behaviors
// are driven by the tests through the plugin's handlers.
func kitchenSink(t *testing.T) *sdk.Plugin {
	p := sdk.New("kitchen-sink", sdk.WithVersion("1.0.0"))
	p.Column("ks.phase", func(ctx sdk.Context, objs []sdk.Object) (map[string]sdk.Cell, error) {
		out := map[string]sdk.Cell{}
		for _, o := range objs {
			phase := o.Field("status.phase")
			h := sdk.HealthWarn
			if phase == "Running" {
				h = sdk.HealthOK
			}
			out[o.UID] = sdk.Cell{Text: phase, Health: h}
		}
		return out, nil
	}, sdk.MaxAge(1500*time.Millisecond))
	p.Column("ks.replicas", func(ctx sdk.Context, objs []sdk.Object) (map[string]sdk.Cell, error) {
		out := map[string]sdk.Cell{}
		for _, o := range objs {
			out[o.UID] = sdk.Cell{Text: "[" + o.Field("spec.replicas") + "]", Attrs: []sdk.Attr{sdk.Code}}
		}
		return out, nil
	})
	p.Action("ks.scale", sdk.ActionFuncs{
		Preview: func(ctx sdk.Context, tg sdk.Target) (sdk.Preview, error) {
			res, err := ctx.Host().K8sPatch(ctx, tg.Kind, tg.Objects[0].Namespace, tg.Objects[0].Name,
				sdk.MergePatch(map[string]any{"spec": map[string]any{"replicas": 5}}), sdk.WriteOptions{DryRun: true})
			if err != nil {
				return sdk.Preview{}, err
			}
			return sdk.Preview{Summary: "Scale to 5", Diff: res.Diff}, nil
		},
		Run: func(ctx sdk.Context, tg sdk.Target) (sdk.Result, error) {
			for _, o := range tg.Objects {
				if _, err := ctx.Host().K8sPatch(ctx, tg.Kind, o.Namespace, o.Name,
					sdk.MergePatch(map[string]any{"spec": map[string]any{"replicas": 5}}), sdk.WriteOptions{Reason: "scale"}); err != nil {
					return sdk.Result{}, err
				}
			}
			if tg.Params["also"] != "" {
				// Outside the confirmed targets: Vigie asks again.
				if _, err := ctx.Host().K8sPatch(ctx, tg.Kind, "default", tg.Params["also"],
					sdk.MergePatch(map[string]any{"spec": map[string]any{"replicas": 5}}), sdk.WriteOptions{Reason: "also"}); err != nil {
					return sdk.Result{}, err
				}
			}
			return sdk.Result{Message: "scaled"}, nil
		},
	})
	p.Action("ks.remove", sdk.ActionFuncs{Run: func(ctx sdk.Context, tg sdk.Target) (sdk.Result, error) {
		_, err := ctx.Host().K8sDelete(ctx, tg.Kind, tg.Objects[0].Namespace, tg.Objects[0].Name, sdk.DeleteOptions{})
		return sdk.Result{Message: "removed"}, err
	}})
	p.Action("ks.open", sdk.ActionFuncs{Run: func(ctx sdk.Context, tg sdk.Target) (sdk.Result, error) {
		return sdk.Result{}, ctx.Host().OpenURL(ctx, tg.Params["url"])
	}})
	p.DetailTab("ks.tab", func(ctx sdk.Context, o sdk.Object) (sdk.Details, error) {
		if o.Name == "evil" {
			return sdk.Details{Sections: []sdk.Section{{Title: "\x1b[31mred"}}}, nil
		}
		return sdk.Details{Sections: []sdk.Section{{Title: "Labels", Fields: []sdk.Field{
			{Key: "name", Value: o.Labels()["app.kubernetes.io/name"], Link: &sdk.Ref{Kind: "pods", Namespace: o.Namespace, Name: o.Name}},
			{Key: "image", Value: o.Field("spec.containers[0].image"), Attrs: []sdk.Attr{sdk.Code}},
		}}}}, nil
	})
	p.Rule("ks.rule", func(ctx sdk.Context, objs []sdk.Object) ([]sdk.Finding, error) {
		var fs []sdk.Finding
		for _, o := range objs {
			if _, ok := o.Labels()["team"]; !ok {
				fs = append(fs, sdk.Finding{Severity: sdk.SeverityLow, Target: o.Ref(), Title: "no team label"})
			}
		}
		return fs, nil
	})
	p.FindingsProvider("ks.provider", func(ctx sdk.Context, req sdk.FindingsRequest) ([]sdk.Finding, error) {
		return []sdk.Finding{{RuleID: "ext:1", Severity: sdk.SeverityHigh, Target: sdk.Ref{Kind: "pods", Namespace: req.Namespace, Name: "x"}, Title: "external"}}, nil
	})
	p.Command("ks.cmd", func(ctx sdk.Context, inv sdk.Invocation) (sdk.Result, error) {
		_, err := ctx.Host().K8sPatch(ctx, "deployments.apps", "default", "api",
			sdk.MergePatch(map[string]any{"metadata": map[string]any{"labels": map[string]any{"touched": "yes"}}}), sdk.WriteOptions{Reason: "touch"})
		return sdk.Result{Output: "ns=" + inv.Namespace + "\nkind=" + inv.Kind}, err
	})
	p.View("ks.view", func(ctx sdk.Context, req sdk.ViewRequest) ([]sdk.Row, error) {
		pods, err := ctx.Host().K8sList(ctx, "pods", sdk.ListOptions{Namespace: req.Namespace})
		if err != nil {
			return nil, err
		}
		rows := []sdk.Row{}
		for _, o := range pods {
			rows = append(rows, sdk.Row{ID: o.UID, Cells: map[string]sdk.Cell{"name": {Text: o.Name}, "n": {Text: o.Field("status.restarts")}}, Ref: &sdk.Ref{Kind: "pods", Namespace: o.Namespace, Name: o.Name}})
		}
		return rows, nil
	})
	p.StatusSegment("ks.status", func(ctx sdk.Context) (sdk.Cell, error) {
		return sdk.Cell{Text: ctx.KubeContext() + "/" + ctx.Session().Namespace, Health: sdk.HealthBad}, nil
	})
	return p
}

func newHost(t *testing.T, opts sdktest.Options) (*sdktest.Host, *sdk.Plugin) {
	t.Helper()
	if opts.Manifest == nil {
		opts.Manifest = mustManifest(t)
	}
	p := kitchenSink(t)
	return sdktest.New(t, p, opts), p
}

func TestHandshakeCapabilities(t *testing.T) {
	h, _ := newHost(t, sdktest.Options{})
	c := h.Capabilities()
	if len(c.Columns) != 2 || len(c.Actions) != 3 || c.ContextChanged {
		t.Fatalf("capabilities: %+v", c)
	}
}

func TestColumns(t *testing.T) {
	h, _ := newHost(t, sdktest.Options{})
	pod := sdktest.MustObject(t, "pods", podJSON)
	res, err := h.ComputeColumnResult("ks.phase", "pods", pod)
	if err != nil {
		t.Fatal(err)
	}
	if c := res.Values["p1"]; c.Text != "Running" || c.Health != sdk.HealthOK || res.MaxAgeSeconds != 2 {
		t.Fatalf("got %+v", res)
	}
	// Without k8s:read:deployments.apps the objects arrive without content.
	d := sdktest.MustObject(t, "deployments.apps", deployJSON)
	cells, err := h.ComputeColumn("ks.replicas", "deployments.apps", d)
	if err != nil {
		t.Fatal(err)
	}
	if cells["d1"].Text != "[2]" {
		t.Fatalf("k8s:write implies read: %+v", cells)
	}
	h2, _ := newHost(t, sdktest.Options{Permissions: []string{}})
	cells, err = h2.ComputeColumn("ks.phase", "pods", pod)
	if err != nil {
		t.Fatal(err)
	}
	if cells["p1"].Text != "" {
		t.Fatalf("content leaked without permission: %+v", cells)
	}
	if _, err := h.ComputeColumn("ks.phase", "deployments.apps", pod); err == nil {
		t.Fatal("wrong kind must be refused by the fake host")
	}
	if _, err := h.ComputeColumn("nope", "pods", pod); err == nil {
		t.Fatal("undeclared column")
	}
}

func TestDetailsAndInvalidOutput(t *testing.T) {
	h, _ := newHost(t, sdktest.Options{})
	d, err := h.RenderDetails("ks.tab", sdktest.MustObject(t, "pods", podJSON))
	if err != nil {
		t.Fatal(err)
	}
	f := d.Sections[0].Fields
	if f[0].Value != "web" || f[1].Value != "nginx:1.27" || f[0].Link.Name != "web-1" {
		t.Fatalf("got %+v", d)
	}
	evil := sdktest.MustObject(t, "pods", `{"metadata":{"name":"evil","namespace":"default"}}`)
	_, err = h.RenderDetails("ks.tab", evil)
	if protocol.CodeOf(err) != protocol.CodeInternalError || !strings.Contains(err.Error(), "invalid output") {
		t.Fatalf("ANSI must never be sent: %v", err)
	}
}

func TestActionWriteFlow(t *testing.T) {
	h, _ := newHost(t, sdktest.Options{})
	api := h.AddObjectJSON("deployments.apps", deployJSON)
	h.AddObjectJSON("deployments.apps", deploy2)

	pv, err := h.PreviewAction("ks.scale", []sdk.Object{api}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pv.Diff, `-    "replicas": 2`) || !strings.Contains(pv.Diff, `+    "replicas": 5`) {
		t.Fatalf("dry-run diff: %q", pv.Diff)
	}
	if len(h.Writes()) != 0 {
		t.Fatal("dry run must not write")
	}

	res, err := h.RunAction("ks.scale", []sdk.Object{api}, nil)
	if err != nil || res.Message != "scaled" {
		t.Fatalf("run: %+v %v", res, err)
	}
	prompts := h.Prompts()
	if len(prompts) != 1 || prompts[0].Kind != sdktest.PromptAction || prompts[0].Message != "Scale to 5" {
		t.Fatalf("one confirmation, before the run: %+v", prompts)
	}
	w := h.Writes()
	if len(w) != 1 || w[0].Prompted || w[0].Reason != "scale" || w[0].Outcome != protocol.OutcomeApplied {
		t.Fatalf("covered write: %+v", w)
	}
	if o, _ := h.Object("deployments.apps", "default", "api"); o.Field("spec.replicas") != "5" {
		t.Fatal("not applied")
	}

	// Running again: no change, no write recorded, outcome unchanged.
	if _, err := h.RunAction("ks.scale", []sdk.Object{api}, nil); err != nil {
		t.Fatal(err)
	}
	if len(h.Writes()) != 1 {
		t.Fatalf("unchanged writes are not audited: %+v", h.Writes())
	}

	// A write outside the confirmed targets is confirmed on its own.
	if _, err := h.RunAction("ks.scale", []sdk.Object{api}, map[string]string{"also": "other"}); err != nil {
		t.Fatal(err)
	}
	last := h.Writes()[len(h.Writes())-1]
	if !last.Prompted || last.Target.Name != "other" {
		t.Fatalf("uncovered write must be prompted: %+v", last)
	}
}

func TestActionDeclinedAndReadOnly(t *testing.T) {
	h, _ := newHost(t, sdktest.Options{Confirm: func(p sdktest.Prompt) bool { return false }})
	api := h.AddObjectJSON("deployments.apps", deployJSON)
	_, err := h.RunAction("ks.scale", []sdk.Object{api}, nil)
	if protocol.CodeOf(err) != protocol.CodeRejected {
		t.Fatalf("declined: %v", err)
	}
	if len(h.Writes()) != 0 {
		t.Fatal("run must not happen")
	}

	// Approve the action but decline the uncovered write: the plugin sees Rejected.
	h.SetConfirm(func(p sdktest.Prompt) bool { return p.Kind == sdktest.PromptAction })
	h.AddObjectJSON("deployments.apps", deploy2)
	_, err = h.RunAction("ks.scale", []sdk.Object{api}, map[string]string{"also": "other"})
	if protocol.CodeOf(err) != protocol.CodeRejected {
		t.Fatalf("declined write: %v", err)
	}

	ro, _ := newHost(t, sdktest.Options{Session: protocol.SessionInfo{Context: "prod", ReadOnly: true}})
	api = ro.AddObjectJSON("deployments.apps", deployJSON)
	if _, err := ro.RunAction("ks.scale", []sdk.Object{api}, nil); protocol.CodeOf(err) != protocol.CodeReadOnly {
		t.Fatalf("read-only: %v", err)
	}
	if _, err := ro.RunCommand("ks.cmd"); protocol.CodeOf(err) != protocol.CodeReadOnly {
		t.Fatalf("read-only command write: %v", err)
	}
}

func TestDeleteNeedsDestructiveAction(t *testing.T) {
	h, _ := newHost(t, sdktest.Options{})
	api := h.AddObjectJSON("deployments.apps", deployJSON)
	if _, err := h.RunAction("ks.remove", []sdk.Object{api}, nil); err != nil {
		t.Fatal(err)
	}
	w := h.Writes()
	if len(w) != 1 || w[0].Prompted || w[0].Outcome != protocol.OutcomeDeleted {
		t.Fatalf("destructive action covers the delete of its target: %+v", w)
	}
	if !h.Prompts()[0].Destructive {
		t.Fatal("destructive confirmation")
	}
	if _, ok := h.Object("deployments.apps", "default", "api"); ok {
		t.Fatal("not deleted")
	}
}

func TestCommandWritesAreAlwaysConfirmed(t *testing.T) {
	h, _ := newHost(t, sdktest.Options{})
	h.AddObjectJSON("deployments.apps", deployJSON)
	pod := sdktest.MustObject(t, "pods", podJSON)
	res, err := h.RunCommand("ks.cmd", pod)
	if err != nil {
		t.Fatal(err)
	}
	if res.Output != "ns=default\nkind=pods" {
		t.Fatalf("output: %q", res.Output)
	}
	if w := h.Writes(); len(w) != 1 || !w[0].Prompted {
		t.Fatalf("command writes are confirmed: %+v", w)
	}
}

func TestPermissionDenied(t *testing.T) {
	h, _ := newHost(t, sdktest.Options{Permissions: []string{"k8s:read:pods"}})
	_, err := h.RunAction("ks.open", []sdk.Object{sdktest.MustObject(t, "pods", podJSON)}, map[string]string{"url": "https://grafana.example.com/d/x"})
	var perr *protocol.Error
	if !errors.As(err, &perr) || perr.Code != protocol.CodePermissionDenied || perr.Data.Permission != "network:https://grafana.example.com/d/x" {
		t.Fatalf("got %#v", err)
	}
	calls := h.CallsTo(protocol.MethodUIOpenURL)
	if len(calls) != 1 || protocol.CodeOf(calls[0].Err) != protocol.CodePermissionDenied {
		t.Fatalf("calls: %+v", calls)
	}

	full, _ := newHost(t, sdktest.Options{})
	if _, err := full.RunAction("ks.open", []sdk.Object{sdktest.MustObject(t, "pods", podJSON)}, map[string]string{"url": "https://grafana.example.com/d/x?var=1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := full.RunAction("ks.open", []sdk.Object{sdktest.MustObject(t, "pods", podJSON)}, map[string]string{"url": "https://grafana.example.com.evil.io/d"}); protocol.CodeOf(err) != protocol.CodePermissionDenied {
		t.Fatalf("prefix bypass: %v", err)
	}
	if got := full.OpenedURLs(); len(got) != 1 {
		t.Fatalf("urls: %v", got)
	}
}

func TestRulesProvidersViewsStatus(t *testing.T) {
	h, _ := newHost(t, sdktest.Options{})
	pod := sdktest.MustObject(t, "pods", podJSON)
	fs, err := h.CheckRule("ks.rule", pod)
	if err != nil || len(fs) != 1 || fs[0].RuleID != "ks.rule" || fs[0].Target.Name != "web-1" {
		t.Fatalf("rule: %+v %v", fs, err)
	}
	fs, err = h.Findings("ks.provider")
	if err != nil || fs[0].RuleID != "ext:1" || fs[0].Target.Namespace != "default" {
		t.Fatalf("provider: %+v %v", fs, err)
	}
	h.AddObject(pod)
	rows, err := h.ViewRows("ks.view")
	if err != nil || len(rows) != 1 || rows[0].Cells["n"].Text != "3" || rows[0].ID != "p1" {
		t.Fatalf("view: %+v %v", rows, err)
	}
	c, err := h.RenderStatus("ks.status")
	if err != nil || c.Text != "test/default" {
		t.Fatalf("status: %+v %v", c, err)
	}
}

func TestContextChanged(t *testing.T) {
	var got atomic.Value
	p := kitchenSink(t)
	p.OnContextChanged(func(ctx sdk.Context, s sdk.Session) {
		got.Store(s.Context + "/" + s.Namespace + "/" + ctx.KubeContext())
	})
	h := sdktest.New(t, p, sdktest.Options{Manifest: mustManifest(t)})
	if !h.Capabilities().ContextChanged {
		t.Fatal("capability")
	}
	if err := h.ChangeContext(protocol.SessionInfo{Context: "prod", Namespace: "payments"}); err != nil {
		t.Fatal(err)
	}
	sdktest.Eventually(t, func() bool { v, _ := got.Load().(string); return v == "prod/payments/prod" })
	c, err := h.RenderStatus("ks.status")
	if err != nil || c.Text != "prod/payments" {
		t.Fatalf("session follows: %+v %v", c, err)
	}
}

// hostAPIPlugin exposes host calls through a command so tests can drive them.
func hostAPIPlugin(fn func(ctx sdk.Context) (string, error)) (*sdk.Plugin, *manifest.Manifest) {
	p := sdk.New("api")
	p.Command("run", func(ctx sdk.Context, _ sdk.Invocation) (sdk.Result, error) {
		out, err := fn(ctx)
		return sdk.Result{Output: out}, err
	})
	m, _ := manifest.Parse([]byte(`apiVersion: vigie.dev/v1
name: api
version: 1.0.0
protocol: 1
runtime: {type: rpc, entrypoint: x}
permissions: [k8s:read:pods, k8s:read:secrets, k8s:write:secrets, k8s:exec, ui:notify, ui:confirm, clipboard]
contributes:
  commands: [{id: run, title: Run}]
`))
	return p, m
}

func TestHostAPIReadsAndSecrets(t *testing.T) {
	p, m := hostAPIPlugin(func(ctx sdk.Context) (string, error) {
		pods, err := ctx.Host().K8sList(ctx, "pods", sdk.ListOptions{LabelSelector: "app=web"})
		if err != nil {
			return "", err
		}
		all, err := ctx.Host().K8sList(ctx, "pods", sdk.ListOptions{Limit: 1})
		if err != nil {
			return "", err
		}
		s, err := ctx.Host().K8sGet(ctx, "secrets", "default", "db")
		if err != nil {
			return "", err
		}
		_, err = ctx.Host().K8sGet(ctx, "pods", "default", "missing")
		return strings.Join([]string{
			pods[0].Name, string(rune('0' + len(pods))), string(rune('0' + len(all))),
			s.Field("data.password"), protocol.CodeOf(err).String(),
		}, ","), nil
	})
	h := sdktest.New(t, p, sdktest.Options{Manifest: m})
	h.AddObjectJSON("pods", podJSON)
	h.AddObjectJSON("pods", `{"metadata":{"name":"db-0","namespace":"default","labels":{"app":"db"}}}`)
	h.AddObjectJSON("secrets", secretJSON)
	res, err := h.RunCommand("run")
	if err != nil {
		t.Fatal(err)
	}
	if res.Output != "web-1,1,1,"+protocol.MaskedValue+",NotFound" {
		t.Fatalf("got %q", res.Output)
	}

	// With k8s:secrets, values are revealed.
	p2, m2 := hostAPIPlugin(func(ctx sdk.Context) (string, error) {
		s, err := ctx.Host().K8sGet(ctx, "secrets", "default", "db")
		return s.Field("data.password"), err
	})
	h2 := sdktest.New(t, p2, sdktest.Options{Manifest: m2, Permissions: append(m2.Permissions, "k8s:secrets")})
	h2.AddObjectJSON("secrets", secretJSON)
	if res, err := h2.RunCommand("run"); err != nil || res.Output != "aHVudGVyMg==" {
		t.Fatalf("reveal: %+v %v", res, err)
	}
}

func TestMaskedValueCannotBeWrittenBack(t *testing.T) {
	p, m := hostAPIPlugin(func(ctx sdk.Context) (string, error) {
		s, err := ctx.Host().K8sGet(ctx, "secrets", "default", "db")
		if err != nil {
			return "", err
		}
		var obj map[string]any
		if err := s.Decode(&obj); err != nil {
			return "", err
		}
		_, err = ctx.Host().K8sApply(ctx, "secrets", obj, sdk.ApplyOptions{})
		return "", err
	})
	h := sdktest.New(t, p, sdktest.Options{Manifest: m})
	h.AddObjectJSON("secrets", secretJSON)
	_, err := h.RunCommand("run")
	var perr *protocol.Error
	if !errors.As(err, &perr) || perr.Code != protocol.CodeBlocked || perr.Data.Reason != "masked-secret-value" {
		t.Fatalf("got %v", err)
	}
	if o, _ := h.Object("secrets", "default", "db"); o.Field("data.password") != "aHVudGVyMg==" {
		t.Fatal("secret was overwritten")
	}
}

func TestHostAPIUIStorageExec(t *testing.T) {
	type state struct{ N int }
	p, m := hostAPIPlugin(func(ctx sdk.Context) (string, error) {
		host := ctx.Host()
		if err := host.Notify(ctx, sdk.LevelWarn, "careful"); err != nil {
			return "", err
		}
		ok, err := host.Confirm(ctx, sdk.ConfirmRequest{Title: "Sure?", Destructive: true})
		if err != nil || !ok {
			return "", errors.Join(err, errors.New("not confirmed"))
		}
		if err := host.ClipboardWrite(ctx, "copied"); err != nil {
			return "", err
		}
		st := host.Storage()
		var s state
		found, err := st.Get(ctx, "state", &s)
		if err != nil || found {
			return "", errors.Join(err, errors.New("unexpected state"))
		}
		if err := st.Set(ctx, "state", state{N: 7}); err != nil {
			return "", err
		}
		if found, err := st.Get(ctx, "state", &s); err != nil || !found || s.N != 7 {
			return "", errors.Join(err, errors.New("state not stored"))
		}
		if err := st.Set(ctx, "bad key!", 1); protocol.CodeOf(err) != protocol.CodeInvalidParams {
			return "", errors.New("bad key accepted")
		}
		if err := st.Set(ctx, "big", strings.Repeat("x", protocol.DefaultStorageValueBytes)); protocol.CodeOf(err) != protocol.CodeLimitExceeded {
			return "", errors.New("big value accepted")
		}
		if err := st.Delete(ctx, "missing"); err != nil {
			return "", err
		}
		res, err := host.K8sExec(ctx, sdk.ExecRequest{Namespace: "default", Pod: "web-1", Command: []string{"date"}})
		if err != nil {
			return "", err
		}
		return res.Stdout, nil
	})
	h := sdktest.New(t, p, sdktest.Options{Manifest: m})
	h.Handle(protocol.MethodK8sExec, func(params json.RawMessage) (any, error) {
		var ep protocol.K8sExecParams
		_ = json.Unmarshal(params, &ep)
		return protocol.K8sExecResult{Stdout: "ran " + strings.Join(ep.Command, " ")}, nil
	})
	res, err := h.RunCommand("run")
	if err != nil || res.Output != "ran date" {
		t.Fatalf("got %+v %v", res, err)
	}
	if n := h.Notifications(); len(n) != 1 || n[0].Level != "warn" || n[0].Message != "careful" {
		t.Fatalf("notifications: %+v", n)
	}
	if c := h.Clipboard(); len(c) != 1 || c[0] != "copied" {
		t.Fatalf("clipboard: %v", c)
	}
	if v, ok := h.Stored("state"); !ok || string(v) != `{"N":7}` {
		t.Fatalf("storage: %s", v)
	}
	if pr := h.Prompts(); len(pr) != 1 || pr[0].Kind != sdktest.PromptConfirm || !pr[0].Destructive {
		t.Fatalf("prompts: %+v", pr)
	}
}

func TestWatch(t *testing.T) {
	events := make(chan string, 16)
	var watch atomic.Pointer[sdk.Watch]
	p, m := hostAPIPlugin(func(ctx sdk.Context) (string, error) {
		w, err := ctx.Host().K8sWatch(ctx, "pods", sdk.WatchOptions{Namespace: "default"})
		if err != nil {
			return "", err
		}
		watch.Store(w)
		go func() {
			for ev := range w.Events() {
				events <- ev.Type + ":" + ev.Object.Name + ":" + ev.Object.Field("status.phase")
			}
			events <- "closed"
		}()
		return w.ID(), nil
	})
	h := sdktest.New(t, p, sdktest.Options{Manifest: m})
	h.AddObjectJSON("pods", podJSON)
	if _, err := h.RunCommand("run"); err != nil {
		t.Fatal(err)
	}
	next := func() string {
		select {
		case e := <-events:
			return e
		case <-time.After(2 * time.Second):
			t.Fatal("no event")
			return ""
		}
	}
	if e := next(); e != "added:web-1:Running" {
		t.Fatalf("initial: %s", e)
	}
	h.AddObjectJSON("pods", strings.Replace(podJSON, "Running", "Failed", 1))
	if e := next(); e != "modified:web-1:Failed" {
		t.Fatalf("modified: %s", e)
	}
	h.AddObjectJSON("pods", `{"metadata":{"name":"elsewhere","namespace":"kube-system"}}`)
	h.RemoveObject("pods", "default", "web-1")
	if e := next(); e != "deleted:web-1:Failed" {
		t.Fatalf("deleted (other namespaces filtered): %s", e)
	}
	h.CloseWatches(protocol.NewError(protocol.CodeUnavailable, "context closed"))
	if e := next(); e != "closed" {
		t.Fatalf("closed: %s", e)
	}
	if protocol.CodeOf(watch.Load().Err()) != protocol.CodeUnavailable {
		t.Fatalf("Err: %v", watch.Load().Err())
	}
}

func TestWatchStopAndLimit(t *testing.T) {
	var ids []string
	p, m := hostAPIPlugin(func(ctx sdk.Context) (string, error) {
		var last error
		for range 3 {
			w, err := ctx.Host().K8sWatch(ctx, "pods", sdk.WatchOptions{SkipInitial: true})
			if err != nil {
				last = err
				break
			}
			ids = append(ids, w.ID())
			defer w.Stop()
		}
		return protocol.CodeOf(last).String(), nil
	})
	limits := protocol.DefaultLimits()
	limits.MaxWatches = 2
	h := sdktest.New(t, p, sdktest.Options{Manifest: m, Limits: &limits})
	res, err := h.RunCommand("run")
	if err != nil || res.Output != "LimitExceeded" || len(ids) != 2 {
		t.Fatalf("got %+v %v %v", res, err, ids)
	}
	if n := len(h.CallsTo(protocol.MethodK8sUnwatch)); n != 2 {
		t.Fatalf("Stop must unwatch: %d", n)
	}
}

func TestHandlerDeadlineFromLimits(t *testing.T) {
	p := sdk.New("slow")
	p.Column("slow.c", func(ctx sdk.Context, objs []sdk.Object) (map[string]sdk.Cell, error) {
		if _, ok := ctx.Deadline(); !ok {
			return nil, errors.New("no deadline")
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	limits := protocol.DefaultLimits()
	limits.TimeoutsMs[protocol.MethodColumnsCompute] = 30
	h := sdktest.New(t, p, sdktest.Options{Limits: &limits})
	_, err := h.ComputeColumn("slow.c", "pods")
	if protocol.CodeOf(err) != protocol.CodeTimeout {
		t.Fatalf("got %v", err)
	}
}

func TestHandlerPanicIsContained(t *testing.T) {
	p := sdk.New("panicky")
	p.Column("c", func(ctx sdk.Context, objs []sdk.Object) (map[string]sdk.Cell, error) { panic("boom") })
	p.StatusSegment("s", func(ctx sdk.Context) (sdk.Cell, error) { return sdk.Cell{Text: "ok"}, nil })
	h := sdktest.New(t, p, sdktest.Options{})
	if _, err := h.ComputeColumn("c", "pods"); protocol.CodeOf(err) != protocol.CodeInternalError {
		t.Fatalf("got %v", err)
	}
	if c, err := h.RenderStatus("s"); err != nil || c.Text != "ok" {
		t.Fatal("plugin must survive a panicking handler")
	}
}

func TestRegistrationErrors(t *testing.T) {
	p := sdk.New("bad")
	p.Column("", func(sdk.Context, []sdk.Object) (map[string]sdk.Cell, error) { return nil, nil })
	p.Rule("r", nil)
	p.Command("c", func(sdk.Context, sdk.Invocation) (sdk.Result, error) { return sdk.Result{}, nil })
	p.Command("c", func(sdk.Context, sdk.Invocation) (sdk.Result, error) { return sdk.Result{}, nil })
	p.Action("a", sdk.ActionFuncs{})
	p.OnContextChanged(nil)
	a, b := pipe()
	defer b.Close()
	err := p.ServeConn(context.Background(), a)
	for _, want := range []string{"empty ID", `rule "r" has no handler`, `command "c" registered twice`, `action "a" has no handler`, "nil context-changed"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}

// rawHost drives a plugin by hand, below sdktest.
func rawHost(t *testing.T, p *sdk.Plugin) (*protocol.Conn, chan error) {
	t.Helper()
	a, b := pipe()
	errc := make(chan error, 1)
	go func() { errc <- p.ServeConn(context.Background(), b) }()
	conn := protocol.NewConn(a, protocol.ConnOptions{})
	t.Cleanup(func() { _ = conn.Close() })
	return conn, errc
}

func TestLifecycleRules(t *testing.T) {
	p := sdk.New("life")
	p.StatusSegment("s", func(ctx sdk.Context) (sdk.Cell, error) { return sdk.Cell{Text: "x"}, nil })
	conn, errc := rawHost(t, p)
	ctx := context.Background()

	err := conn.Call(ctx, protocol.MethodStatusRender, protocol.StatusRenderParams{Segment: "s"}, nil)
	if protocol.CodeOf(err) != protocol.CodeNotInitialized {
		t.Fatalf("before initialize: %v", err)
	}
	err = conn.Call(ctx, protocol.MethodInitialize, protocol.InitializeParams{Protocol: 99, SupportedProtocols: []int{98, 99}}, nil)
	if protocol.CodeOf(err) != protocol.CodeUnsupportedProtocol {
		t.Fatalf("negotiation: %v", err)
	}
	var res protocol.InitializeResult
	if err := conn.Call(ctx, protocol.MethodInitialize, protocol.InitializeParams{Protocol: 2, SupportedProtocols: []int{1, 2}}, &res); err != nil {
		t.Fatal(err)
	}
	if res.Protocol != 1 || res.Plugin.Name != "life" || res.Capabilities.StatusSegments[0] != "s" {
		t.Fatalf("result: %+v", res)
	}
	if err := conn.Call(ctx, protocol.MethodInitialize, protocol.InitializeParams{Protocol: 1}, nil); protocol.CodeOf(err) != protocol.CodeInvalidRequest {
		t.Fatalf("second initialize: %v", err)
	}
	if err := conn.Call(ctx, "nope/nope", nil, nil); protocol.CodeOf(err) != protocol.CodeMethodNotFound {
		t.Fatalf("unknown method: %v", err)
	}
	if err := conn.Call(ctx, protocol.MethodShutdown, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := conn.Call(ctx, protocol.MethodStatusRender, protocol.StatusRenderParams{Segment: "s"}, nil); protocol.CodeOf(err) != protocol.CodeNotInitialized {
		t.Fatalf("after shutdown: %v", err)
	}
	if err := conn.Notify(ctx, protocol.MethodExit, nil); err != nil {
		t.Fatal(err)
	}
	if err := <-errc; err != nil {
		t.Fatalf("clean exit: %v", err)
	}
}

func TestExitWithoutShutdownAndLostHost(t *testing.T) {
	p := sdk.New("life")
	conn, errc := rawHost(t, p)
	if err := conn.Notify(context.Background(), protocol.MethodExit, nil); err != nil {
		t.Fatal(err)
	}
	if err := <-errc; !errors.Is(err, sdk.ErrExitWithoutShutdown) {
		t.Fatalf("got %v", err)
	}

	p2 := sdk.New("life2")
	conn2, errc2 := rawHost(t, p2)
	_ = conn2.Close()
	if err := <-errc2; err == nil || !strings.Contains(err.Error(), "connection to Vigie lost") {
		t.Fatalf("got %v", err)
	}
}

func TestHostCallsOutsideServe(t *testing.T) {
	p := sdk.New("idle")
	if _, err := p.Host().K8sGet(context.Background(), "pods", "a", "b"); !errors.Is(err, sdk.ErrNotServing) {
		t.Fatalf("got %v", err)
	}
	if _, err := p.Host().K8sWatch(context.Background(), "pods", sdk.WatchOptions{}); !errors.Is(err, sdk.ErrNotServing) {
		t.Fatalf("got %v", err)
	}
}

type duplex struct {
	r *io.PipeReader
	w *io.PipeWriter
}

func (d duplex) Read(p []byte) (int, error)  { return d.r.Read(p) }
func (d duplex) Write(p []byte) (int, error) { return d.w.Write(p) }
func (d duplex) Close() error {
	_ = d.r.Close()
	return d.w.Close()
}

func pipe() (a, b io.ReadWriteCloser) {
	ar, bw := io.Pipe()
	br, aw := io.Pipe()
	return duplex{r: ar, w: aw}, duplex{r: br, w: bw}
}

func TestPreviewedWritesAreCovered(t *testing.T) {
	p := sdk.New("multi")
	patch := func(v string) sdk.Patch {
		return sdk.MergePatch(map[string]any{"metadata": map[string]any{"labels": map[string]any{"v": v}}})
	}
	p.Action("m.act", sdk.ActionFuncs{
		Preview: func(ctx sdk.Context, _ sdk.Target) (sdk.Preview, error) {
			_, err := ctx.Host().K8sPatch(ctx, "pods", "default", "web", patch("1"), sdk.WriteOptions{DryRun: true})
			return sdk.Preview{Summary: "label web"}, err
		},
		Run: func(ctx sdk.Context, tg sdk.Target) (sdk.Result, error) {
			_, err := ctx.Host().K8sPatch(ctx, "pods", "default", "web", patch(tg.Params["v"]), sdk.WriteOptions{Reason: "label"})
			return sdk.Result{}, err
		},
	})
	h := sdktest.New(t, p, sdktest.Options{Permissions: []string{"k8s:write:pods"}})
	h.AddObjectJSON("pods", `{"metadata":{"name":"web","namespace":"default"}}`)
	target := []sdk.Object{h.AddObjectJSON("pods", `{"metadata":{"name":"selected","namespace":"default"}}`)}
	for v, prompted := range map[string]bool{"1": false, "2": true} {
		if _, err := h.RunAction("m.act", target, map[string]string{"v": v}); err != nil {
			t.Fatal(err)
		}
		w := h.Writes()
		if last := w[len(w)-1]; last.Prompted != prompted {
			t.Errorf("write of %q: prompted = %v, want %v", v, last.Prompted, prompted)
		}
	}
	if ps := h.Prompts(); !strings.Contains(ps[0].Diff, "# pods/default/web") {
		t.Errorf("the confirmation shows the dry-run diffs: %+v", ps[0])
	}
}

func TestRateLimitedCallsAreRetried(t *testing.T) {
	p := sdk.New("busy")
	p.StatusSegment("b.s", func(ctx sdk.Context) (sdk.Cell, error) {
		_, err := ctx.Host().K8sList(ctx, "pods", sdk.ListOptions{})
		return sdk.Cell{Text: "ok"}, err
	})
	h := sdktest.New(t, p, sdktest.Options{Permissions: []string{"k8s:read:pods"}})
	calls := 0
	h.Handle(protocol.MethodK8sList, func(json.RawMessage) (any, error) {
		if calls++; calls < 3 {
			return nil, protocol.NewError(protocol.CodeRateLimited, "slow down").WithData(protocol.ErrorData{RetryAfterMs: 1})
		}
		return protocol.K8sListResult{}, nil
	})
	if _, err := h.RenderStatus("b.s"); err != nil || calls != 3 {
		t.Fatalf("calls = %d, err = %v", calls, err)
	}
}

func TestSettingsLogsProxy(t *testing.T) {
	type settings struct {
		Currency string
		Price    float64
	}
	var got settings
	var serr error
	p, m := hostAPIPlugin(func(ctx sdk.Context) (string, error) {
		got = settings{Currency: "USD", Price: 1}
		if serr = ctx.Settings(&got); serr != nil {
			return "", nil
		}
		logs, err := ctx.Host().K8sLogs(ctx, sdk.LogsRequest{Namespace: "n", Pod: "p", TailLines: 3})
		if err != nil {
			return "", err
		}
		res, err := ctx.Host().K8sProxy(ctx, sdk.ProxyRequest{Kind: "pods", Namespace: "n", Name: "p", Port: 9187, Path: "/metrics"})
		return logs.Text + string(res.Body), err
	})
	m.Permissions = append(m.Permissions, "k8s:logs", "k8s:proxy:pods:9187")
	run := func(s any) string {
		t.Helper()
		h := sdktest.New(t, p, sdktest.Options{Manifest: m, Settings: s})
		h.Handle(protocol.MethodK8sLogs, func(raw json.RawMessage) (any, error) {
			var p protocol.K8sLogsParams
			if err := json.Unmarshal(raw, &p); err != nil || p.TailLines != 3 || p.Pod != "p" {
				t.Errorf("params %+v, %v", p, err)
			}
			return protocol.K8sLogsResult{Text: "line\n"}, nil
		})
		h.Handle(protocol.MethodK8sProxy, func(json.RawMessage) (any, error) {
			return protocol.K8sProxyResult{Status: 200, Body: []byte("lag 0")}, nil
		})
		res, err := h.RunCommand("run")
		if err != nil {
			t.Fatal(err)
		}
		h.Close()
		return res.Output
	}
	if out := run(map[string]any{"currency": "EUR"}); out != "line\nlag 0" || got != (settings{Currency: "EUR", Price: 1}) || serr != nil {
		t.Errorf("got %q, %+v, %v", out, got, serr)
	}
	run(map[string]any{"curency": "EUR"})
	if serr == nil || !strings.Contains(serr.Error(), "plugins.settings."+m.Name+" in config.yaml") || !strings.Contains(serr.Error(), "curency") {
		t.Errorf("misspelled setting: %v", serr)
	}
}
