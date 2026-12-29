package engine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	appsv1 "k8s.io/api/apps/v1"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/audit"
	"github.com/theo-mrn/vigie/internal/core/cluster/clustertest"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/plugin"
	"github.com/theo-mrn/vigie/internal/core/plugin/plugintest"
	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// buildWASMPlugin builds testdata/<name> as an installed wasm plugin.
func buildWASMPlugin(t *testing.T, name string) string {
	t.Helper()
	if testing.Short() {
		t.Skip("builds a wasm plugin")
	}
	src, err := filepath.Abs(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mf, err := os.ReadFile(filepath.Join(src, "vigie-plugin.yaml"))
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, "vigie-plugin.yaml"), mf, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-o", filepath.Join(dir, "plugin.wasm"), ".")
	cmd.Dir = src
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", name, err, out)
	}
	return dir
}

func testDeployment(ns, name string) *appsv1.Deployment {
	labels := map[string]string{"app": name}
	return &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, ResourceVersion: "1"},
		Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: name, Image: "docker.io/" + name + ":1"}}},
		}},
	}
}

// podMetrics is served like metrics-server does: get and list only.
var podMetrics = clustertest.CRD{
	GVR:  schema.GroupVersionResource{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "pods"},
	Kind: "PodMetrics", Namespaced: true, Verbs: []string{"get", "list"},
}

// TestWASMPlugin drives a WebAssembly plugin through the engine: a view
// whose rows have actions and a detail tab, and a problem detector.
func TestWASMPlugin(t *testing.T) {
	dir := buildWASMPlugin(t, "releases")
	st := plugintest.NewStore(t.TempDir())
	st.Add(t, dir)
	if err := st.Grant("releases"); err != nil {
		t.Fatal(err)
	}
	api, other := testDeployment("payments", "api"), testDeployment("payments", "other")
	cl := clustertest.NewCluster([]runtime.Object{api, other, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "payments"}}},
		[]clustertest.CRD{podMetrics}, toUnstr(t, api), toUnstr(t, other))
	// Created through the client: the kind (PodMetrics) does not give the
	// resource name (pods).
	if _, err := cl.Dynamic.Resource(podMetrics.GVR).Namespace("payments").Create(t.Context(), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "metrics.k8s.io/v1beta1", "kind": "PodMetrics",
		"metadata":   map[string]any{"name": "api-1", "namespace": "payments"},
		"containers": []any{map[string]any{"name": "api", "usage": map[string]any{"cpu": "12m", "memory": "30Mi"}}},
	}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	plugintest.InstallDryRun(cl.Dynamic)
	reg := action.NewRegistry()
	au := &pluginAudit{}
	ex := action.NewExecutor(reg, action.ExecutorOptions{Audit: au})
	mgr := plugin.New(plugin.Options{Store: st, Actions: reg, Executor: ex, VigieVersion: "0.6.0", CacheDir: t.TempDir()})
	env := newEnv(t, func(o *Options) { o.Actions, o.Executor, o.Plugins = reg, ex, mgr },
		map[string]*clustertest.Cluster{"alpha": cl, "beta": newCluster()})
	e, ctx := env.e, t.Context()
	annotation := func(name string) string {
		gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
		d, err := cl.Dynamic.Resource(gvr).Namespace("payments").Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return d.GetAnnotations()["releases.example.com/touched"]
	}

	// metrics.k8s.io can be listed but not watched: no cache, a direct list.
	if res, err := e.RunCommand(ctx, "releases.usage", action.Target{}); err != nil || res.Message != "api-1=12m;" {
		t.Errorf("metrics = %q, %v", res.Message, err)
	}

	e.SetNamespace("payments")
	// The rows of a view with actions are targets of their own; those of
	// the other view stand for their object.
	plain, err := e.ViewRows(ctx, "releases.plain")
	if err != nil {
		t.Fatal(err)
	}
	if plain.Kind.IsViewRow() || len(plain.Rows) != 3 || len(plain.Refs) != 2 {
		t.Fatalf("plain view = %+v", plain)
	}
	if i := slices.IndexFunc(plain.Rows, func(r render.Row) bool { return r.Name == "api" }); i < 0 ||
		plain.Refs[plain.Rows[i].UID].Kind != "deployments.apps" {
		t.Fatalf("plain rows = %+v refs = %+v", plain.Rows, plain.Refs)
	}
	snap, err := e.ViewRows(ctx, "releases.list")
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Kind.IsViewRow() {
		t.Fatalf("kind = %+v", snap.Kind)
	}
	row := func(s Snapshot, id string) resource.Ref {
		t.Helper()
		for _, r := range s.Rows {
			if r.Name == id {
				return r.Ref(s.Kind)
			}
		}
		t.Fatalf("no row %s in %+v", id, s.Rows)
		return resource.Ref{}
	}
	var ids []string
	for _, d := range e.Actions(snap.Kind) {
		ids = append(ids, d.ID)
	}
	if !slices.Contains(ids, "releases.touch") {
		t.Fatalf("row actions = %v", ids)
	}
	for _, d := range e.Actions(resource.Deployments) {
		if strings.HasPrefix(d.ID, "releases.") {
			t.Fatalf("row action %s offered on deployments", d.ID)
		}
	}

	// Detail tab of a row, with and without an object behind it.
	tabs := e.DetailTabs(snap.Kind)
	if len(tabs) != 1 || tabs[0].ID != "releases.info" || len(e.DetailTabs(resource.Deployments)) != 0 {
		t.Fatalf("tabs = %+v", tabs)
	}
	for id, want := range map[string]string{"release-api": "release-api api api", "orphan": "orphan  "} {
		c, err := e.RenderTab(ctx, "releases.info", row(snap, id))
		if err != nil {
			t.Fatal(err)
		}
		sec := c.Details.Sections[0]
		if got := sec.Fields[0].Value + " " + sec.Fields[1].Value + " " + sec.Fields[2].Value; got != want || sec.Title != "releases.list" {
			t.Errorf("%s: %q under %q, want %q", id, got, sec.Title, want)
		}
		if l := sec.Fields[3].Link; l == nil || l.Namespace != "" || l.Name != "n1" {
			t.Errorf("link to a cluster-scoped object = %+v", l)
		}
	}

	// Action on rows: confirmed once, the objects behind the rows named by
	// Vigie, audited.
	target := action.Target{Kind: snap.Kind, Refs: []resource.Ref{row(snap, "release-api"), row(snap, "orphan")}}
	plan, err := e.Plan(ctx, "releases.touch", target)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Confirm != action.ConfirmYesNo || !strings.Contains(plan.Preview.Summary, "Objects: deployments.apps/payments/api") {
		t.Fatalf("plan = %+v", plan)
	}
	res, err := e.Execute(ctx, plan)
	if err != nil {
		t.Fatal(err)
	}
	if res.Message != "touched 1 of 2 rows of releases.list" || annotation("api") != "yes" {
		t.Fatalf("result = %+v, annotation %q", res, annotation("api"))
	}
	if !slices.ContainsFunc(au.all(), func(en audit.Entry) bool { return en.ActionID == "releases.touch" }) {
		t.Fatalf("audit = %+v", au.all())
	}

	// A write the preview dry-ran is covered, whatever its object.
	plan, err = e.Plan(ctx, "releases.announced", action.Target{Kind: snap.Kind, Refs: []resource.Ref{row(snap, "release-api")}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.Preview.Diff, "# deployments.apps/payments/other") || !strings.Contains(plan.Preview.Diff, "announced: \"yes\"") {
		t.Fatalf("shown diff = %q", plan.Preview.Diff)
	}
	rctx, cancelRun := context.WithTimeout(ctx, 20*time.Second)
	defer cancelRun()
	if res, err = e.Execute(rctx, plan); err != nil || res.Message != "announced" {
		t.Fatalf("previewed write: %+v, %v", res, err)
	}

	// A write on an object that is not behind the rows is confirmed apart.
	plan, err = e.Plan(ctx, "releases.stray", action.Target{Kind: snap.Kind, Refs: []resource.Ref{row(snap, "release-api")}})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := e.Execute(ctx, plan); done <- err }()
	ev := nextUIEvent(t, e, EventConfirm)
	e.RespondConfirm(ev.ID, false)
	if err := <-done; err == nil || annotation("other") != "" {
		t.Fatalf("declined write: err %v, annotation %q", err, annotation("other"))
	}

	// A row that now points at another object, or is gone, is refused.
	stale := row(snap, "release-api")
	stale.UID += "x"
	for _, ref := range []resource.Ref{stale, {Kind: snap.Kind.ID(), Name: "gone", UID: "gone"}} {
		if _, err := e.Plan(ctx, "releases.touch", action.Target{Kind: snap.Kind, Refs: []resource.Ref{ref}}); err == nil {
			t.Errorf("%v: stale row accepted", ref)
		}
	}

	// Problems: merged in the report, filtered by namespace and kind.
	deadline := time.Now().Add(20 * time.Second)
	for {
		rep := e.Problems("payments")
		i := slices.IndexFunc(rep.Problems, func(p problems.Problem) bool { return p.Source == contrib.Plugin("releases") })
		if i >= 0 {
			p := rep.Problems[i]
			if p.Ref.Name != "api" || p.Severity != problems.Critical || p.Status != "Release failed" || p.Message != `asked for "payments"` {
				t.Fatalf("problem = %+v", p)
			}
			n := 0
			for _, p := range rep.Problems {
				if p.Source != "" {
					n++
				}
			}
			if n != 1 {
				t.Fatalf("plugin problems = %+v", rep.Problems)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no plugin problem: %+v, logs %v", rep.Problems, e.PluginLogs("releases", 20))
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Disabled: view, rows and problems go away.
	if err := e.SetPluginEnabled("releases", false); err != nil {
		t.Fatal(err)
	}
	if len(e.Views()) != 0 || len(e.DetailTabs(snap.Kind)) != 0 {
		t.Fatal("contributions left after disabling")
	}
	if got := mgr.Problems("alpha", "payments"); len(got) != 0 {
		t.Fatalf("problems left after disabling: %+v", got)
	}
}
