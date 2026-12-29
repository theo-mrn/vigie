package host

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/audit"
	"github.com/theo-mrn/vigie/internal/core/cache/cachetest"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/cluster/clustertest"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// misbehaveBin is the misbehaving helper plugin, built once by TestMain.
var misbehaveBin string

func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	dir, err := os.MkdirTemp("", "vigie-host-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	misbehaveBin = filepath.Join(dir, "misbehave"+exeSuffix)
	out, err := exec.Command("go", "build", "-o", misbehaveBin, "./testdata/misbehave").CombinedOutput()
	if err != nil {
		fmt.Fprintf(os.Stderr, "build misbehave: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	if code == 0 {
		if err := goleak.Find(); err != nil {
			fmt.Fprintln(os.Stderr, "goleak:", err)
			code = 1
		}
	}
	os.Exit(code)
}

// fakeBackend implements Backend over test sessions.
type fakeBackend struct {
	mu       sync.Mutex
	sessions map[string]*cluster.Session
	active   string
	guards   map[string]action.Guard
	events   chan Event
	answer   func(Event) (respond bool, ok bool)
	shared   *Shared
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{sessions: map[string]*cluster.Session{}, guards: map[string]action.Guard{}, events: make(chan Event, 256)}
}

func (b *fakeBackend) Session(name string) (*cluster.Session, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if name == "" {
		name = b.active
	}
	s, ok := b.sessions[name]
	return s, ok
}

func (b *fakeBackend) Active() (protocol.SessionInfo, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.active == "" {
		return protocol.SessionInfo{}, false
	}
	g := b.guards[b.active]
	return protocol.SessionInfo{Context: b.active, Namespace: "default", ReadOnly: g.ReadOnly, Protected: g.Protected}, true
}

func (b *fakeBackend) Guard(name string) action.Guard {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.guards[name]
}

func (b *fakeBackend) setGuard(name string, g action.Guard) {
	b.mu.Lock()
	b.guards[name] = g
	b.mu.Unlock()
}

func (b *fakeBackend) Emit(ev Event) bool {
	b.mu.Lock()
	answer, shared := b.answer, b.shared
	b.mu.Unlock()
	select {
	case b.events <- ev:
	default:
		return false
	}
	if ev.Kind == EventConfirm && answer != nil {
		if respond, ok := answer(ev); respond {
			go shared.Respond(ev.ID, ok)
		}
	}
	return true
}

// confirmWith answers every confirmation with ok.
func (b *fakeBackend) confirmWith(ok bool) {
	b.mu.Lock()
	b.answer = func(Event) (bool, bool) { return true, ok }
	b.mu.Unlock()
}

// nextEvent waits for an event of a kind.
func (b *fakeBackend) nextEvent(t *testing.T, kind EventKind) Event {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev := <-b.events:
			if ev.Kind == kind {
				return ev
			}
		case <-timeout:
			t.Fatalf("no event of kind %d", kind)
			return Event{}
		}
	}
}

func (b *fakeBackend) countEvents(kind EventKind) int {
	n := 0
	for {
		select {
		case ev := <-b.events:
			if ev.Kind == kind {
				n++
			}
		default:
			return n
		}
	}
}

// memAudit records audit entries.
type memAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
}

func (a *memAudit) Record(_ context.Context, e audit.Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, e)
	return nil
}

func (a *memAudit) all() []audit.Entry {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]audit.Entry(nil), a.entries...)
}

// env is a test host: a backend with one session ("alpha"), the action
// registry, an executor with an in-memory audit log and the shared state.
type env struct {
	b       *fakeBackend
	cl      *clustertest.Cluster
	sess    *cluster.Session
	reg     action.Registry
	audit   *memAudit
	shared  *Shared
	limits  protocol.Limits
	execReq chan ExecRequest
}

func testPod(name string, labels map[string]string) *corev1.Pod {
	return &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID("uid-pod-" + name), ResourceVersion: "1", Labels: labels},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "nginx"}}},
	}
}

func testSecret() *corev1.Secret {
	return &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "default", UID: "uid-secret-db", ResourceVersion: "1"},
		Data:       map[string][]byte{"password": []byte("hunter2")},
	}
}

func toUnstructured(t *testing.T, o runtime.Object) *unstructured.Unstructured {
	t.Helper()
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
	if err != nil {
		t.Fatal(err)
	}
	return &unstructured.Unstructured{Object: m}
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pods := []runtime.Object{testPod("web", map[string]string{"app": "web"}), testPod("db", map[string]string{"app": "db"}), testSecret()}
	var dyn []runtime.Object
	for _, o := range pods {
		dyn = append(dyn, toUnstructured(t, o))
	}
	cl := clustertest.NewCluster(pods, nil)
	cl.Dynamic = cachetest.CopyWatched(dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		podsGVR: "PodList", {Version: "v1", Resource: "secrets"}: "SecretList",
	}, dyn...))
	installDryRun(cl)
	sess, err := cluster.NewSession(t.Context(), cluster.Endpoint{Context: "alpha", Namespace: "default"}, cl.Clients(), cluster.SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sess.Close)
	b := newFakeBackend()
	b.sessions["alpha"] = sess
	b.active = "alpha"
	reg := action.NewRegistry()
	au := &memAudit{}
	ex := action.NewExecutor(reg, action.ExecutorOptions{Guard: b.Guard, Audit: au})
	limits := protocol.DefaultLimits()
	limits.TimeoutsMs[protocol.MethodColumnsCompute] = 400
	e := &env{b: b, cl: cl, sess: sess, reg: reg, audit: au, limits: limits, execReq: make(chan ExecRequest, 4)}
	e.shared = NewShared(SharedOptions{
		Backend: b, Actions: reg, Executor: ex, VigieVersion: "0.6.0", Limits: &e.limits,
		Exec: func(_ context.Context, _ *cluster.Session, req ExecRequest) (protocol.K8sExecResult, error) {
			e.execReq <- req
			return protocol.K8sExecResult{Stdout: "hello\n", ExitCode: 0}, nil
		},
	})
	b.shared = e.shared
	return e
}

const testManifest = `apiVersion: vigie.dev/v1
name: %s
version: 0.0.1
protocol: 1
runtime:
  type: rpc
  entrypoint: ./bin
permissions: [%s]
contributes:
  columns:
    - id: misbehave.col
      kind: pods
      title: MIS
  actions:
    - id: test.act
      title: Test
      kinds: [pods]
      writes: true
`

func parseManifest(t *testing.T, name string, perms ...string) *manifest.Manifest {
	t.Helper()
	list := ""
	for i, p := range perms {
		if i > 0 {
			list += ", "
		}
		list += fmt.Sprintf("%q", p)
	}
	m, err := manifest.Parse(fmt.Appendf(nil, testManifest, name, list))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// instance returns an instance of a plugin served by launcher.
func (e *env) instance(t *testing.T, m *manifest.Manifest, granted []string, l Launcher, stateDir string) *Instance {
	t.Helper()
	in, err := NewInstance(Config{
		Manifest: m, Granted: granted, Launcher: l, Shared: e.shared, StateDir: stateDir,
		Env: FilterEnv(os.Environ(), EnvOptions{Plugin: m.Name, VigieVersion: "0.6.0"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(in.Close)
	if err := e.shared.RegisterActions(m.Name); err != nil {
		t.Fatal(err)
	}
	return in
}

// bareAPI returns the host API of an instance without a process (direct
// Handle calls).
func (e *env) bareAPI(t *testing.T, granted ...string) (*api, *Instance) {
	t.Helper()
	m := parseManifest(t, "bare", granted...)
	in := e.instance(t, m, granted, InProcessLauncher{}, t.TempDir())
	a := newAPI(in, &proc{})
	a.ready.Store(true)
	return a, in
}

var reqID int64

func call(a *api, method string, params any) (any, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	reqID++
	return a.Handle(context.Background(), &protocol.Request{ID: protocol.NumberID(reqID), Method: method, Params: raw})
}

func codeOf(err error) protocol.Code {
	if err == nil {
		return 0
	}
	return protocol.CodeOf(err)
}

// waitFor polls cond.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

var podsGVR = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
