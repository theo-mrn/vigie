package builtin

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"

	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// fakeExec is a remote executor that echoes stdin and records options.
type fakeExec struct {
	ns, pod string
	opts    *corev1.PodExecOptions
	stream  remotecommand.StreamOptions
	err     error
}

func (e *fakeExec) Stream(o remotecommand.StreamOptions) error {
	return e.StreamWithContext(context.Background(), o)
}

func (e *fakeExec) StreamWithContext(_ context.Context, o remotecommand.StreamOptions) error {
	e.stream = o
	in, _ := io.ReadAll(o.Stdin)
	_, _ = o.Stdout.Write(append([]byte("echo:"), in...))
	return e.err
}

func shellFixture(t *testing.T) (*fixture, *fakeExec) {
	fe := &fakeExec{}
	multi := runningPod("payments", "api-1", nil,
		corev1.Container{Name: "sidecar"}, corev1.Container{Name: "app"})
	multi.Annotations = map[string]string{DefaultContainerAnnotation: "app"}
	pending := runningPod("payments", "pending", nil)
	pending.Status.Phase = corev1.PodPending
	f := newFixture(t, []runtime.Object{multi, pending, runningPod("payments", "single", nil)}, func(d *Deps) {
		d.Exec = func(_ *cluster.Session, ns, pod string, opts *corev1.PodExecOptions) (remotecommand.Executor, error) {
			fe.ns, fe.pod, fe.opts = ns, pod, opts
			return fe, nil
		}
	})
	return f, fe
}

func TestShellPicksContainer(t *testing.T) {
	f, fe := shellFixture(t)
	pods := f.kind(resource.Pods)

	p := f.plan(IDShell, target(pods, nil, ref("payments", "api-1")))
	wantContains(t, p.Preview.Summary, "container app of pod payments/api-1", "audit log")
	if !p.Action.Audit || p.Action.Writes {
		t.Fatalf("descriptor = %+v", p.Action)
	}

	res, err := f.run(IDShell, target(pods, nil, ref("payments", "api-1")))
	if err != nil {
		t.Fatal(err)
	}
	if fe.opts.Container != "app" || !fe.opts.TTY || !fe.opts.Stdin || fe.opts.Stderr {
		t.Fatalf("exec options = %+v", fe.opts)
	}
	if strings.Join(fe.opts.Command, " ") != "/bin/sh -c command -v bash >/dev/null && exec bash || exec sh" {
		t.Fatalf("command = %q", fe.opts.Command)
	}

	// The terminal command streams through the executor (no TTY here).
	var out bytes.Buffer
	res.Terminal.SetStdin(strings.NewReader("ls\n"))
	res.Terminal.SetStdout(&out)
	res.Terminal.SetStderr(io.Discard)
	termErr := res.Terminal.Run()
	if termErr != nil || out.String() != "echo:ls\n" || !fe.stream.Tty {
		t.Fatalf("Run = %v, out %q", termErr, out.String())
	}
	then, err := res.Then(context.Background(), termErr)
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, then.Message, "Shell closed: payments/api-1 (app)")
	then, err = res.Then(context.Background(), utilexec.CodeExitError{Err: errors.New("exit"), Code: 130})
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, then.Message, "exit code 130")
	_, err = res.Then(context.Background(), errors.New("connection reset"))
	wantErrContains(t, err, "connection reset")

	// Explicit container parameter, then a container row.
	if _, err := f.run(IDShell, target(pods, map[string]string{"container": "sidecar"}, ref("payments", "api-1"))); err != nil {
		t.Fatal(err)
	}
	if fe.opts.Container != "sidecar" {
		t.Fatalf("container = %q", fe.opts.Container)
	}
	row := resource.ContainerRef(resource.Ref{Kind: resource.Pods.ID(), Namespace: "payments", Name: "api-1"}, "sidecar")
	if _, err := f.run(IDShell, target(resource.Containers, nil, row)); err != nil {
		t.Fatal(err)
	}
	if fe.opts.Container != "sidecar" || fe.pod != "api-1" {
		t.Fatalf("container row: %s/%s", fe.pod, fe.opts.Container)
	}
	if _, err := f.run(IDShell, target(pods, nil, ref("payments", "single"))); err != nil || fe.opts.Container != "app" {
		t.Fatalf("first container: %v %q", err, fe.opts.Container)
	}
}

func TestShellErrors(t *testing.T) {
	f, _ := shellFixture(t)
	pods := f.kind(resource.Pods)
	_, err := f.exec.Plan(context.Background(), IDShell, target(pods, nil, ref("payments", "pending")))
	wantErrContains(t, err, "is Pending: cannot open a shell")
	_, err = f.exec.Plan(context.Background(), IDShell, target(pods, map[string]string{"container": "nope"}, ref("payments", "api-1")))
	wantErrContains(t, err, `no container "nope"`)
	_, err = f.exec.Plan(context.Background(), IDShell, target(pods, nil, ref("payments", "gone")))
	wantErrContains(t, err, "pods payments/gone not found")
	forbid(f.c.Kube, "get", "pods", "")
	_, err = f.exec.Plan(context.Background(), IDShell, target(pods, nil, ref("payments", "api-1")))
	wantErrContains(t, err, "forbidden: you cannot get pods in payments")

	// No REST config (fake session): the default factory refuses cleanly.
	if _, err := defaultExec(f.sess, "payments", "api-1", &corev1.PodExecOptions{}); err == nil {
		t.Fatal("defaultExec without REST config: want an error")
	}
}

func TestShellAudited(t *testing.T) {
	f, _ := shellFixture(t)
	if _, err := f.run(IDShell, target(f.kind(resource.Pods), nil, ref("payments", "api-1"))); err != nil {
		t.Fatal(err)
	}
	e := f.audit.all()
	if len(e) != 1 || e[0].ActionID != IDShell {
		t.Fatalf("audit = %+v", e)
	}
}
