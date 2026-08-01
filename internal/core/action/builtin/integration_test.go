//go:build integration

package builtin

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/portforward"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Built-in actions against kind-vigie-dev (testdata/e2e/seed.yaml).

const kindCtx = "kind-vigie-dev"

type liveEnv struct {
	sess *cluster.Session
	reg  action.Registry
	exec action.Executor
	pf   *portforward.Manager
}

func newLiveEnv(t *testing.T) *liveEnv {
	t.Helper()
	mgr, err := cluster.NewManager(cluster.ManagerOptions{Load: cluster.LoadOptions{Context: kindCtx}, SweepInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.CloseAll)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	sess, err := mgr.Open(ctx, kindCtx)
	if err != nil {
		t.Skipf("kind cluster %s not reachable: %v", kindCtx, err)
	}
	pf := portforward.NewManager(portforward.Options{})
	t.Cleanup(pf.Close)
	reg := action.NewRegistry()
	err = Register(reg, Deps{
		Sessions:     func(ctx context.Context, name string) (*cluster.Session, error) { return mgr.Open(ctx, name) },
		PortForwards: pf,
		TempDir:      t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return &liveEnv{sess: sess, reg: reg, exec: action.NewExecutor(reg, action.ExecutorOptions{}), pf: pf}
}

func (e *liveEnv) kind(t *testing.T, k resource.Kind) resource.Kind {
	t.Helper()
	rk, ok := e.sess.Registry().ByID(k.ID())
	if !ok {
		t.Fatalf("kind %s not discovered", k.ID())
	}
	return rk
}

func (e *liveEnv) run(t *testing.T, id string, tg action.Target) action.Result {
	t.Helper()
	tg.Context = kindCtx
	p, err := e.exec.Plan(context.Background(), id, tg)
	if err != nil {
		t.Fatalf("plan %s: %v", id, err)
	}
	if p.Blocked != "" {
		t.Fatalf("plan %s blocked: %s", id, p.Blocked)
	}
	res, err := e.exec.Execute(context.Background(), p)
	if err != nil {
		t.Fatalf("execute %s: %v", id, err)
	}
	return res
}

func liveTarget(k resource.Kind, params map[string]string, refs ...resource.Ref) action.Target {
	for i := range refs {
		refs[i].Kind = k.ID()
	}
	return action.Target{Context: kindCtx, Kind: k, Refs: refs, Params: params}
}

func eventually(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func TestIntegrationScaleAndRestart(t *testing.T) {
	e := newLiveEnv(t)
	deploy := e.kind(t, resource.Deployments)
	api := liveTarget(deploy, nil, resource.Ref{Namespace: "payments", Name: "api"})
	apps := e.sess.Clientset().AppsV1().Deployments("payments")
	replicas := func() int32 {
		d, err := apps.Get(context.Background(), "api", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return *d.Spec.Replicas
	}
	start := replicas()
	t.Cleanup(func() {
		sc, err := apps.GetScale(context.Background(), "api", metav1.GetOptions{})
		if err == nil && sc.Spec.Replicas != start {
			sc.Spec.Replicas = start
			_, _ = apps.UpdateScale(context.Background(), "api", sc, metav1.UpdateOptions{})
		}
	})

	tg := api
	tg.Params = map[string]string{"replicas": "2"}
	p, err := e.exec.Plan(context.Background(), IDScale, tg)
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, p.Preview.Diff, fmt.Sprintf("-  replicas: %d", start), "+  replicas: 2")
	e.run(t, IDScale, tg)
	if got := replicas(); got != 2 {
		t.Fatalf("replicas = %d after scaling to 2", got)
	}
	tg.Params = map[string]string{"replicas": strconv.Itoa(int(start))}
	e.run(t, IDScale, tg)
	if got := replicas(); got != start {
		t.Fatalf("replicas = %d after scaling back", got)
	}

	res := e.run(t, IDRestart, api)
	wantContains(t, res.Message, "Restarted deployment payments/api")
	d, err := apps.Get(context.Background(), "api", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	at := d.Spec.Template.Annotations[RestartedAtAnnotation]
	if _, err := time.Parse(time.RFC3339, at); err != nil {
		t.Fatalf("restartedAt = %q: %v", at, err)
	}
	eventually(t, 120*time.Second, "rollout of payments/api", func() bool {
		d, err := apps.Get(context.Background(), "api", metav1.GetOptions{})
		return err == nil && d.Status.ObservedGeneration >= d.Generation &&
			d.Status.UpdatedReplicas == *d.Spec.Replicas && d.Status.AvailableReplicas == *d.Spec.Replicas &&
			d.Status.Replicas == *d.Spec.Replicas
	})
}

func TestIntegrationTriggerCronJob(t *testing.T) {
	e := newLiveEnv(t)
	res := e.run(t, IDTriggerCron, liveTarget(e.kind(t, resource.CronJobs), nil, resource.Ref{Namespace: "tooling", Name: "report"}))
	name := strings.TrimSuffix(strings.TrimPrefix(res.Message, "Created job tooling/"), " from cronjob report")
	jobs := e.sess.Clientset().BatchV1().Jobs("tooling")
	t.Cleanup(func() {
		_ = jobs.Delete(context.Background(), name, metav1.DeleteOptions{PropagationPolicy: ptr.To(metav1.DeletePropagationBackground)})
	})
	j, err := jobs.Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("job %q: %v (message %q)", name, err, res.Message)
	}
	if j.Annotations[InstantiateAnnotation] != "manual" || len(j.OwnerReferences) != 1 || j.OwnerReferences[0].Name != "report" {
		t.Fatalf("job meta = %+v", j.ObjectMeta)
	}
}

func TestIntegrationPortForwardService(t *testing.T) {
	e := newLiveEnv(t)
	res := e.run(t, IDPortForward, liveTarget(e.kind(t, resource.Services), map[string]string{"localPort": "0"},
		resource.Ref{Namespace: "payments", Name: "api"}))
	wantContains(t, res.Message, "Forwarding 127.0.0.1:", "svc/api:80 → ")
	list := e.pf.List()
	if len(list) != 1 || !list[0].Active || list[0].Address != "127.0.0.1" {
		t.Fatalf("port-forwards = %+v", list)
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/", list[0].LocalPort)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "nginx") {
		t.Fatalf("GET %s = %d %q", url, resp.StatusCode, body)
	}
	if err := e.pf.Stop(list[0].ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "listener closed", func() bool {
		resp, err := client.Get(url)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err != nil
	})
}

func TestIntegrationSecretCopyValue(t *testing.T) {
	e := newLiveEnv(t)
	res := e.run(t, IDCopySecret, liveTarget(e.kind(t, resource.Secrets), map[string]string{"key": "password"},
		resource.Ref{Namespace: "payments", Name: "db-credentials"}))
	if res.Copy != "s3cr3t-do-not-show" {
		t.Fatalf("copy = %q", res.Copy)
	}
	if strings.Contains(res.Message, res.Copy) {
		t.Fatal("value in message")
	}
}

func TestIntegrationDeleteThrowawayPod(t *testing.T) {
	e := newLiveEnv(t)
	pods := e.sess.Clientset().CoreV1().Pods("payments")
	name := "vigie-it-throwaway-" + strconv.FormatInt(time.Now().UnixNano()%100000, 10)
	_, err := pods.Create(context.Background(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "payments"},
		Spec: corev1.PodSpec{
			TerminationGracePeriodSeconds: ptr.To[int64](1),
			Containers:                    []corev1.Container{{Name: "pause", Image: "registry.k8s.io/pause:3.10"}},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = pods.Delete(context.Background(), name, metav1.DeleteOptions{GracePeriodSeconds: ptr.To[int64](0)})
	})
	tg := liveTarget(e.kind(t, resource.Pods), nil, resource.Ref{Namespace: "payments", Name: name})
	p, err := e.exec.Plan(context.Background(), IDDelete, tg)
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, p.Preview.Summary, "not managed by a controller: it will NOT be recreated")
	res := e.run(t, IDDelete, tg)
	wantContains(t, res.Message, "Deleted pod payments/"+name)
	eventually(t, 60*time.Second, "pod deletion", func() bool {
		_, err := pods.Get(context.Background(), name, metav1.GetOptions{})
		return apierrors.IsNotFound(err)
	})
}

func TestIntegrationEditApply(t *testing.T) {
	e := newLiveEnv(t)
	cms := e.sess.Clientset().CoreV1().ConfigMaps("payments")
	name := "vigie-it-edit-" + strconv.FormatInt(time.Now().UnixNano()%100000, 10)
	_, err := cms.Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "payments",
			Labels: map[string]string{"tier": "backend"}, Annotations: map[string]string{"note": "remove-me"}},
		Data: map[string]string{"k": "v"},
	}, metav1.CreateOptions{FieldManager: "kubectl-create"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cms.Delete(context.Background(), name, metav1.DeleteOptions{}) })
	cmKind := e.kind(t, resource.ConfigMaps)
	tg := liveTarget(cmKind, nil, resource.Ref{Namespace: "payments", Name: name})

	edit := func(mutate func(string) string) *action.Plan {
		res := e.run(t, IDEdit, tg)
		path := res.Terminal.(*procCommand).cmd.Args[len(res.Terminal.(*procCommand).cmd.Args)-1]
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(mutate(string(data))), 0o600); err != nil {
			t.Fatal(err)
		}
		then, err := res.Then(context.Background(), nil)
		if err != nil || then.Next == nil {
			t.Fatalf("then = %+v, %v", then, err)
		}
		return then.Next
	}
	next := edit(func(s string) string {
		s = strings.Replace(s, "tier: backend", "tier: critical", 1)
		s = strings.Replace(s, "  k: v", "  k: v2", 1)
		return strings.Replace(s, "    note: remove-me\n", "", 1)
	})
	// The labels and data were set by another manager (kubectl-create):
	// server-side apply reports the conflict and offers a forced apply.
	res, err := e.exec.Execute(context.Background(), *next)
	wantErrContains(t, err, "nothing was applied", ".metadata.labels.tier", "kubectl-create")
	if res.Next == nil || res.Next.Target.Params["force"] != "true" {
		t.Fatalf("no forced follow-up: %+v", res.Next)
	}
	if _, err := e.exec.Execute(context.Background(), *res.Next); err != nil {
		t.Fatal(err)
	}
	cm, err := cms.Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if cm.Labels["tier"] != "critical" || cm.Data["k"] != "v2" || cm.Annotations["note"] != "" {
		t.Fatalf("after apply: labels %v data %v annotations %v", cm.Labels, cm.Data, cm.Annotations)
	}
	managers := map[string]bool{}
	for _, mf := range cm.ManagedFields {
		managers[mf.Manager] = true
	}
	if !managers[FieldManager] {
		t.Fatalf("no %q field manager: %v", FieldManager, managers)
	}

	// The object changes between the editor and the apply: refused.
	next = edit(func(s string) string { return strings.Replace(s, "  k: v2", "  k: v3", 1) })
	cm.Data["other"] = "x"
	if _, err := cms.Update(context.Background(), cm, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	_, err = e.exec.Execute(context.Background(), *next)
	wantErrContains(t, err, "was modified since you opened it")
	cm, _ = cms.Get(context.Background(), name, metav1.GetOptions{})
	if cm.Data["k"] != "v2" {
		t.Fatalf("stale edit applied: %v", cm.Data)
	}
}

func TestIntegrationShell(t *testing.T) {
	e := newLiveEnv(t)
	pods, err := e.sess.Clientset().CoreV1().Pods("payments").List(context.Background(), metav1.ListOptions{LabelSelector: "app=api"})
	if err != nil {
		t.Fatal(err)
	}
	var pod string
	for _, p := range pods.Items {
		if podReady(&p) && p.DeletionTimestamp == nil {
			pod = p.Name
			break
		}
	}
	if pod == "" {
		t.Skip("no ready api pod")
	}
	res := e.run(t, IDShell, liveTarget(e.kind(t, resource.Pods), nil, resource.Ref{Namespace: "payments", Name: pod}))
	// Drive the interactive shell like a user: wait for the prompt, type.
	inR, inW := io.Pipe()
	out := &syncBuffer{}
	res.Terminal.SetStdin(inR)
	res.Terminal.SetStdout(out)
	res.Terminal.SetStderr(io.Discard)
	done := make(chan error, 1)
	go func() { done <- res.Terminal.Run() }()
	eventually(t, 15*time.Second, "shell prompt", func() bool { return strings.Contains(out.String(), "#") })
	// busybox asks for the cursor position (ESC[6n): answer it, then type.
	_, _ = inW.Write([]byte("\x1b[1;1R"))
	_, _ = inW.Write([]byte("echo vigie-$((40+2))\r"))
	eventually(t, 15*time.Second, "command output", func() bool { return strings.Contains(out.String(), "vigie-42") })
	_, _ = inW.Write([]byte("exit 3\r"))
	var termErr error
	select {
	case termErr = <-done:
	case <-time.After(15 * time.Second):
		t.Fatalf("shell did not exit; output %q", out.String())
	}
	_ = inW.Close()
	then, err := res.Then(context.Background(), termErr)
	if err != nil {
		t.Fatalf("then: %v (term %v, out %q)", err, termErr, out.String())
	}
	wantContains(t, then.Message, "exit code 3")
}

// syncBuffer is a goroutine-safe bytes.Buffer.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
