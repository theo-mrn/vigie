package builtin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilexec "k8s.io/client-go/util/exec"
	"k8s.io/utils/ptr"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security/posture"
)

const (
	defaultDebugPollInterval = 250 * time.Millisecond
	defaultDebugWaitTimeout  = 2 * time.Minute
	debugPodCleanupTimeout   = 15 * time.Second
	debugPodContainerName    = "debugger"
	debugManagedByLabel      = "app.kubernetes.io/managed-by"
	debugManagedByValue      = "vigie"
	debugPodNamePrefix       = "vigie-debug-"
	maxDNS1123LabelLen       = 63
	debugSuffixLen           = 5
)

var debugProfiles = []string{"general", "baseline", "restricted", "netadmin", "sysadmin", "legacy"}

var (
	_ action.ParamResolver = (*podDebugAction)(nil)
	_ action.ParamResolver = (*nodeDebugAction)(nil)
)

// --- pod.debug --------------------------------------------------------------

// podDebugAction attaches an ephemeral debug container to a running pod.
type podDebugAction struct {
	env          *env
	pollInterval time.Duration // 0 uses defaultDebugPollInterval
	waitTimeout  time.Duration // 0 uses defaultDebugWaitTimeout
}

func (a *podDebugAction) Descriptor() action.Descriptor {
	return descriptor(action.Descriptor{
		ID: IDPodDebug, Title: "Debug container", Key: "x", Writes: true, Audit: true,
		Params: []action.Param{
			{Name: "container", Prompt: "Target container", Optional: true},
			{Name: "image", Prompt: "Debug image", Optional: true},
			{Name: "profile", Prompt: "Security profile", Choices: slices.Clone(debugProfiles), Default: "general"},
		},
	})
}

func (a *podDebugAction) Applies(k resource.Kind) bool {
	return is(k, resource.Pods) && (k.Can("update") || k.Can("patch"))
}

// ResolveParams implements action.ParamResolver.
func (a *podDebugAction) ResolveParams(ctx context.Context, t action.Target) ([]action.Param, error) {
	params := a.Descriptor().Params
	cfg := a.env.config()
	params[1].Default = cfg.Debug.DefaultImage
	profile := cfg.Debug.TargetProfile
	if profile == "" {
		profile = "general"
	}
	params[2].Default = profile
	if len(t.Refs) == 0 {
		return params, errNoTarget(IDPodDebug)
	}
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return params, err
	}
	pod, rowContainer, err := cachedPod(ctx, sess, t)
	if err != nil {
		return params, err
	}
	names := regularContainerNames(pod)
	if len(names) == 0 {
		return params, nil
	}
	params[0].Choices = names
	params[0].Default = defaultContainer(pod, names, rowContainer, t.Params["container"])
	return params, nil
}

type podDebugSpec struct {
	sess      *cluster.Session
	pod       *corev1.Pod
	container string
	image     string
	profile   string
}

func (a *podDebugAction) resolve(ctx context.Context, t action.Target) (podDebugSpec, error) {
	if len(t.Refs) == 0 {
		return podDebugSpec{}, errNoTarget(IDPodDebug)
	}
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return podDebugSpec{}, err
	}
	ref := t.Refs[0]
	rowContainer := ""
	if t.Kind.ID() == resource.Containers.ID() {
		pr, c, ok := resource.ParseContainerRef(ref)
		if !ok {
			return podDebugSpec{}, userErrorf("%q is not a container reference", ref.Name)
		}
		ref, rowContainer = pr, c
	}
	rctx, cancel := withTimeout(ctx)
	pod, err := sess.Clientset().CoreV1().Pods(ref.Namespace).Get(rctx, ref.Name, metav1.GetOptions{})
	cancel()
	if err != nil {
		return podDebugSpec{}, friendly(err, op{verb: "get", resource: "pods", namespace: ref.Namespace, name: ref.Name})
	}
	if pod.Status.Phase != corev1.PodRunning {
		return podDebugSpec{}, userErrorf("pod %s/%s is %s: cannot attach a debug container", pod.Namespace, pod.Name, pod.Status.Phase)
	}
	cfg := a.env.config()
	img := strings.TrimSpace(t.Params["image"])
	if img == "" {
		img = cfg.Debug.DefaultImage
	}
	if err := validateNoWhitespace("image", img); err != nil {
		return podDebugSpec{}, err
	}
	profile := strings.TrimSpace(t.Params["profile"])
	if profile == "" {
		profile = cfg.Debug.TargetProfile
	}
	if profile == "" {
		profile = "general"
	}
	if !slices.Contains(debugProfiles, profile) {
		return podDebugSpec{}, userErrorf("invalid security profile %q (valid: %s)", profile, strings.Join(debugProfiles, ", "))
	}
	names := regularContainerNames(pod)
	target := strings.TrimSpace(t.Params["container"])
	if target == "" {
		target = rowContainer
	}
	if target == Auto {
		target = ""
		if len(names) > 0 {
			target = defaultContainer(pod, names, rowContainer, "")
		}
	}
	if target != "" && !slices.Contains(names, target) {
		return podDebugSpec{}, userErrorf("pod %s/%s has no regular container %q (containers: %v)", pod.Namespace, pod.Name, target, names)
	}
	return podDebugSpec{sess: sess, pod: pod, container: target, image: img, profile: profile}, nil
}

func (a *podDebugAction) Preview(ctx context.Context, t action.Target) (action.Preview, error) {
	spec, err := a.resolve(ctx, t)
	if err != nil {
		return action.Preview{}, err
	}
	targetLabel := spec.container
	if targetLabel == "" {
		targetLabel = "none"
	}
	lines := []string{
		fmt.Sprintf("Attach ephemeral debug container to %s/%s (target: %s, image: %s, profile: %s).",
			spec.pod.Namespace, spec.pod.Name, targetLabel, spec.image, spec.profile),
		"Ephemeral containers cannot be removed and remain in the pod spec until the pod is recreated.",
	}
	cfg := a.env.config()
	if len(cfg.Security.AllowedRegistries) > 0 && !posture.RegistryAllowed(spec.image, cfg.Security.AllowedRegistries) {
		lines = append(lines, fmt.Sprintf("Warning: image %q is outside security.allowedRegistries (%s).",
			spec.image, strings.Join(cfg.Security.AllowedRegistries, ", ")))
	}
	return action.Preview{Summary: strings.Join(lines, "\n")}, nil
}

func (a *podDebugAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	spec, err := a.resolve(ctx, t)
	if err != nil {
		return action.Result{}, err
	}
	suffix, err := a.env.randString(debugSuffixLen)
	if err != nil {
		return action.Result{}, err
	}
	dbgName := "debugger-" + suffix
	podCopy := spec.pod.DeepCopy()
	podCopy.Spec.EphemeralContainers = append(podCopy.Spec.EphemeralContainers, corev1.EphemeralContainer{
		EphemeralContainerCommon: corev1.EphemeralContainerCommon{
			Name:            dbgName,
			Image:           spec.image,
			ImagePullPolicy: corev1.PullIfNotPresent,
			Stdin:           true,
			TTY:             true,
			SecurityContext: debugSecurityContext(spec.profile),
		},
		TargetContainerName: spec.container,
	})
	rctx, cancel := withTimeout(ctx)
	_, err = spec.sess.Clientset().CoreV1().Pods(spec.pod.Namespace).UpdateEphemeralContainers(
		rctx, spec.pod.Name, podCopy, metav1.UpdateOptions{FieldManager: FieldManager})
	cancel()
	if err != nil {
		return action.Result{}, friendly(err, op{
			verb: "update ephemeralcontainers on", resource: "pods",
			namespace: spec.pod.Namespace, name: spec.pod.Name,
		})
	}
	if err := waitForContainerRunning(ctx, spec.sess, spec.pod.Namespace, spec.pod.Name, dbgName, true, a.pollInterval, a.waitTimeout); err != nil {
		return action.Result{}, err
	}
	exec, err := a.env.Attach(spec.sess, spec.pod.Namespace, spec.pod.Name, &corev1.PodAttachOptions{
		Container: dbgName, Stdin: true, Stdout: true, TTY: true,
	})
	if err != nil {
		return action.Result{}, fmt.Errorf("attach to %s/%s (%s): %w", spec.pod.Namespace, spec.pod.Name, dbgName, err)
	}
	target := fmt.Sprintf("%s/%s (%s)", spec.pod.Namespace, spec.pod.Name, dbgName)
	then := func(_ context.Context, termErr error) (action.Result, error) {
		var exit utilexec.CodeExitError
		switch {
		case termErr == nil:
			return action.Result{Message: "Debug session closed: " + target}, nil
		case errors.As(termErr, &exit):
			return action.Result{Message: fmt.Sprintf("Debug session closed: %s (exit code %d)", target, exit.Code)}, nil
		}
		return action.Result{}, friendly(termErr, op{verb: "attach to", resource: "pods", namespace: spec.pod.Namespace, name: spec.pod.Name})
	}
	return action.Result{Terminal: &execTerminal{exec: exec, ctx: context.WithoutCancel(ctx)}, Then: then}, nil
}

// --- node.debug -------------------------------------------------------------

// nodeDebugAction creates a privileged host-namespace debug pod on a node,
// attaches to it, and always deletes the pod when the session exits.
type nodeDebugAction struct {
	env          *env
	pollInterval time.Duration // 0 uses defaultDebugPollInterval
	waitTimeout  time.Duration // 0 uses defaultDebugWaitTimeout
}

func (a *nodeDebugAction) Descriptor() action.Descriptor {
	return descriptor(action.Descriptor{
		ID: IDNodeDebug, Title: "Debug node", Key: "x", Writes: true, Audit: true,
		Params: []action.Param{
			{Name: "image", Prompt: "Debug image", Optional: true},
			{Name: "namespace", Prompt: "Namespace", Optional: true},
		},
	})
}

func (a *nodeDebugAction) Applies(k resource.Kind) bool {
	return is(k, resource.Nodes) && k.Can("get")
}

// ResolveParams implements action.ParamResolver.
func (a *nodeDebugAction) ResolveParams(_ context.Context, _ action.Target) ([]action.Param, error) {
	params := a.Descriptor().Params
	cfg := a.env.config()
	img := cfg.Debug.NodeImage
	if img == "" {
		img = cfg.Debug.DefaultImage
	}
	params[0].Default = img
	params[1].Default = cfg.Debug.NodeNamespace
	return params, nil
}

type nodeDebugSpec struct {
	sess      *cluster.Session
	node      *corev1.Node
	image     string
	namespace string
}

func (a *nodeDebugAction) resolve(ctx context.Context, t action.Target) (nodeDebugSpec, error) {
	if len(t.Refs) == 0 {
		return nodeDebugSpec{}, errNoTarget(IDNodeDebug)
	}
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return nodeDebugSpec{}, err
	}
	nodeName := t.Refs[0].Name
	rctx, cancel := withTimeout(ctx)
	node, err := sess.Clientset().CoreV1().Nodes().Get(rctx, nodeName, metav1.GetOptions{})
	cancel()
	if err != nil {
		return nodeDebugSpec{}, friendly(err, op{verb: "get", resource: "nodes", name: nodeName})
	}
	cfg := a.env.config()
	img := strings.TrimSpace(t.Params["image"])
	if img == "" {
		img = cfg.Debug.NodeImage
		if img == "" {
			img = cfg.Debug.DefaultImage
		}
	}
	if err := validateNoWhitespace("image", img); err != nil {
		return nodeDebugSpec{}, err
	}
	ns := strings.TrimSpace(t.Params["namespace"])
	if ns == "" {
		ns = cfg.Debug.NodeNamespace
	}
	if err := validateNoWhitespace("namespace", ns); err != nil {
		return nodeDebugSpec{}, err
	}
	return nodeDebugSpec{sess: sess, node: node, image: img, namespace: ns}, nil
}

func (a *nodeDebugAction) Preview(ctx context.Context, t action.Target) (action.Preview, error) {
	spec, err := a.resolve(ctx, t)
	if err != nil {
		return action.Preview{}, err
	}
	lines := []string{
		fmt.Sprintf("Warning: create a host-namespace debug pod (hostPID, hostNetwork, hostIPC, host filesystem mounted at /host) in namespace %s on node %s (image: %s).",
			spec.namespace, spec.node.Name, spec.image),
		"The debug pod is automatically deleted when the session exits.",
	}
	cfg := a.env.config()
	if len(cfg.Security.AllowedRegistries) > 0 && !posture.RegistryAllowed(spec.image, cfg.Security.AllowedRegistries) {
		lines = append(lines, fmt.Sprintf("Warning: image %q is outside security.allowedRegistries (%s).",
			spec.image, strings.Join(cfg.Security.AllowedRegistries, ", ")))
	}
	return action.Preview{Summary: strings.Join(lines, "\n")}, nil
}

func (a *nodeDebugAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	spec, err := a.resolve(ctx, t)
	if err != nil {
		return action.Result{}, err
	}
	suffix, err := a.env.randString(debugSuffixLen)
	if err != nil {
		return action.Result{}, err
	}
	podName := debugNodePodName(spec.node.Name, suffix)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: spec.namespace,
			Labels:    map[string]string{debugManagedByLabel: debugManagedByValue},
		},
		Spec: corev1.PodSpec{
			NodeName:      spec.node.Name,
			RestartPolicy: corev1.RestartPolicyNever,
			HostPID:       true,
			HostNetwork:   true,
			HostIPC:       true,
			Tolerations:   []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			Volumes: []corev1.Volume{{
				Name: "host-root",
				VolumeSource: corev1.VolumeSource{
					HostPath: &corev1.HostPathVolumeSource{Path: "/"},
				},
			}},
			Containers: []corev1.Container{{
				Name:            debugPodContainerName,
				Image:           spec.image,
				ImagePullPolicy: corev1.PullIfNotPresent,
				Stdin:           true,
				TTY:             true,
				VolumeMounts:    []corev1.VolumeMount{{Name: "host-root", MountPath: "/host"}},
			}},
		},
	}
	rctx, cancel := withTimeout(ctx)
	_, err = spec.sess.Clientset().CoreV1().Pods(spec.namespace).Create(rctx, pod, metav1.CreateOptions{FieldManager: FieldManager})
	cancel()
	if err != nil {
		return action.Result{}, friendly(err, op{verb: "create", resource: "pods", namespace: spec.namespace, name: podName})
	}
	deletePod := func() error {
		dctx, dcancel := context.WithTimeout(context.Background(), debugPodCleanupTimeout)
		defer dcancel()
		delErr := spec.sess.Clientset().CoreV1().Pods(spec.namespace).Delete(dctx, podName, metav1.DeleteOptions{})
		if apierrors.IsNotFound(delErr) {
			return nil
		}
		return delErr
	}
	if err := waitForContainerRunning(ctx, spec.sess, spec.namespace, podName, debugPodContainerName, false, a.pollInterval, a.waitTimeout); err != nil {
		if delErr := deletePod(); delErr != nil {
			return action.Result{}, errors.Join(err, fmt.Errorf("cleanup debug pod %s/%s: %w", spec.namespace, podName, delErr))
		}
		return action.Result{}, err
	}
	exec, err := a.env.Attach(spec.sess, spec.namespace, podName, &corev1.PodAttachOptions{
		Container: debugPodContainerName, Stdin: true, Stdout: true, TTY: true,
	})
	if err != nil {
		if delErr := deletePod(); delErr != nil {
			return action.Result{}, errors.Join(
				fmt.Errorf("attach to %s/%s: %w", spec.namespace, podName, err),
				fmt.Errorf("cleanup debug pod %s/%s: %w", spec.namespace, podName, delErr),
			)
		}
		return action.Result{}, fmt.Errorf("attach to %s/%s: %w", spec.namespace, podName, err)
	}
	ct := &cleanupTerminal{
		inner:   &execTerminal{exec: exec, ctx: context.WithoutCancel(ctx)},
		cleanup: deletePod,
	}
	target := fmt.Sprintf("%s/%s", spec.namespace, podName)
	then := func(_ context.Context, termErr error) (action.Result, error) {
		var exit utilexec.CodeExitError
		if ct.cleanupErr != nil {
			return action.Result{}, fmt.Errorf("debug pod %s was not deleted cleanly: %w", target, ct.cleanupErr)
		}
		switch {
		case termErr == nil:
			return action.Result{Message: fmt.Sprintf("Node debug closed: %s deleted", target)}, nil
		case errors.As(termErr, &exit):
			return action.Result{Message: fmt.Sprintf("Node debug closed: %s deleted (exit code %d)", target, exit.Code)}, nil
		}
		return action.Result{}, friendly(termErr, op{verb: "attach to", resource: "pods", namespace: spec.namespace, name: podName})
	}
	return action.Result{Terminal: ct, Then: then}, nil
}

// --- helpers ----------------------------------------------------------------

func regularContainerNames(p *corev1.Pod) []string {
	if len(p.Spec.Containers) == 0 {
		return nil
	}
	out := make([]string, 0, len(p.Spec.Containers))
	for _, c := range p.Spec.Containers {
		out = append(out, c.Name)
	}
	return out
}

func validateNoWhitespace(param, v string) error {
	if v == "" {
		return userErrorf("parameter %s must not be empty", param)
	}
	if strings.ContainsFunc(v, unicode.IsSpace) {
		return userErrorf("parameter %s %q must not contain whitespace", param, v)
	}
	return nil
}

func debugSecurityContext(profile string) *corev1.SecurityContext {
	switch profile {
	case "restricted":
		return &corev1.SecurityContext{
			AllowPrivilegeEscalation: ptr.To(false),
			RunAsNonRoot:             ptr.To(true),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		}
	case "netadmin":
		return &corev1.SecurityContext{
			Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"NET_ADMIN", "NET_RAW"}},
		}
	case "sysadmin":
		return &corev1.SecurityContext{Privileged: ptr.To(true)}
	default:
		return nil
	}
}

// debugNodePodName builds a valid DNS-1123 pod name (<= 63 chars) of the form
// vigie-debug-<sanitizedNode>-<suffix>.
func debugNodePodName(nodeName, suffix string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(nodeName) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
		default:
			if b.Len() > 0 && b.String()[b.Len()-1] != '-' {
				b.WriteByte('-')
			}
		}
	}
	san := strings.Trim(b.String(), "-")
	maxNodeLen := maxDNS1123LabelLen - len(debugPodNamePrefix) - 1 - len(suffix)
	if len(san) > maxNodeLen {
		san = strings.TrimRight(san[:maxNodeLen], "-")
	}
	if san == "" {
		san = "node"
	}
	return debugPodNamePrefix + san + "-" + suffix
}

func waitForContainerRunning(
	ctx context.Context,
	sess *cluster.Session,
	ns, podName, container string,
	isEphemeral bool,
	pollInterval, waitTimeout time.Duration,
) error {
	if pollInterval <= 0 {
		pollInterval = defaultDebugPollInterval
	}
	if waitTimeout <= 0 {
		waitTimeout = defaultDebugWaitTimeout
	}
	wctx, cancel := context.WithTimeout(ctx, waitTimeout)
	defer cancel()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		rctx, rcancel := withTimeout(wctx)
		pod, err := sess.Clientset().CoreV1().Pods(ns).Get(rctx, podName, metav1.GetOptions{})
		rcancel()
		if err != nil {
			if errors.Is(wctx.Err(), context.DeadlineExceeded) {
				return userErrorf("timed out waiting for debug container %s in %s/%s to start", container, ns, podName)
			}
			return friendly(err, op{verb: "get", resource: "pods", namespace: ns, name: podName})
		}
		if st, ok := findContainerStatus(pod, container, isEphemeral); ok {
			if st.State.Running != nil {
				return nil
			}
			if st.State.Terminated != nil {
				term := st.State.Terminated
				if term.Message != "" {
					return userErrorf("debug container %s in %s/%s terminated before starting (exit code %d: %s: %s)",
						container, ns, podName, term.ExitCode, term.Reason, term.Message)
				}
				return userErrorf("debug container %s in %s/%s terminated before starting (exit code %d: %s)",
					container, ns, podName, term.ExitCode, term.Reason)
			}
			if st.State.Waiting != nil && isFatalWaitingReason(st.State.Waiting.Reason) {
				w := st.State.Waiting
				if w.Message != "" {
					return userErrorf("debug container %s in %s/%s failed to start (%s: %s)",
						container, ns, podName, w.Reason, w.Message)
				}
				return userErrorf("debug container %s in %s/%s failed to start (%s)",
					container, ns, podName, w.Reason)
			}
		}
		select {
		case <-wctx.Done():
			if errors.Is(wctx.Err(), context.DeadlineExceeded) {
				return userErrorf("timed out waiting for debug container %s in %s/%s to start", container, ns, podName)
			}
			return fmt.Errorf("wait for debug container %s in %s/%s: %w", container, ns, podName, wctx.Err())
		case <-ticker.C:
		}
	}
}

func findContainerStatus(pod *corev1.Pod, name string, isEphemeral bool) (corev1.ContainerStatus, bool) {
	list := pod.Status.ContainerStatuses
	if isEphemeral {
		list = pod.Status.EphemeralContainerStatuses
	}
	for _, st := range list {
		if st.Name == name {
			return st, true
		}
	}
	return corev1.ContainerStatus{}, false
}

func isFatalWaitingReason(reason string) bool {
	switch reason {
	case "ImagePullBackOff", "ErrImagePull", "InvalidImageName", "CreateContainerConfigError", "CreateContainerError", "RunContainerError":
		return true
	default:
		return false
	}
}

// cleanupTerminal wraps a TerminalCommand and guarantees cleanup runs once
// when Run returns, even if the inner command fails or is interrupted.
type cleanupTerminal struct {
	inner      action.TerminalCommand
	cleanup    func() error
	cleanupErr error
	once       sync.Once
}

func (t *cleanupTerminal) SetStdin(r io.Reader)  { t.inner.SetStdin(r) }
func (t *cleanupTerminal) SetStdout(w io.Writer) { t.inner.SetStdout(w) }
func (t *cleanupTerminal) SetStderr(w io.Writer) { t.inner.SetStderr(w) }

func (t *cleanupTerminal) Run() error {
	defer t.once.Do(func() {
		if t.cleanup != nil {
			t.cleanupErr = t.cleanup()
		}
	})
	return t.inner.Run()
}
