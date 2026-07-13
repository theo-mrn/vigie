package builtin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"

	"github.com/muesli/cancelreader"
	"golang.org/x/term"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// DefaultContainerAnnotation names the container kubectl picks by default.
const DefaultContainerAnnotation = "kubectl.kubernetes.io/default-container"

// shellCommand starts bash when the image has it, sh otherwise.
var shellCommand = []string{"/bin/sh", "-c", "command -v bash >/dev/null && exec bash || exec sh"}

// shellAction opens an interactive shell in a container (pods/exec). It
// does not change the cluster but is security-relevant: audited.
type shellAction struct{ env *env }

func (a *shellAction) Descriptor() action.Descriptor {
	return descriptor(action.Descriptor{
		ID: IDShell, Title: "Shell", Key: "s", Audit: true,
		Params: []action.Param{{Name: "container", Prompt: "Container (auto = default container)", Default: Auto}},
	})
}

func (a *shellAction) Applies(k resource.Kind) bool {
	return is(k, resource.Pods) || k.ID() == resource.Containers.ID()
}

// podTarget is the pod and container an action on a pod or container row
// works on.
type podTarget struct {
	sess      *cluster.Session
	pod       *corev1.Pod
	container string
}

// resolvePod fetches the pod of a pod or container row and picks the
// container: the row's, the "container" parameter, the default-container
// annotation, then the first container.
func resolvePod(ctx context.Context, e *env, t action.Target) (podTarget, error) {
	sess, err := e.session(ctx, t)
	if err != nil {
		return podTarget{}, err
	}
	ref := t.Refs[0]
	container := ""
	if t.Kind.ID() == resource.Containers.ID() {
		pr, c, ok := resource.ParseContainerRef(ref)
		if !ok {
			return podTarget{}, userErrorf("%q is not a container reference", ref.Name)
		}
		ref, container = pr, c
	}
	if p := t.Params["container"]; p != "" && p != Auto {
		container = p
	}
	rctx, cancel := withTimeout(ctx)
	pod, err := sess.Clientset().CoreV1().Pods(ref.Namespace).Get(rctx, ref.Name, metav1.GetOptions{})
	cancel()
	if err != nil {
		return podTarget{}, friendly(err, op{verb: "get", resource: "pods", namespace: ref.Namespace, name: ref.Name})
	}
	names := containerNames(pod)
	switch {
	case container != "":
		if !slices.Contains(names, container) {
			return podTarget{}, userErrorf("pod %s has no container %q (containers: %v)", refLabel(ref), container, names)
		}
	case slices.Contains(names, pod.Annotations[DefaultContainerAnnotation]) && pod.Annotations[DefaultContainerAnnotation] != "":
		container = pod.Annotations[DefaultContainerAnnotation]
	case len(pod.Spec.Containers) > 0:
		container = pod.Spec.Containers[0].Name
	default:
		return podTarget{}, userErrorf("pod %s has no container", refLabel(ref))
	}
	return podTarget{sess: sess, pod: pod, container: container}, nil
}

// containerNames lists regular, init and ephemeral containers.
func containerNames(p *corev1.Pod) []string {
	var out []string
	for _, c := range p.Spec.Containers {
		out = append(out, c.Name)
	}
	for _, c := range p.Spec.InitContainers {
		out = append(out, c.Name)
	}
	for _, c := range p.Spec.EphemeralContainers {
		out = append(out, c.Name)
	}
	return out
}

// containerRunning reports whether a container of the pod is running.
func containerRunning(p *corev1.Pod, name string) bool {
	all := slices.Concat(p.Status.ContainerStatuses, p.Status.InitContainerStatuses, p.Status.EphemeralContainerStatuses)
	for _, s := range all {
		if s.Name == name {
			return s.State.Running != nil
		}
	}
	return false
}

func checkExecutable(pt podTarget) error {
	if pt.pod.Status.Phase != corev1.PodRunning {
		return userErrorf("pod %s/%s is %s: cannot open a shell", pt.pod.Namespace, pt.pod.Name, pt.pod.Status.Phase)
	}
	if !containerRunning(pt.pod, pt.container) {
		return userErrorf("container %s of pod %s/%s is not running", pt.container, pt.pod.Namespace, pt.pod.Name)
	}
	return nil
}

func (a *shellAction) Preview(ctx context.Context, t action.Target) (action.Preview, error) {
	pt, err := resolvePod(ctx, a.env, t)
	if err != nil {
		return action.Preview{}, err
	}
	if err := checkExecutable(pt); err != nil {
		return action.Preview{}, err
	}
	return action.Preview{Summary: fmt.Sprintf(
		"Open an interactive shell in container %s of pod %s/%s (context %s): bash if available, else sh.\n"+
			"Needs permission to create pods/exec. Recorded in the audit log.",
		pt.container, pt.pod.Namespace, pt.pod.Name, t.Context)}, nil
}

func (a *shellAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	pt, err := resolvePod(ctx, a.env, t)
	if err != nil {
		return action.Result{}, err
	}
	if err := checkExecutable(pt); err != nil {
		return action.Result{}, err
	}
	opts := &corev1.PodExecOptions{
		Container: pt.container, Command: shellCommand,
		Stdin: true, Stdout: true, Stderr: false, TTY: true, // a TTY merges stderr into stdout
	}
	exec, err := a.env.Exec(pt.sess, pt.pod.Namespace, pt.pod.Name, opts)
	if err != nil {
		return action.Result{}, fmt.Errorf("exec into %s/%s: %w", pt.pod.Namespace, pt.pod.Name, err)
	}
	target := fmt.Sprintf("%s/%s (%s)", pt.pod.Namespace, pt.pod.Name, pt.container)
	then := func(_ context.Context, termErr error) (action.Result, error) {
		var exit utilexec.CodeExitError
		switch {
		case termErr == nil:
			return action.Result{Message: "Shell closed: " + target}, nil
		case errors.As(termErr, &exit):
			// The shell's own exit status (last command), not a failure.
			return action.Result{Message: fmt.Sprintf("Shell closed: %s (exit code %d)", target, exit.Code)}, nil
		}
		return action.Result{}, friendly(termErr, op{verb: "exec into", resource: "pods", namespace: pt.pod.Namespace, name: pt.pod.Name})
	}
	return action.Result{Terminal: &execTerminal{exec: exec, ctx: context.WithoutCancel(ctx)}, Then: then}, nil
}

// execTerminal runs an interactive remote command with the local terminal
// in raw mode, forwarding resizes. It implements action.TerminalCommand.
type execTerminal struct {
	exec   remotecommand.Executor
	ctx    context.Context
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
}

func (t *execTerminal) SetStdin(r io.Reader)  { t.stdin = r }
func (t *execTerminal) SetStdout(w io.Writer) { t.stdout = w }
func (t *execTerminal) SetStderr(w io.Writer) { t.stderr = w }

// Run streams until the remote shell exits. The terminal state is always
// restored, and stdin reading is cancelled so that no keystroke typed after
// the shell exits is lost to the remote side.
func (t *execTerminal) Run() error {
	in, out := t.stdin, t.stdout
	if in == nil {
		in = os.Stdin
	}
	if out == nil {
		out = os.Stdout
	}
	ttyFd := -1
	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		ttyFd = int(f.Fd())
	} else if f, ok := out.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		ttyFd = int(f.Fd())
	}
	var sizes *sizeQueue
	if ttyFd >= 0 {
		state, err := term.MakeRaw(ttyFd)
		if err != nil {
			return fmt.Errorf("set terminal raw mode: %w", err)
		}
		defer term.Restore(ttyFd, state) //nolint:errcheck // best effort on the way out
		sizes = newSizeQueue(ttyFd)
		defer sizes.stop()
	}
	if cr, err := cancelreader.NewReader(in); err == nil {
		defer cr.Close()  // releases the poller
		defer cr.Cancel() // unblock the stdin copy goroutine
		in = cr
	}
	ctx := t.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	opts := remotecommand.StreamOptions{Stdin: in, Stdout: out, Tty: true}
	if sizes != nil {
		opts.TerminalSizeQueue = sizes
	}
	if err := t.exec.StreamWithContext(ctx, opts); err != nil {
		return fmt.Errorf("exec: %w", err)
	}
	return nil
}

// sizeQueue feeds terminal sizes to remotecommand: the initial size, then
// one per resize (SIGWINCH on unix, polling elsewhere).
type sizeQueue struct {
	fd   int
	ch   chan remotecommand.TerminalSize
	done chan struct{}
	once sync.Once
}

func newSizeQueue(fd int) *sizeQueue {
	q := &sizeQueue{fd: fd, ch: make(chan remotecommand.TerminalSize, 1), done: make(chan struct{})}
	q.push()
	go q.watch()
	return q
}

// push sends the current size, dropping a stale pending one.
func (q *sizeQueue) push() {
	w, h, err := term.GetSize(q.fd)
	if err != nil || w <= 0 || h <= 0 {
		return
	}
	s := remotecommand.TerminalSize{Width: clampUint16(w), Height: clampUint16(h)}
	select {
	case <-q.ch:
	default:
	}
	select {
	case q.ch <- s:
	default:
	}
}

// Next implements remotecommand.TerminalSizeQueue.
func (q *sizeQueue) Next() *remotecommand.TerminalSize {
	select {
	case s := <-q.ch:
		return &s
	case <-q.done:
		return nil
	}
}

func (q *sizeQueue) stop() { q.once.Do(func() { close(q.done) }) }

func clampUint16(v int) uint16 {
	if v > 0xFFFF {
		return 0xFFFF
	}
	return uint16(v) //nolint:gosec // clamped above
}
