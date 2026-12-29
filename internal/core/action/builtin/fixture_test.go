package builtin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/scheme"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/audit"
	"github.com/theo-mrn/vigie/internal/core/cache/cachetest"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/cluster/clustertest"
	"github.com/theo-mrn/vigie/internal/core/portforward"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

const testCtx = "test"

// TestMain doubles as the helper program of the T1 command tests: with
// VIGIE_TEST_HELPER set, the test binary prints its arguments and selected
// environment variables, then exits with VIGIE_TEST_EXIT.
func TestMain(m *testing.M) {
	if mode := os.Getenv("VIGIE_TEST_HELPER"); mode != "" {
		helperMain(mode)
		return
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	os.Exit(m.Run())
}

func helperMain(mode string) {
	args := os.Args[1:]
	switch mode {
	case "print":
		for _, a := range args {
			fmt.Println("arg=" + a)
		}
		fmt.Println("KUBECONFIG=" + os.Getenv("KUBECONFIG"))
		fmt.Fprintln(os.Stderr, "to-stderr")
	case "flood":
		chunk := strings.Repeat("x", 64<<10)
		for range 40 { // 2.5 MiB
			fmt.Print(chunk)
		}
	case "sleep":
		time.Sleep(10 * time.Second)
	case "touch":
		_ = os.WriteFile(args[0], []byte("ran"), 0o600)
	}
	code, _ := strconv.Atoi(os.Getenv("VIGIE_TEST_EXIT"))
	os.Exit(code)
}

// fixture is a fake cluster session behind the built-in actions and a real
// executor.
type fixture struct {
	t     *testing.T
	c     *clustertest.Cluster
	dyn   *dynamicfake.FakeDynamicClient
	sess  *cluster.Session
	reg   action.Registry
	exec  action.Executor
	audit *memAudit
	deps  Deps
	fwd   *fakeForwarder
	now   time.Time
}

type memAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
}

func (m *memAudit) Record(_ context.Context, e audit.Entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries = append(m.entries, e)
	return nil
}

func (m *memAudit) all() []audit.Entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]audit.Entry(nil), m.entries...)
}

// fakeForwarder records port-forward requests.
type fakeForwarder struct {
	mu   sync.Mutex
	reqs []portforward.Request
	fail int // number of Start calls that fail first
}

func (f *fakeForwarder) Start(req portforward.Request) (portforward.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, req)
	if f.fail > 0 {
		f.fail--
		return portforward.Info{}, errors.New("unable to listen on any of the requested ports")
	}
	local := req.LocalPort
	if local == 0 {
		local = 49152
	}
	return portforward.Info{ID: "pf-" + strconv.Itoa(len(f.reqs)), Address: portforward.Address, LocalPort: local, RemotePort: req.RemotePort, Active: true}, nil
}

func newFixture(t *testing.T, objs []runtime.Object, mutate func(*Deps)) *fixture {
	t.Helper()
	typed := make([]runtime.Object, len(objs))
	untyped := make([]runtime.Object, len(objs))
	for i, o := range objs {
		typed[i] = o.DeepCopyObject()
		untyped[i] = o.DeepCopyObject()
	}
	c := clustertest.NewCluster(typed, nil)
	f := &fixture{t: t, c: c, audit: &memAudit{}, fwd: &fakeForwarder{}, now: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}
	f.dyn = cachetest.CopyWatched(dynamicfake.NewSimpleDynamicClient(scheme.Scheme, untyped...))
	c.Dynamic = f.dyn
	ctx := context.Background()
	sess, err := cluster.NewSession(ctx, cluster.Endpoint{Context: testCtx, Namespace: "default"}, c.Clients(), cluster.SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sess.Close)
	f.sess = sess
	f.deps = Deps{
		Sessions: func(_ context.Context, name string) (*cluster.Session, error) {
			if name != testCtx {
				return nil, fmt.Errorf("unknown context %q", name)
			}
			return sess, nil
		},
		PortForwards: f.fwd,
		Now:          func() time.Time { return f.now },
		Getenv:       func(string) string { return "" },
		Environ:      os.Environ,
		TempDir:      t.TempDir(),
	}
	if mutate != nil {
		mutate(&f.deps)
	}
	f.reg = action.NewRegistry()
	if err := Register(f.reg, f.deps); err != nil {
		t.Fatal(err)
	}
	f.exec = action.NewExecutor(f.reg, action.ExecutorOptions{Audit: f.audit})
	return f
}

// kind returns the session's version of a builtin kind (discovered verbs).
func (f *fixture) kind(k resource.Kind) resource.Kind {
	if rk, ok := f.sess.Registry().ByID(k.ID()); ok {
		return rk
	}
	return k
}

func target(k resource.Kind, params map[string]string, refs ...resource.Ref) action.Target {
	for i := range refs {
		refs[i].Kind = k.ID()
	}
	return action.Target{Context: testCtx, Kind: k, Refs: refs, Params: params}
}

func ref(ns, name string) resource.Ref { return resource.Ref{Namespace: ns, Name: name} }

func (f *fixture) plan(id string, t action.Target) action.Plan {
	f.t.Helper()
	p, err := f.exec.Plan(context.Background(), id, t)
	if err != nil {
		f.t.Fatalf("Plan(%s): %v", id, err)
	}
	return p
}

func (f *fixture) run(id string, t action.Target) (action.Result, error) {
	f.t.Helper()
	p, err := f.exec.Plan(context.Background(), id, t)
	if err != nil {
		return action.Result{}, err
	}
	return f.exec.Execute(context.Background(), p)
}

// forbid makes the typed or dynamic fake refuse verb on resource (for the
// given name, or every name when name is "").
func forbid(r interface {
	PrependReactor(verb, resource string, fn k8stesting.ReactionFunc)
}, verb, res, name string,
) {
	r.PrependReactor(verb, res, func(a k8stesting.Action) (bool, runtime.Object, error) {
		if name != "" {
			named, ok := a.(interface{ GetName() string })
			if !ok || named.GetName() != name {
				return false, nil, nil
			}
		}
		gr := schema.GroupResource{Group: a.GetResource().Group, Resource: a.GetResource().Resource}
		return true, nil, apierrors.NewForbidden(gr, name, errors.New("RBAC: access denied"))
	})
}

func wantContains(t *testing.T, got string, subs ...string) {
	t.Helper()
	for _, s := range subs {
		if !strings.Contains(got, s) {
			t.Fatalf("%q\ndoes not contain %q", got, s)
		}
	}
}

func wantErrContains(t *testing.T, err error, subs ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("want an error containing %q, got nil", subs)
	}
	wantContains(t, err.Error(), subs...)
}

// --- object builders ---

func meta(ns, name string, labels map[string]string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: ns, Name: name, Labels: labels, UID: types.UID("uid-" + name), ResourceVersion: "100"}
}

func controller(kind, name string) []metav1.OwnerReference {
	return []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: kind, Name: name, UID: types.UID("uid-" + name), Controller: ptr.To(true)}}
}

func deployment(ns, name string, replicas int32) *appsv1.Deployment {
	sel := map[string]string{"app": name}
	return &appsv1.Deployment{
		ObjectMeta: meta(ns, name, sel),
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(replicas),
			Selector: &metav1.LabelSelector{MatchLabels: sel},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: sel},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "nginx:1.27"}}},
			},
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RollingUpdateDeploymentStrategyType},
		},
	}
}

func replicaSet(ns, name, owner string) *appsv1.ReplicaSet {
	rs := &appsv1.ReplicaSet{ObjectMeta: meta(ns, name, map[string]string{"app": owner})}
	rs.OwnerReferences = controller("Deployment", owner)
	rs.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": owner}}
	return rs
}

func runningPod(ns, name string, labels map[string]string, containers ...corev1.Container) *corev1.Pod {
	if len(containers) == 0 {
		containers = []corev1.Container{{Name: "app", Image: "nginx", Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}}}}
	}
	p := &corev1.Pod{ObjectMeta: meta(ns, name, labels), Spec: corev1.PodSpec{Containers: containers, NodeName: "node-1"}}
	p.Status.Phase = corev1.PodRunning
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	for _, c := range containers {
		p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, corev1.ContainerStatus{
			Name: c.Name, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		})
	}
	return p
}
