package builtin

import (
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

func node(name string, unschedulable bool) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.NodeSpec{Unschedulable: unschedulable}}
}

func TestCordonUncordon(t *testing.T) {
	f := newFixture(t, []runtime.Object{node("node-1", false), node("node-2", true)}, nil)
	var patches []string
	f.c.Kube.PrependReactor("patch", "nodes", func(a k8stesting.Action) (bool, runtime.Object, error) {
		pa := a.(k8stesting.PatchAction)
		patches = append(patches, pa.GetName()+" "+string(pa.GetPatch()))
		return false, nil, nil
	})
	nodes := f.kind(resource.Nodes)
	p := f.plan(IDCordon, target(nodes, nil, resource.Ref{Name: "node-1"}, resource.Ref{Name: "node-2"}))
	wantContains(t, p.Preview.Summary, "Mark unschedulable", "node-2: already cordoned (no change)")
	res, err := f.run(IDCordon, target(nodes, nil, resource.Ref{Name: "node-1"}))
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, res.Message, "Cordoned node node-1")
	res, err = f.run(IDUncordon, target(nodes, nil, resource.Ref{Name: "node-2"}))
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, res.Message, "Uncordoned node node-2")
	if len(patches) != 2 || patches[0] != `node-1 {"spec":{"unschedulable":true}}` || patches[1] != `node-2 {"spec":{"unschedulable":null}}` {
		t.Fatalf("patches = %q", patches)
	}
	forbid(f.c.Kube, "patch", "nodes", "")
	_, err = f.run(IDCordon, target(nodes, nil, resource.Ref{Name: "node-1"}))
	wantErrContains(t, err, "forbidden: you cannot cordon nodes cluster-wide")
}

func TestClassify(t *testing.T) {
	ds := runningPod("kube-system", "fluentd", nil)
	ds.OwnerReferences = controller("DaemonSet", "fluentd")
	mirror := runningPod("kube-system", "etcd", nil)
	mirror.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "x"}
	empty := runningPod("payments", "cache", nil)
	empty.OwnerReferences = controller("ReplicaSet", "cache-1")
	empty.Spec.Volumes = []corev1.Volume{{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
	bare := runningPod("payments", "debug", nil)
	done := runningPod("payments", "job-x", nil)
	done.Status.Phase = corev1.PodSucceeded
	ok := runningPod("payments", "api", nil)
	ok.OwnerReferences = controller("ReplicaSet", "api-1")
	pods := []corev1.Pod{*ds, *mirror, *empty, *bare, *done, *ok}

	verdict := func(vs []podVerdict, name string) podVerdict {
		for _, v := range vs {
			if v.pod.Name == name {
				return v
			}
		}
		t.Fatalf("no verdict for %s", name)
		return podVerdict{}
	}
	vs := classify(pods, drainOptions{})
	for name, want := range map[string]struct{ evict, block bool }{
		"fluentd": {false, false}, "etcd": {false, false}, "cache": {false, true},
		"debug": {false, true}, "job-x": {true, false}, "api": {true, false},
	} {
		v := verdict(vs, name)
		if v.evict != want.evict || v.block != want.block {
			t.Errorf("%s: evict=%v block=%v reason=%q", name, v.evict, v.block, v.reason)
		}
	}
	vs = classify(pods, drainOptions{force: true, deleteEmptyDir: true})
	for _, name := range []string{"cache", "debug"} {
		if v := verdict(vs, name); !v.evict || v.block || v.reason == "" {
			t.Errorf("%s with force/deleteEmptyDirData: %+v", name, v)
		}
	}
}

// drainFixture is a node with a managed pod, a DaemonSet pod and an
// unmanaged pod; eviction is supported and the managed pod's first
// eviction is refused by a disruption budget.
func drainFixture(t *testing.T) (*fixture, *[]string) {
	managed := runningPod("payments", "api-1", nil)
	managed.OwnerReferences = controller("ReplicaSet", "api-7f9c")
	ds := runningPod("kube-system", "fluentd-x", nil)
	ds.OwnerReferences = controller("DaemonSet", "fluentd")
	bare := runningPod("payments", "debug", nil)
	elsewhere := runningPod("payments", "other", nil)
	elsewhere.Spec.NodeName = "node-2"
	f := newFixture(t, []runtime.Object{node("node-1", false), managed, ds, bare, elsewhere}, nil)
	for _, l := range f.c.Discovery.Resources {
		if l.GroupVersion == "v1" {
			l.APIResources = append(l.APIResources, metav1.APIResource{Name: "pods/eviction", Kind: "Eviction", Group: "policy", Version: "v1"})
		}
	}
	f.sess.Discovery().Invalidate()
	var mu sync.Mutex
	var evictions []string
	refused := false
	f.c.Kube.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		ca := a.(k8stesting.CreateAction)
		name := ca.GetObject().(metav1.Object).GetName()
		mu.Lock()
		defer mu.Unlock()
		if name == "api-1" && !refused {
			refused = true
			return true, nil, apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 1)
		}
		evictions = append(evictions, a.GetNamespace()+"/"+name)
		gvr := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
		return true, nil, f.c.Kube.Tracker().Delete(gvr, a.GetNamespace(), name)
	})
	return f, &evictions
}

func (f *fixture) drainAction() *drainAction {
	a, _ := f.reg.Get(IDDrain)
	d := a.(*drainAction)
	d.poll, d.retry = 5*time.Millisecond, 5*time.Millisecond
	return d
}

func TestDrainPreview(t *testing.T) {
	f, _ := drainFixture(t)
	p := f.plan(IDDrain, target(f.kind(resource.Nodes), nil, resource.Ref{Name: "node-1"}))
	if p.Target.Params["force"] != "false" || p.Target.Params["timeout"] != "5m0s" {
		t.Fatalf("defaults = %v", p.Target.Params)
	}
	wantContains(t, p.Preview.Summary,
		"Drain node node-1", "cordon the node", "evict 1 pod", "payments/api-1",
		"kube-system/fluentd-x: DaemonSet-managed (skipped)",
		"BLOCKED", "payments/debug: not managed by a controller")
	if strings.Contains(p.Preview.Summary, "payments/other") {
		t.Fatal("pod of another node listed")
	}
	_, err := f.exec.Plan(t.Context(), IDDrain, target(f.kind(resource.Nodes), map[string]string{"timeout": "soon"}, resource.Ref{Name: "node-1"}))
	wantErrContains(t, err, "timeout")
}

func TestDrainBlockedCordonsOnly(t *testing.T) {
	f, evictions := drainFixture(t)
	f.drainAction()
	res, err := f.run(IDDrain, target(f.kind(resource.Nodes), nil, resource.Ref{Name: "node-1"}))
	wantErrContains(t, err, "cordoned but was not drained", "1 pod blocked")
	wantContains(t, res.Output, "node/node-1 cordoned", "cannot evict pod payments/debug")
	if len(*evictions) != 0 {
		t.Fatalf("evictions = %v", *evictions)
	}
	n, _ := f.c.Kube.CoreV1().Nodes().Get(t.Context(), "node-1", metav1.GetOptions{})
	if !n.Spec.Unschedulable {
		t.Fatal("node not cordoned")
	}
}

func TestDrainEvictsWithPDBRetry(t *testing.T) {
	f, evictions := drainFixture(t)
	f.drainAction()
	res, err := f.run(IDDrain, target(f.kind(resource.Nodes), map[string]string{"force": "yes"}, resource.Ref{Name: "node-1"}))
	if err != nil {
		t.Fatalf("%v\n%s", err, res.Output)
	}
	wantContains(t, res.Message, "Drained node node-1 (2 pods evicted)")
	wantContains(t, res.Output,
		"skipping pod kube-system/fluentd-x", "disruption budget), retrying",
		"pod payments/api-1 evicted", "pod payments/debug gone", "node/node-1 drained")
	if len(*evictions) != 2 {
		t.Fatalf("evictions = %v", *evictions)
	}
}

func TestDrainWithoutEvictionDeletes(t *testing.T) {
	managed := runningPod("payments", "api-1", nil)
	managed.OwnerReferences = controller("ReplicaSet", "api-7f9c")
	f := newFixture(t, []runtime.Object{node("node-1", false), managed}, nil)
	f.drainAction()
	res, err := f.run(IDDrain, target(f.kind(resource.Nodes), nil, resource.Ref{Name: "node-1"}))
	if err != nil {
		t.Fatalf("%v\n%s", err, res.Output)
	}
	wantContains(t, res.Message, "1 pod deleted")
}

func TestDrainTimeout(t *testing.T) {
	managed := runningPod("payments", "api-1", nil)
	managed.OwnerReferences = controller("ReplicaSet", "api-7f9c")
	f := newFixture(t, []runtime.Object{node("node-1", false), managed}, nil)
	f.drainAction()
	// The pod never goes away.
	f.c.Kube.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, nil
	})
	res, err := f.run(IDDrain, target(f.kind(resource.Nodes), map[string]string{"timeout": "50ms"}, resource.Ref{Name: "node-1"}))
	wantErrContains(t, err, "still terminating when the drain timed out")
	wantContains(t, res.Output, "incomplete")
	if e := f.audit.all(); len(e) != 1 || e[0].Result != "error" {
		t.Fatalf("audit = %+v", e)
	}
}

func TestClassifyUnmanagedAndEmptyDir(t *testing.T) {
	both := runningPod("payments", "scratch-bare", nil)
	both.Spec.Volumes = []corev1.Volume{{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}

	vs := classify([]corev1.Pod{*both}, drainOptions{})
	if len(vs) != 1 || vs[0].evict || !vs[0].block {
		t.Fatalf("both default: %+v", vs)
	}
	wantContains(t, vs[0].reason, "uses emptyDir local storage", "not managed by a controller")

	vs = classify([]corev1.Pod{*both}, drainOptions{force: true})
	if len(vs) != 1 || vs[0].evict || !vs[0].block {
		t.Fatalf("both force=true: %+v", vs)
	}
	wantContains(t, vs[0].reason, "uses emptyDir local storage", "deleted for good")

	vs = classify([]corev1.Pod{*both}, drainOptions{deleteEmptyDir: true})
	if len(vs) != 1 || vs[0].evict || !vs[0].block {
		t.Fatalf("both deleteEmptyDir=true: %+v", vs)
	}
	wantContains(t, vs[0].reason, "not managed by a controller", "emptyDir data is lost")

	vs = classify([]corev1.Pod{*both}, drainOptions{force: true, deleteEmptyDir: true})
	if len(vs) != 1 || !vs[0].evict || vs[0].block {
		t.Fatalf("both allowed: %+v", vs)
	}
	wantContains(t, vs[0].reason, "emptyDir data is lost", "deleted for good")

	f := newFixture(t, []runtime.Object{node("node-1", false), both}, nil)
	ps := f.resolve(IDDrain, target(f.kind(resource.Nodes), nil, resource.Ref{Name: "node-1"}))
	ed, force := param(t, ps, "deleteEmptyDirData"), param(t, ps, "force")
	wantContains(t, ed.Prompt, "1 pod")
	wantContains(t, force.Prompt, "1 pod")
}

func TestDrainPreviewPDBs(t *testing.T) {
	mkManaged := func(ns, name string, labels map[string]string) *corev1.Pod {
		p := runningPod(ns, name, nil)
		p.Labels = labels
		p.OwnerReferences = controller("ReplicaSet", name+"-rs")
		return p
	}
	mkPDB := func(ns, name string, match map[string]string, allowed int32) *policyv1.PodDisruptionBudget {
		return &policyv1.PodDisruptionBudget{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Spec:       policyv1.PodDisruptionBudgetSpec{Selector: &metav1.LabelSelector{MatchLabels: match}},
			Status:     policyv1.PodDisruptionBudgetStatus{DisruptionsAllowed: allowed},
		}
	}

	t.Run("blocking and partial PDB warnings", func(t *testing.T) {
		objs := []runtime.Object{
			node("node-1", false),
			mkManaged("payments", "api-1", map[string]string{"app": "api"}),
			mkManaged("payments", "worker-1", map[string]string{"app": "worker"}),
			mkManaged("payments", "worker-2", map[string]string{"app": "worker"}),
			mkPDB("payments", "api-pdb", map[string]string{"app": "api"}, 0),
			mkPDB("payments", "worker-pdb", map[string]string{"app": "worker"}, 1),
		}
		f := newFixture(t, objs, nil)
		p := f.plan(IDDrain, target(f.kind(resource.Nodes), nil, resource.Ref{Name: "node-1"}))
		wantContains(t, p.Preview.Summary,
			"PDB warnings:",
			"payments/api-pdb: 0 disruptions allowed (will block eviction of 1 pod)",
			"payments/worker-pdb: 1 disruptions allowed for 2 pods on this node (evictions will wait/serialize)",
		)
	})

	t.Run("cluster-list 403 falls back to per-namespace list", func(t *testing.T) {
		objs := []runtime.Object{
			node("node-1", false),
			mkManaged("payments", "api-1", map[string]string{"app": "api"}),
			mkPDB("payments", "api-pdb", map[string]string{"app": "api"}, 0),
		}
		f := newFixture(t, objs, nil)
		f.c.Kube.PrependReactor("list", "poddisruptionbudgets", func(a k8stesting.Action) (bool, runtime.Object, error) {
			if a.GetNamespace() == metav1.NamespaceAll {
				return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "policy", Resource: "poddisruptionbudgets"}, "", nil)
			}
			return false, nil, nil
		})
		p := f.plan(IDDrain, target(f.kind(resource.Nodes), nil, resource.Ref{Name: "node-1"}))
		wantContains(t, p.Preview.Summary,
			"PDB warnings:",
			"payments/api-pdb: 0 disruptions allowed (will block eviction of 1 pod)",
		)
		if strings.Contains(p.Preview.Summary, "could not be inspected") {
			t.Fatalf("unexpected unreadable note: %s", p.Preview.Summary)
		}
	})

	t.Run("forbidden PDB list adds non-fatal note", func(t *testing.T) {
		objs := []runtime.Object{
			node("node-1", false),
			mkManaged("payments", "api-1", map[string]string{"app": "api"}),
		}
		f := newFixture(t, objs, nil)
		forbid(f.c.Kube, "list", "poddisruptionbudgets", "")
		p := f.plan(IDDrain, target(f.kind(resource.Nodes), nil, resource.Ref{Name: "node-1"}))
		wantContains(t, p.Preview.Summary, "Drain node node-1", "PDBs: could not be inspected (forbidden)")
	})
}
