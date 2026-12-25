package builtin

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/config"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

type fakeAttach struct {
	ns, pod string
	opts    *corev1.PodAttachOptions
	stream  remotecommand.StreamOptions
	err     error
}

func (a *fakeAttach) Stream(o remotecommand.StreamOptions) error {
	return a.StreamWithContext(context.Background(), o)
}

func (a *fakeAttach) StreamWithContext(_ context.Context, o remotecommand.StreamOptions) error {
	a.stream = o
	if o.Stdin != nil {
		in, _ := io.ReadAll(o.Stdin)
		if o.Stdout != nil {
			_, _ = o.Stdout.Write(append([]byte("dbg:"), in...))
		}
	}
	return a.err
}

func debugFixture(t *testing.T, objs []runtime.Object, cfg *config.Config, mutate func(*podDebugAction, *nodeDebugAction)) (*fixture, *fakeAttach) {
	t.Helper()
	fa := &fakeAttach{}
	if cfg == nil {
		cfg = config.Default()
	}
	f := newFixture(t, objs, func(d *Deps) {
		d.Config = func() *config.Config { return cfg }
		d.Rand = strings.NewReader("bcdfghjklmnpqrst")
		d.Attach = func(_ *cluster.Session, ns, pod string, opts *corev1.PodAttachOptions) (remotecommand.Executor, error) {
			fa.ns, fa.pod, fa.opts = ns, pod, opts
			return fa, nil
		}
	})
	pa, _ := f.reg.Get(IDPodDebug)
	na, _ := f.reg.Get(IDNodeDebug)
	pda := pa.(*podDebugAction)
	nda := na.(*nodeDebugAction)
	pda.pollInterval = 5 * time.Millisecond
	pda.waitTimeout = 500 * time.Millisecond
	nda.pollInterval = 5 * time.Millisecond
	nda.waitTimeout = 500 * time.Millisecond
	if mutate != nil {
		mutate(pda, nda)
	}
	return f, fa
}

func TestDebugPodPreviewAndProfiles(t *testing.T) {
	cfg := config.Default()
	cfg.Security.AllowedRegistries = []string{"ghcr.io/myorg"}
	pod := runningPod("payments", "api-1", nil,
		corev1.Container{Name: "sidecar"}, corev1.Container{Name: "app"})
	pod.Annotations = map[string]string{DefaultContainerAnnotation: "app"}
	pod.Spec.InitContainers = []corev1.Container{{Name: "init-db"}}

	f, _ := debugFixture(t, []runtime.Object{pod}, cfg, nil)
	pods := f.kind(resource.Pods)

	// ResolveParams lists only regular containers and keeps image free-text.
	act, ok := f.reg.Get(IDPodDebug)
	if !ok {
		t.Fatal("pod.debug not registered")
	}
	resolver := act.(action.ParamResolver)
	params, err := resolver.ResolveParams(context.Background(), target(pods, nil, ref("payments", "api-1")))
	if err != nil {
		t.Fatal(err)
	}
	if len(params[0].Choices) != 2 || params[0].Choices[0] != "sidecar" || params[0].Choices[1] != "app" {
		t.Fatalf("container choices = %v, want [sidecar app]", params[0].Choices)
	}
	if params[0].Default != "app" {
		t.Fatalf("default container = %q, want app", params[0].Default)
	}
	if len(params[1].Choices) != 0 {
		t.Fatalf("image param must be free-text (no Choices), got %v", params[1].Choices)
	}
	if params[1].Default != cfg.Debug.DefaultImage {
		t.Fatalf("default image = %q, want %q", params[1].Default, cfg.Debug.DefaultImage)
	}

	// Preview warns on unapproved registry and mentions ephemeral persistence.
	p := f.plan(IDPodDebug, target(pods, map[string]string{
		"container": "app",
		"image":     "nicolaka/netshoot:latest",
		"profile":   "restricted",
	}, ref("payments", "api-1")))
	wantContains(t, p.Preview.Summary,
		"Attach ephemeral debug container to payments/api-1",
		"target: app",
		"image: nicolaka/netshoot:latest",
		"profile: restricted",
		"Warning: image",
		"security.allowedRegistries",
		"remain in the pod spec",
	)

	// No warning for approved registry.
	p2 := f.plan(IDPodDebug, target(pods, map[string]string{
		"image": "ghcr.io/myorg/netshoot:v1",
	}, ref("payments", "api-1")))
	if strings.Contains(p2.Preview.Summary, "Warning:") {
		t.Fatalf("unexpected registry warning: %s", p2.Preview.Summary)
	}

	// Security context mappings.
	if sc := debugSecurityContext("restricted"); sc == nil || sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot ||
		sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation ||
		sc.Capabilities == nil || len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" ||
		sc.SeccompProfile == nil || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Fatalf("restricted security context = %+v", sc)
	}
	if sc := debugSecurityContext("netadmin"); sc == nil || sc.Capabilities == nil || len(sc.Capabilities.Add) != 2 {
		t.Fatalf("netadmin security context = %+v", sc)
	}
	if sc := debugSecurityContext("sysadmin"); sc == nil || sc.Privileged == nil || !*sc.Privileged {
		t.Fatalf("sysadmin security context = %+v", sc)
	}
	for _, p := range []string{"baseline", "general", "legacy"} {
		if sc := debugSecurityContext(p); sc != nil {
			t.Fatalf("%s security context = %+v, want nil", p, sc)
		}
	}
}

func TestDebugPodRunAndWait(t *testing.T) {
	pod := runningPod("payments", "api-1", nil)
	f, fa := debugFixture(t, []runtime.Object{pod}, nil, nil)

	var updatedEC corev1.EphemeralContainer
	var fieldManager string
	var pollCount atomic.Int32

	f.c.Kube.PrependReactor("update", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "ephemeralcontainers" {
			return false, nil, nil
		}
		ua := a.(k8stesting.UpdateAction)
		updated := ua.GetObject().(*corev1.Pod)
		if opts, ok := a.(interface{ GetUpdateOptions() metav1.UpdateOptions }); ok {
			fieldManager = opts.GetUpdateOptions().FieldManager
		}
		if len(updated.Spec.EphemeralContainers) > 0 {
			updatedEC = updated.Spec.EphemeralContainers[len(updated.Spec.EphemeralContainers)-1]
		}
		// Keep status empty initially; reactor on get will transition to Running.
		return true, updated, nil
	})
	f.c.Kube.PrependReactor("get", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if updatedEC.Name == "" {
			return false, nil, nil
		}
		p := pod.DeepCopy()
		p.Spec.EphemeralContainers = []corev1.EphemeralContainer{updatedEC}
		if pollCount.Add(1) >= 2 {
			p.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{{
				Name:  updatedEC.Name,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}}
		} else {
			p.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{{
				Name:  updatedEC.Name,
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}},
			}}
		}
		return true, p, nil
	})

	pods := f.kind(resource.Pods)
	res, err := f.run(IDPodDebug, target(pods, map[string]string{
		"container": "app",
		"image":     "busybox:1.36",
		"profile":   "sysadmin",
	}, ref("payments", "api-1")))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.HasPrefix(updatedEC.Name, "debugger-") || len(updatedEC.Name) != len("debugger-")+5 {
		t.Fatalf("ephemeral container name = %q", updatedEC.Name)
	}
	if updatedEC.Image != "busybox:1.36" || updatedEC.TargetContainerName != "app" || !updatedEC.Stdin || !updatedEC.TTY {
		t.Fatalf("ephemeral container = %+v", updatedEC)
	}
	if updatedEC.SecurityContext == nil || updatedEC.SecurityContext.Privileged == nil || !*updatedEC.SecurityContext.Privileged {
		t.Fatalf("expected privileged security context, got %+v", updatedEC.SecurityContext)
	}
	if fieldManager != FieldManager {
		t.Fatalf("fieldManager = %q, want %q", fieldManager, FieldManager)
	}
	if fa.ns != "payments" || fa.pod != "api-1" || fa.opts.Container != updatedEC.Name || !fa.opts.Stdin || !fa.opts.Stdout || !fa.opts.TTY {
		t.Fatalf("attach opts = %s/%s %+v", fa.ns, fa.pod, fa.opts)
	}

	var out bytes.Buffer
	res.Terminal.SetStdin(strings.NewReader("id\n"))
	res.Terminal.SetStdout(&out)
	res.Terminal.SetStderr(io.Discard)
	if err := res.Terminal.Run(); err != nil || out.String() != "dbg:id\n" {
		t.Fatalf("terminal Run = %v, out %q", err, out.String())
	}
	then, err := res.Then(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, then.Message, "Debug session closed: payments/api-1 ("+updatedEC.Name+")")
}

func TestDebugPodWaitFailures(t *testing.T) {
	cases := []struct {
		name  string
		state corev1.ContainerState
		want  string
	}{
		{
			name:  "image pull backoff",
			state: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "not found"}},
			want:  "ImagePullBackOff: not found",
		},
		{
			name:  "terminated",
			state: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 2, Reason: "Error"}},
			want:  "terminated before starting (exit code 2: Error)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pod := runningPod("payments", "api-1", nil)
			f, _ := debugFixture(t, []runtime.Object{pod}, nil, nil)
			var ecName string
			f.c.Kube.PrependReactor("update", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
				if a.GetSubresource() != "ephemeralcontainers" {
					return false, nil, nil
				}
				updated := a.(k8stesting.UpdateAction).GetObject().(*corev1.Pod)
				ecName = updated.Spec.EphemeralContainers[0].Name
				return true, updated, nil
			})
			f.c.Kube.PrependReactor("get", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
				if ecName == "" {
					return false, nil, nil
				}
				p := pod.DeepCopy()
				p.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{{Name: ecName, State: tc.state}}
				return true, p, nil
			})
			_, err := f.run(IDPodDebug, target(f.kind(resource.Pods), nil, ref("payments", "api-1")))
			wantErrContains(t, err, tc.want)
		})
	}
}

func TestDebugPodNonRunningRejected(t *testing.T) {
	pod := runningPod("payments", "pending", nil)
	pod.Status.Phase = corev1.PodPending
	f, _ := debugFixture(t, []runtime.Object{pod}, nil, nil)
	_, err := f.exec.Plan(context.Background(), IDPodDebug, target(f.kind(resource.Pods), nil, ref("payments", "pending")))
	wantErrContains(t, err, "is Pending: cannot attach a debug container")
}

func TestNodeDebugPodNaming(t *testing.T) {
	name := debugNodePodName("IP-10-0-1-23.EU-WEST-1.COMPUTE.INTERNAL.VERY-LONG-NODE-NAME-123456", "abcde")
	if len(name) > maxDNS1123LabelLen {
		t.Fatalf("name too long (%d): %q", len(name), name)
	}
	if !strings.HasPrefix(name, "vigie-debug-") || !strings.HasSuffix(name, "-abcde") {
		t.Fatalf("unexpected format: %q", name)
	}
	if strings.ToLower(name) != name || strings.Contains(name, ".") || strings.Contains(name, "--") {
		t.Fatalf("invalid DNS-1123 name: %q", name)
	}
	if got := debugNodePodName("!!!", "abcde"); got != "vigie-debug-node-abcde" {
		t.Fatalf("empty sanitized node name = %q", got)
	}
}

func TestNodeDebugPreviewAndCleanup(t *testing.T) {
	cfg := config.Default()
	cfg.Security.AllowedRegistries = []string{"registry.internal"}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-1.prod"}}
	f, fa := debugFixture(t, []runtime.Object{node}, cfg, nil)

	var createdPod *corev1.Pod
	var deletedName, deletedNS string
	f.c.Kube.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		createdPod = a.(k8stesting.CreateAction).GetObject().(*corev1.Pod).DeepCopy()
		return true, createdPod, nil
	})
	f.c.Kube.PrependReactor("get", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if createdPod == nil {
			return false, nil, nil
		}
		p := createdPod.DeepCopy()
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name:  debugPodContainerName,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}
		return true, p, nil
	})
	f.c.Kube.PrependReactor("delete", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		da := a.(k8stesting.DeleteAction)
		deletedNS, deletedName = da.GetNamespace(), da.GetName()
		return true, nil, nil
	})

	nodes := f.kind(resource.Nodes)
	p := f.plan(IDNodeDebug, target(nodes, nil, ref("", "worker-1.prod")))
	wantContains(t, p.Preview.Summary,
		"host-namespace debug pod",
		"hostPID", "hostNetwork", "hostIPC", "/host",
		"namespace default", "node worker-1.prod",
		"automatically deleted",
		"Warning: image",
	)

	res, err := f.run(IDNodeDebug, target(nodes, map[string]string{
		"image":     "registry.internal/debug:1",
		"namespace": "ops",
	}, ref("", "worker-1.prod")))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if createdPod == nil || createdPod.Namespace != "ops" || createdPod.Spec.NodeName != "worker-1.prod" {
		t.Fatalf("created pod = %+v", createdPod)
	}
	if !createdPod.Spec.HostPID || !createdPod.Spec.HostNetwork || !createdPod.Spec.HostIPC {
		t.Fatalf("host namespaces not enabled: %+v", createdPod.Spec)
	}
	if createdPod.Labels[debugManagedByLabel] != debugManagedByValue {
		t.Fatalf("labels = %+v", createdPod.Labels)
	}
	if createdPod.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Fatalf("restart policy = %v", createdPod.Spec.RestartPolicy)
	}
	if len(createdPod.Spec.Tolerations) != 1 || createdPod.Spec.Tolerations[0].Operator != corev1.TolerationOpExists {
		t.Fatalf("tolerations = %+v", createdPod.Spec.Tolerations)
	}
	if fa.ns != "ops" || fa.pod != createdPod.Name || fa.opts.Container != debugPodContainerName {
		t.Fatalf("attach = %s/%s %+v", fa.ns, fa.pod, fa.opts)
	}

	// Simulate terminal error: pod must still be deleted!
	fa.err = errors.New("connection dropped")
	res.Terminal.SetStdin(strings.NewReader(""))
	res.Terminal.SetStdout(io.Discard)
	res.Terminal.SetStderr(io.Discard)
	termErr := res.Terminal.Run()
	if termErr == nil {
		t.Fatal("expected terminal error")
	}
	if deletedNS != "ops" || deletedName != createdPod.Name {
		t.Fatalf("debug pod not cleaned up on error: got %s/%s, want ops/%s", deletedNS, deletedName, createdPod.Name)
	}
	// Then reports attach error (cleanup succeeded).
	_, err = res.Then(context.Background(), termErr)
	wantErrContains(t, err, "connection dropped")

	// Normal exit reports deletion in Then.
	fa.err = nil
	res2, err := f.run(IDNodeDebug, target(nodes, map[string]string{
		"image":     "registry.internal/debug:1",
		"namespace": "ops",
	}, ref("", "worker-1.prod")))
	if err != nil {
		t.Fatal(err)
	}
	res2.Terminal.SetStdin(strings.NewReader("ls"))
	res2.Terminal.SetStdout(io.Discard)
	res2.Terminal.SetStderr(io.Discard)
	if err := res2.Terminal.Run(); err != nil {
		t.Fatal(err)
	}
	then, err := res2.Then(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, then.Message, "Node debug closed:", "deleted")
}

func TestNodeDebugCleanupOnWaitFailure(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-1"}}
	f, _ := debugFixture(t, []runtime.Object{node}, nil, nil)

	var createdPod *corev1.Pod
	var deleted bool
	f.c.Kube.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		createdPod = a.(k8stesting.CreateAction).GetObject().(*corev1.Pod).DeepCopy()
		return true, createdPod, nil
	})
	f.c.Kube.PrependReactor("get", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if createdPod == nil {
			return false, nil, nil
		}
		p := createdPod.DeepCopy()
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name:  debugPodContainerName,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull"}},
		}}
		return true, p, nil
	})
	f.c.Kube.PrependReactor("delete", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		deleted = true
		return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, createdPod.Name)
	})

	_, err := f.run(IDNodeDebug, target(f.kind(resource.Nodes), nil, ref("", "worker-1")))
	wantErrContains(t, err, "ErrImagePull")
	if !deleted {
		t.Fatal("expected failed debug pod to be deleted immediately")
	}
}
