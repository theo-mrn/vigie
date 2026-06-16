package cluster_test

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/rest"

	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/cluster/clustertest"
	"github.com/theo-mrn/vigie/internal/core/resource"
	vversion "github.com/theo-mrn/vigie/internal/version"
)

func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	// Pooled API connections live in client-go's process-wide transport
	// cache (integration tests); they are not per-session goroutines.
	goleak.VerifyTestMain(m,
		goleak.IgnoreAnyFunction("golang.org/x/net/http2.(*ClientConn).readLoop"),
		goleak.IgnoreAnyFunction("net/http.(*persistConn).readLoop"),
		goleak.IgnoreAnyFunction("net/http.(*persistConn).writeLoop"),
	)
}

func TestKubeconfigExplicitPathAndOverrides(t *testing.T) {
	path := clustertest.WriteKubeconfig(t, "alpha", "beta")
	kc := cluster.NewKubeconfig(cluster.LoadOptions{Kubeconfig: path})
	name, err := kc.InitialContext()
	if err != nil || name != "alpha" {
		t.Fatalf("InitialContext = %q, %v", name, err)
	}
	ctxs, err := kc.Contexts()
	if err != nil || len(ctxs) != 2 || !ctxs[0].Current || ctxs[1].Current {
		t.Fatalf("Contexts = %+v, %v", ctxs, err)
	}
	if ctxs[1].Cluster != "beta-cluster" || ctxs[1].User != "beta-user" {
		t.Fatalf("context info = %+v", ctxs[1])
	}

	kc = cluster.NewKubeconfig(cluster.LoadOptions{Kubeconfig: path, Context: "beta", Namespace: "payments"})
	if name, _ := kc.InitialContext(); name != "beta" {
		t.Fatalf("context override ignored: %q", name)
	}
	ep, err := kc.Endpoint("beta")
	if err != nil {
		t.Fatal(err)
	}
	if ep.Namespace != "payments" || ep.Server != "https://beta.invalid" || ep.Cluster != "beta-cluster" {
		t.Fatalf("endpoint = %+v", ep)
	}
	if ep.REST.UserAgent != vversion.UserAgent() || ep.REST.QPS != 50 || ep.REST.Burst != 100 {
		t.Fatalf("rest config not tuned: %q %v %v", ep.REST.UserAgent, ep.REST.QPS, ep.REST.Burst)
	}
	if ep.REST.Timeout != 0 {
		t.Fatal("a global timeout would cut watches")
	}
	// The namespace override only applies to the initial context.
	ep, _ = kc.Endpoint("alpha")
	if ep.Namespace != "default" {
		t.Fatalf("override leaked to another context: %q", ep.Namespace)
	}
	if _, err := kc.Endpoint("nope"); !errors.Is(err, cluster.ErrNoContext) {
		t.Fatalf("unknown context: %v", err)
	}
	kc = cluster.NewKubeconfig(cluster.LoadOptions{Kubeconfig: path, Context: "nope"})
	if _, err := kc.InitialContext(); !errors.Is(err, cluster.ErrNoContext) {
		t.Fatalf("unknown override: %v", err)
	}
}

func TestKubeconfigEnvMultiPath(t *testing.T) {
	a := clustertest.WriteKubeconfig(t, "alpha")
	b := clustertest.WriteKubeconfig(t, "beta")
	t.Setenv("KUBECONFIG", a+string(os.PathListSeparator)+b)
	kc := cluster.NewKubeconfig(cluster.LoadOptions{})
	ctxs, err := kc.Contexts()
	if err != nil || len(ctxs) != 2 {
		t.Fatalf("merged contexts = %+v, %v", ctxs, err)
	}
	if name, _ := kc.InitialContext(); name != "alpha" {
		t.Fatalf("first file's current-context should win, got %q", name)
	}
}

func TestKubeconfigMissingCurrentContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	cfg := "apiVersion: v1\nkind: Config\nclusters: []\ncontexts: []\nusers: []\n"
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cluster.NewKubeconfig(cluster.LoadOptions{Kubeconfig: path}).InitialContext(); !errors.Is(err, cluster.ErrNoContext) {
		t.Fatalf("err = %v", err)
	}
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newManager(t *testing.T, f *clustertest.Factory, clk *clock, names ...string) *cluster.Manager {
	t.Helper()
	m, err := cluster.NewManager(cluster.ManagerOptions{
		Load:          cluster.LoadOptions{Kubeconfig: clustertest.WriteKubeconfig(t, names...)},
		NewClients:    f.NewClients,
		Now:           clk.Now,
		SweepInterval: -1, CacheSweepInterval: -1,
		SessionIdleTTL: 30 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.CloseAll)
	return m
}

func TestManagerOpenReuseActiveAndIdleClose(t *testing.T) {
	f := clustertest.NewFactory(nil)
	clk := &clock{t: time.Unix(1_700_000_000, 0)}
	m := newManager(t, f, clk, "alpha", "beta")

	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := m.Open(t.Context(), "alpha"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if f.Built("alpha") != 1 {
		t.Fatalf("concurrent opens built %d client sets", f.Built("alpha"))
	}
	a, _ := m.Get("alpha")
	if a.Context != "alpha" || a.Cluster != "alpha-cluster" || a.User != "alpha-user" || a.Namespace != "default" ||
		a.Server != "https://alpha.invalid" {
		t.Fatalf("session = %+v", a)
	}
	if a.Clientset() == nil || a.Discovery() == nil || a.Dynamic() == nil || a.Cache() == nil || a.Registry() == nil {
		t.Fatal("missing accessor")
	}
	if _, ok := a.Registry().Lookup("deploy"); !ok {
		t.Fatal("registry not filled")
	}
	if err := m.SetActive("alpha"); err != nil {
		t.Fatal(err)
	}
	if err := m.SetActive("nope"); err == nil {
		t.Fatal("SetActive on a closed context succeeded")
	}
	if _, err := m.Open(t.Context(), "beta"); err != nil {
		t.Fatal(err)
	}
	if err := m.SetActive("beta"); err != nil {
		t.Fatal(err)
	}
	if m.Active().Context != "beta" {
		t.Fatal("active not beta")
	}

	clk.Advance(10 * time.Minute)
	m.Sweep()
	if _, ok := m.Get("alpha"); !ok {
		t.Fatal("alpha closed too early")
	}
	clk.Advance(25 * time.Minute)
	m.Sweep()
	if _, ok := m.Get("alpha"); ok {
		t.Fatal("idle alpha still open")
	}
	if _, ok := m.Get("beta"); !ok {
		t.Fatal("active session closed")
	}
	if _, err := a.Cache().List(resource.Pods, ""); err == nil {
		t.Fatal("closed session cache still serving")
	}
	m.Close("beta")
	if m.Active() != nil {
		t.Fatal("active session after Close")
	}
	m.CloseAll()
	if _, err := m.Open(t.Context(), "alpha"); !errors.Is(err, cluster.ErrClosed) {
		t.Fatalf("Open after CloseAll = %v", err)
	}
}

type deadVersion struct{}

func (deadVersion) ServerVersion() (*version.Info, error) {
	return nil, errors.New("connection refused")
}

func TestPingFailureIsClear(t *testing.T) {
	f := clustertest.NewFactory(nil)
	m, err := cluster.NewManager(cluster.ManagerOptions{
		Load: cluster.LoadOptions{Kubeconfig: clustertest.WriteKubeconfig(t, "down")},
		NewClients: func(cfg *rest.Config) (cluster.Clients, error) {
			c, err := f.NewClients(cfg)
			c.Version = deadVersion{}
			return c, err
		},
		SweepInterval: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.CloseAll()
	_, err = m.Open(t.Context(), "down")
	if err == nil || !strings.Contains(err.Error(), `cannot reach the API server of context "down" (https://down.invalid)`) {
		t.Fatalf("err = %v", err)
	}
}
