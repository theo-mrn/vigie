// Package builtin implements the actions shipped with Vigie (ARCHITECTURE.md
// §5.5): delete, scale, restart, cordon/uncordon/drain, edit, shell,
// port-forward, copy name/YAML/Secret value, trigger CronJob, plus the T1
// command plugins declared in config.yaml (§9.8).
//
// Every action resolves the session of Target.Context (never the active
// one), bounds its API calls with timeouts, and turns API errors into
// user-facing text ("forbidden: you cannot delete pods in payments"). The
// executor (package action) does the guard rails, confirmation and audit;
// actions only describe themselves honestly (Writes, Destructive, Audit).
//
// Hidden actions: an action whose ID starts with InternalPrefix is a step of
// another action (the apply step of resource.edit) and must not be listed in
// menus, the palette or the help bar. engine.Actions filters them out.
package builtin

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/url"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/bundle"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/config"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/portforward"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// InternalPrefix starts the ID of internal actions: steps of another action
// that are planned through Result.Next and never offered in menus.
const InternalPrefix = "internal."

// IsInternal reports whether an action ID names an internal action that the
// UI must not list.
func IsInternal(id string) bool { return strings.HasPrefix(id, InternalPrefix) }

// Action IDs.
const (
	IDDelete         = "resource.delete"
	IDDeleteForce    = "pod.delete-force"
	IDScale          = "workload.scale"
	IDRestart        = "workload.restart"
	IDCordon         = "node.cordon"
	IDUncordon       = "node.uncordon"
	IDDrain          = "node.drain"
	IDEdit           = "resource.edit"
	IDEditApply      = InternalPrefix + "resource.edit-apply"
	IDShell          = "pod.shell"
	IDPodDebug       = "pod.debug"
	IDNodeDebug      = "node.debug"
	IDPodCP          = "pod.cp"
	IDRollback       = "workload.rollback"
	IDPause          = "workload.pause"
	IDResume         = "workload.resume"
	IDPortForward    = "pod.port-forward"
	IDCopyName       = "resource.copy-name"
	IDCopyYAML       = "resource.copy-yaml"
	IDCopySecret     = "secret.copy-value"
	IDIncidentBundle = "resource.incident-bundle"
	IDTriggerCron    = "cronjob.trigger"
	CommandIDPrefix  = "cmd." // T1 command plugins: "cmd.<id>"
)

// Default timeouts.
const (
	// RequestTimeout bounds one API call made by an action.
	RequestTimeout = 30 * time.Second
	// DefaultDrainTimeout is the default of the drain "timeout" parameter.
	DefaultDrainTimeout = 5 * time.Minute
	// OutputTimeout bounds a T1 command in output mode.
	OutputTimeout = 30 * time.Second
	// OutputLimit caps what a T1 command in output mode may print.
	OutputLimit = 1 << 20
	// EditTTL is how long an edit stays applicable after the editor closed.
	EditTTL = 30 * time.Minute
)

// Parameter sentinels: every declared parameter is required by the
// executor and an empty value takes the default, so "optional" parameters
// default to a sentinel resolved by the action.
const (
	Auto    = "auto"    // pick a sensible value (port, container, key)
	Current = "current" // keep the current value (replicas)
)

// Sessions resolves the cluster session of a kubeconfig context, opening
// it if needed. The engine provides it (engine.ClusterAccess).
type Sessions func(ctx context.Context, contextName string) (*cluster.Session, error)

// Forwarder starts background port-forwards (*portforward.Manager).
type Forwarder interface {
	Start(req portforward.Request) (portforward.Info, error)
}

// ExecFactory builds the remote command executor of a pod exec. The default
// uses the WebSocket executor with SPDY fallback, like kubectl.
type ExecFactory func(sess *cluster.Session, namespace, pod string, opts *corev1.PodExecOptions) (remotecommand.Executor, error)

// AttachFactory builds the remote command executor of a pod attach. The
// default uses the WebSocket executor with SPDY fallback, like kubectl.
type AttachFactory func(sess *cluster.Session, namespace, pod string, opts *corev1.PodAttachOptions) (remotecommand.Executor, error)

// BundleExporter builds a secret-free incident bundle for ref in contextName.
type BundleExporter func(ctx context.Context, contextName string, ref resource.Ref) (bundle.Result, error)

// Deps are the dependencies of the built-in actions.
type Deps struct {
	// Sessions resolves Target.Context (required).
	Sessions Sessions
	// PortForwards starts port-forwards; nil = pod.port-forward is not registered.
	PortForwards Forwarder
	// Bundle exports secret-free incident bundles; nil = resource.incident-bundle is not registered.
	Bundle BundleExporter
	// Commands are the T1 command plugins (config.Plugins.Commands).
	Commands []config.CommandPlugin

	// Optional; zero values mean the real thing.
	Now     func() time.Time      // clock
	Getenv  func(string) string   // environment ($EDITOR…)
	Environ func() []string       // environment of T1 commands
	TempDir string                // parent of edit temp dirs ("" = os.TempDir())
	Exec    ExecFactory           // pod exec
	Attach  AttachFactory         // pod attach
	Config  func() *config.Config // live config provider (defaults to config.Default)
	Rand    io.Reader             // randomness (job names, edit tokens)
}

// env is the normalized dependencies shared by every action.
type env struct {
	Deps
}

func newEnv(d Deps) *env {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Getenv == nil {
		d.Getenv = os.Getenv
	}
	if d.Environ == nil {
		d.Environ = os.Environ
	}
	if d.Exec == nil {
		d.Exec = defaultExec
	}
	if d.Attach == nil {
		d.Attach = defaultAttach
	}
	if d.Config == nil {
		d.Config = config.Default
	}
	if d.Rand == nil {
		d.Rand = rand.Reader
	}
	return &env{Deps: d}
}

// config returns the current configuration, falling back to defaults.
func (e *env) config() *config.Config {
	if e.Config != nil {
		if cfg := e.Config(); cfg != nil {
			return cfg
		}
	}
	return config.Default()
}

// Register registers every built-in action, then one action per T1
// command plugin. A T1 command that cannot be registered (duplicate ID) is
// reported in the returned error; the others are registered anyway.
func Register(reg action.Registry, d Deps) error {
	if d.Sessions == nil {
		return errors.New("builtin actions: no session provider")
	}
	e := newEnv(d)
	edits := newEditStore(e)
	actions := []action.Action{
		&deleteAction{env: e},
		&deleteForceAction{env: e},
		&scaleAction{env: e},
		&restartAction{env: e},
		&rollbackAction{env: e},
		&pauseAction{env: e, pause: true},
		&pauseAction{env: e, pause: false},
		&cordonAction{env: e, cordon: true},
		&cordonAction{env: e, cordon: false},
		&drainAction{env: e},
		&nodeDebugAction{env: e},
		&editAction{env: e, store: edits},
		&editApplyAction{env: e, store: edits},
		&shellAction{env: e},
		&podDebugAction{env: e},
		&podCPAction{env: e},
		&copyNameAction{},
		&copyYAMLAction{env: e},
		&copySecretAction{env: e},
		&triggerAction{env: e},
	}
	if d.PortForwards != nil {
		actions = append(actions, &portForwardAction{env: e, fwd: d.PortForwards})
	}
	if d.Bundle != nil {
		actions = append(actions, &incidentBundleAction{env: e, export: d.Bundle})
	}
	var errs []error
	for _, a := range actions {
		if err := reg.Register(a); err != nil {
			errs = append(errs, err)
		}
	}
	for _, c := range d.Commands {
		if err := reg.Register(newCommandAction(e, c)); err != nil {
			errs = append(errs, fmt.Errorf("plugin command %q: %w", c.ID, err))
		}
	}
	return errors.Join(errs...)
}

// session resolves the session of a target's context.
func (e *env) session(ctx context.Context, t action.Target) (*cluster.Session, error) {
	if t.Context == "" {
		return nil, errors.New("no context")
	}
	s, err := e.Sessions(ctx, t.Context)
	if err != nil {
		return nil, fmt.Errorf("context %q: %w", t.Context, err)
	}
	if s == nil {
		return nil, fmt.Errorf("context %q: no session", t.Context)
	}
	return s, nil
}

// randString returns n random lower-case alphanumeric characters.
func (e *env) randString(n int) (string, error) {
	const alphabet = "bcdfghjklmnpqrstvwxz2456789" // like k8s utilrand: no vowels, no 0/1/3
	b := make([]byte, n)
	size := big.NewInt(int64(len(alphabet)))
	for i := range b {
		v, err := rand.Int(e.Rand, size)
		if err != nil {
			return "", fmt.Errorf("random: %w", err)
		}
		b[i] = alphabet[v.Int64()]
	}
	return string(b), nil
}

// withTimeout bounds one API call.
func withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, RequestTimeout)
}

// isAPIKind is false for pseudo-kinds that are not API resources
// (containers rows).
func isAPIKind(k resource.Kind) bool {
	return k.ID() != resource.Containers.ID() && k.GVR.Resource != "" && !k.IsViewRow()
}

// is reports whether k is the given builtin kind.
func is(k resource.Kind, want resource.Kind) bool { return k.ID() == want.ID() }

// isAny reports whether k is one of the given builtin kinds.
func isAny(k resource.Kind, want ...resource.Kind) bool {
	for _, w := range want {
		if is(k, w) {
			return true
		}
	}
	return false
}

// kindLabel is the lower-case singular name of a kind ("deployment").
func kindLabel(k resource.Kind) string {
	switch {
	case k.Singular != "":
		return strings.ToLower(k.Singular)
	case k.GVK.Kind != "":
		return strings.ToLower(k.GVK.Kind)
	default:
		return k.GVR.Resource
	}
}

// refLabel renders a ref as "namespace/name" or "name".
func refLabel(r resource.Ref) string {
	if r.Namespace == "" {
		return r.Name
	}
	return r.Namespace + "/" + r.Name
}

// descriptor fills the fields common to every built-in action.
func descriptor(d action.Descriptor) action.Descriptor {
	d.Source = contrib.Builtin
	return d
}

// parseBool parses a yes/no parameter.
func parseBool(name, v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "yes", "y", "1", "on":
		return true, nil
	case "false", "no", "n", "0", "off", "":
		return false, nil
	}
	return false, fmt.Errorf("parameter %s: %q is not yes or no", name, v)
}

// defaultExec builds a pod exec executor from the session's REST config:
// WebSocket first, SPDY when the upgrade fails (proxies, old servers), the
// way kubectl does.
func defaultExec(sess *cluster.Session, namespace, pod string, opts *corev1.PodExecOptions) (remotecommand.Executor, error) {
	return newRemoteExecutor(sess, namespace, pod, "exec", opts)
}

// defaultAttach builds a pod attach executor from the session's REST config:
// WebSocket first, SPDY when the upgrade fails.
func defaultAttach(sess *cluster.Session, namespace, pod string, opts *corev1.PodAttachOptions) (remotecommand.Executor, error) {
	return newRemoteExecutor(sess, namespace, pod, "attach", opts)
}

func newRemoteExecutor(sess *cluster.Session, namespace, pod, sub string, opts runtime.Object) (remotecommand.Executor, error) {
	cfg := sess.RESTConfig()
	if cfg == nil {
		return nil, fmt.Errorf("%s is not available for this session", sub)
	}
	u, err := podSubresourceURL(cfg, namespace, pod, sub, opts)
	if err != nil {
		return nil, err
	}
	spdyExec, err := remotecommand.NewSPDYExecutor(cfg, "POST", u)
	if err != nil {
		return nil, fmt.Errorf("create SPDY executor: %w", err)
	}
	// RFC 6455 §4.1: the WebSocket handshake is a GET.
	wsExec, err := remotecommand.NewWebSocketExecutor(cfg, "GET", u.String())
	if err != nil {
		return spdyExec, nil //nolint:nilerr // SPDY alone still works
	}
	exec, err := remotecommand.NewFallbackExecutor(wsExec, spdyExec, shouldFallback)
	if err != nil {
		return nil, fmt.Errorf("create executor: %w", err)
	}
	return exec, nil
}

// podSubresourceURL builds the URL of a pod subresource (exec, attach, portforward).
func podSubresourceURL(cfg *rest.Config, namespace, pod, sub string, opts runtime.Object) (*url.URL, error) {
	c, err := corev1client.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("create client: %w", err)
	}
	req := c.RESTClient().Post().Resource("pods").Namespace(namespace).Name(pod).SubResource(sub)
	if opts != nil {
		req = req.VersionedParams(opts, scheme.ParameterCodec)
	}
	return req.URL(), nil
}
