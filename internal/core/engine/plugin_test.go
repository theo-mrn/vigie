package engine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/audit"
	"github.com/theo-mrn/vigie/internal/core/cluster/clustertest"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/plugin"
	pluginbuiltin "github.com/theo-mrn/vigie/internal/core/plugin/builtin"
	"github.com/theo-mrn/vigie/internal/core/plugin/host"
	"github.com/theo-mrn/vigie/internal/core/plugin/plugintest"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

var appGVR = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}

// buildExamples builds the example plugins into dir/<name> (manifest +
// bin/<name>, as installed).
func buildExamples(t *testing.T, names ...string) string {
	t.Helper()
	if testing.Short() {
		t.Skip("builds the example plugins")
	}
	root, err := filepath.Abs("../../../examples/plugins")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	var wg sync.WaitGroup
	errs := make([]error, len(names))
	for i, n := range names {
		wg.Go(func() {
			dst := filepath.Join(dir, n)
			if err := os.MkdirAll(filepath.Join(dst, "bin"), 0o700); err != nil {
				errs[i] = err
				return
			}
			b, err := os.ReadFile(filepath.Join(root, n, "vigie-plugin.yaml"))
			if err == nil {
				err = os.WriteFile(filepath.Join(dst, "vigie-plugin.yaml"), b, 0o600)
			}
			if err != nil {
				errs[i] = err
				return
			}
			cmd := exec.Command("go", "build", "-o", filepath.Join(dst, "bin", n+exeSuffix), ".")
			cmd.Dir = filepath.Join(root, n)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("build %s: %v\n%s", n, err, out)
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

type pluginAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
}

func (a *pluginAudit) Record(_ context.Context, e audit.Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, e)
	return nil
}

func (a *pluginAudit) all() []audit.Entry {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.entries)
}

func toUnstr(t *testing.T, o runtime.Object) *unstructured.Unstructured {
	t.Helper()
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
	if err != nil {
		t.Fatal(err)
	}
	return &unstructured.Unstructured{Object: m}
}

func pluginCluster(t *testing.T) *clustertest.Cluster {
	t.Helper()
	labels := map[string]string{"app": "api"}
	deploy := &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "payments", UID: "uid-deploy-api", ResourceVersion: "1", Labels: labels},
		Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "api", Image: "docker.io/api:1"}}},
		}},
	}
	pod := &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: "api-1", Namespace: "payments", UID: "uid-api-1", ResourceVersion: "1", Labels: labels},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "api", Image: "docker.io/api:1"}}},
	}
	app := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
		"metadata": map[string]any{"name": "shop", "namespace": "argocd", "uid": "uid-app-shop", "resourceVersion": "1"},
		"status":   map[string]any{"sync": map[string]any{"status": "Synced"}, "health": map[string]any{"status": "Healthy"}},
	}}
	crds := []clustertest.CRD{{GVR: appGVR, Kind: "Application", Namespaced: true}}
	cl := clustertest.NewCluster([]runtime.Object{deploy, pod,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "payments"}}}, crds, toUnstr(t, deploy), app, appCRD())
	plugintest.InstallDryRun(cl.Dynamic)
	return cl
}

func appCRD() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
		"metadata": map[string]any{"name": "applications.argoproj.io"},
		"spec": map[string]any{"group": "argoproj.io", "names": map[string]any{"kind": "Application", "plural": "applications"},
			"scope": "Namespaced", "versions": []any{map[string]any{"name": "v1alpha1", "served": true, "storage": true}}},
	}}
}

func cellOf(s Snapshot, colID, rowName string) (render.Cell, bool) {
	idx := slices.IndexFunc(s.Columns, func(c render.Column) bool { return c.ID == colID })
	for _, r := range s.Rows {
		if r.Name == rowName && idx >= 0 && idx < len(r.Cells) {
			return r.Cells[idx], true
		}
	}
	return render.Cell{}, false
}

func nextUIEvent(t *testing.T, e Engine, kind UIEventKind) UIEvent {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case ev := <-e.UIEvents():
			if ev.Kind == kind {
				return ev
			}
		case <-timeout:
			t.Fatalf("no UI event of kind %d", kind)
			return UIEvent{}
		}
	}
}

// TestPluginExitCriterion is the phase 6 exit criterion: example plugins
// (column, action, rule) are discovered, need a grant, then work through
// the engine; writes are confirmed (by the action plan) and audited.
func TestPluginExitCriterion(t *testing.T) {
	dir := buildExamples(t, "argo-sync", "company-policy", "ops-actions")
	st := plugintest.NewStore(t.TempDir())
	for _, n := range []string{"argo-sync", "company-policy", "ops-actions"} {
		st.Add(t, filepath.Join(dir, n))
	}
	builtins, err := pluginbuiltin.Plugins()
	if err != nil {
		t.Fatal(err)
	}
	reg := action.NewRegistry()
	au := &pluginAudit{}
	ex := action.NewExecutor(reg, action.ExecutorOptions{Audit: au})
	mgr := plugin.New(plugin.Options{Store: st, Actions: reg, Executor: ex, Builtins: builtins, VigieVersion: "0.6.0"})
	env := newEnv(t, func(o *Options) {
		o.Actions, o.Executor, o.Plugins = reg, ex, mgr
	}, map[string]*clustertest.Cluster{"alpha": pluginCluster(t), "beta": newCluster()})
	e := env.e
	ctx := t.Context()

	// Discovered, waiting for consent: nothing registered.
	states := map[string]PluginState{}
	details := map[string]string{}
	for _, p := range e.Plugins() {
		states[p.Name] = p.State
		details[p.Name] = p.StateDetail
	}
	want := map[string]PluginState{"argo-sync": PluginNeedsGrant, "company-policy": PluginNeedsGrant, "ops-actions": PluginNeedsGrant, pluginbuiltin.PodsName: PluginStopped}
	for n, s := range want {
		if states[n] != s {
			t.Fatalf("plugin states = %v (details %q)", states, details)
		}
	}
	deploy := resource.Kind{GVR: schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}, Namespaced: true}
	if slices.ContainsFunc(e.Actions(deploy), func(d action.Descriptor) bool { return d.ID == "ops.ack" }) {
		t.Fatal("action registered before the grant")
	}
	for _, n := range []string{"argo-sync", "company-policy", "ops-actions"} {
		if err := e.GrantPlugin(n); err != nil {
			t.Fatal(err)
		}
	}

	// Column: argo.sync on applications.
	appKind := resource.Kind{GVR: appGVR, Namespaced: true, CRD: true}
	apps := waitList(t, e, Query{Kind: appKind}, func(s Snapshot) bool {
		c, ok := cellOf(s, "argo.sync", "shop")
		return ok && strings.HasPrefix(c.Text, "Synced")
	})
	if i := slices.IndexFunc(apps.Columns, func(c render.Column) bool { return c.ID == "argo.sync" }); apps.Columns[i].Source != contrib.Plugin("argo-sync") {
		t.Fatalf("column source = %v", apps.Columns[i].Source)
	}

	// Dogfood column on pods (wide, after the built-in columns).
	pods := waitList(t, e, Query{Kind: resource.Pods, Namespace: "payments"}, func(s Snapshot) bool {
		c, ok := cellOf(s, pluginbuiltin.LastRestartColumn, "api-1")
		return ok && !c.Pending
	})
	if c, _ := cellOf(pods, pluginbuiltin.LastRestartColumn, "api-1"); c.Text != "-" {
		t.Fatalf("last restart cell = %+v", c)
	}

	// Rule: company-policy findings in the SEC engine.
	podRef := resource.Ref{Kind: "pods", Namespace: "payments", Name: "api-1", UID: "uid-api-1"}
	deadline := time.Now().Add(15 * time.Second)
	for {
		fs := e.Findings(podRef)
		if slices.ContainsFunc(fs, func(f securityFinding) bool {
			return f.RuleID == "policy.team-label" && f.Source == "plugin:company-policy"
		}) &&
			slices.ContainsFunc(fs, func(f securityFinding) bool { return f.RuleID == "policy.internal-registry" }) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("plugin findings missing: %+v", fs)
		}
		e.List(Query{Kind: resource.Pods, Namespace: "payments"})
		time.Sleep(20 * time.Millisecond)
	}

	// Action: ops.ack plans with Vigie's diff of the plugin's dry run,
	// executes without a second prompt (covered by the run token), audits.
	descs := e.Actions(deploy)
	i := slices.IndexFunc(descs, func(d action.Descriptor) bool { return d.ID == "ops.ack" })
	if i < 0 || descs[i].Source != contrib.Plugin("ops-actions") || !descs[i].Writes {
		t.Fatalf("actions = %+v", descs)
	}
	if slices.ContainsFunc(descs, func(d action.Descriptor) bool { return strings.HasPrefix(d.ID, "internal.") }) {
		t.Fatal("internal plugin actions listed")
	}
	target := action.Target{Kind: deploy, Refs: []resource.Ref{{Kind: "deployments.apps", Namespace: "payments", Name: "api"}}}
	plan, err := e.Plan(ctx, "ops.ack", target)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Confirm != action.ConfirmYesNo || !strings.Contains(plan.Preview.Diff, "ops.example.com/acknowledged-by") {
		t.Fatalf("plan = %+v", plan)
	}
	if got, _ := env.clusters["alpha"].Dynamic.Resource(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}).Namespace("payments").Get(ctx, "api", metav1.GetOptions{}); got.GetAnnotations()["ops.example.com/acknowledged-by"] != "" {
		t.Fatal("preview wrote")
	}
	res, err := e.Execute(ctx, plan)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Message, "Acknowledged api") {
		t.Fatalf("result = %+v", res)
	}
	got, err := env.clusters["alpha"].Dynamic.Resource(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}).Namespace("payments").Get(ctx, "api", metav1.GetOptions{})
	if err != nil || got.GetAnnotations()["ops.example.com/acknowledged-by"] == "" {
		t.Fatalf("deployment not annotated: %v %v", got, err)
	}
	if ev := nextUIEvent(t, e, EventNotify); ev.Source != contrib.Plugin("ops-actions") || !strings.Contains(ev.Message, "Acknowledged") {
		t.Fatalf("notify = %+v", ev)
	}
	var ids []string
	for _, en := range au.all() {
		ids = append(ids, en.ActionID+"@"+en.Source.String())
	}
	if !slices.Contains(ids, "ops.ack@plugin:ops-actions") || !slices.Contains(ids, "internal.plugin.ops-actions.write@plugin:ops-actions") {
		t.Fatalf("audit = %v", ids)
	}

	// ui/openURL through grafana.open.
	plan, err = e.Plan(ctx, "grafana.open", action.Target{Kind: resource.Pods, Refs: []resource.Ref{podRef}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Execute(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if ev := nextUIEvent(t, e, EventOpenURL); !strings.HasPrefix(ev.URL, "https://grafana.example.com/d/") {
		t.Fatalf("open url = %+v", ev)
	}

	// Disable removes the contributions.
	if err := e.SetPluginEnabled("argo-sync", false); err != nil {
		t.Fatal(err)
	}
	waitList(t, e, Query{Kind: appKind}, func(s Snapshot) bool {
		return !slices.ContainsFunc(s.Columns, func(c render.Column) bool { return c.ID == "argo.sync" })
	})
	running := 0
	for _, p := range e.Plugins() {
		if p.State == PluginRunning {
			running++
		}
		if p.Name == "argo-sync" && p.State != PluginDisabled {
			t.Fatalf("argo-sync state = %v", p.State)
		}
	}
	if running == 0 {
		t.Fatal("no plugin running")
	}
	if logs := e.PluginLogs("ops-actions", 50); len(logs) == 0 {
		t.Fatal("no plugin logs")
	}
}

type securityFinding = security.Finding

func TestContributionsWithoutPlugins(t *testing.T) {
	env := newEnv(t, nil, nil)
	e := env.e
	if e.Commands() != nil || e.Views() != nil || e.StatusSegments() != nil || e.Plugins() != nil || e.DetailTabs(resource.Pods) != nil {
		t.Fatal("contributions without a plugin manager")
	}
	if _, err := e.RunCommand(t.Context(), "x", action.Target{}); err == nil {
		t.Fatal("RunCommand without plugins")
	}
	if err := e.GrantPlugin("x"); err == nil {
		t.Fatal("GrantPlugin without plugins")
	}
	if e.UIEvents() == nil {
		t.Fatal("nil UIEvents channel")
	}
	e.RespondConfirm("nope", true) // ignored
}

func TestUIEventsDropWhenFull(t *testing.T) {
	env := newEnv(t, func(o *Options) { o.Plugins = plugin.New(plugin.Options{}) }, nil)
	b := pluginBackend{env.e}
	for i := 0; i < UIEventBuffer; i++ {
		if !b.Emit(host.Event{Kind: host.EventNotify, Plugin: "p", Message: "x"}) {
			t.Fatalf("event %d dropped", i)
		}
	}
	if b.Emit(host.Event{Kind: host.EventNotify, Plugin: "p"}) {
		t.Fatal("event delivered past the buffer")
	}
	if ev := <-env.e.UIEvents(); ev.Source != contrib.Plugin("p") || ev.Kind != EventNotify {
		t.Fatalf("event = %+v", ev)
	}
	env.e.Close()
	if b.Emit(host.Event{Kind: host.EventNotify}) {
		t.Fatal("event delivered after Close")
	}
	for range env.e.UIEvents() {
	}
}
