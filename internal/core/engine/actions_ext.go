package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/action/builtin"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/portforward"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// secretValueTimeout bounds SecretValue.
const secretValueTimeout = 15 * time.Second

// ErrBinarySecret is returned by SecretValue for a value that is not text.
var ErrBinarySecret = errors.New("secret value is binary")

// ClusterAccess is implemented by the engine returned by New. It gives the
// built-in actions (registered before the engine exists) the session of a
// context and the port-forward manager; the wiring type-asserts it.
type ClusterAccess interface {
	// ClusterSession returns the open session of a kubeconfig context,
	// opening it (bounded by ctx) if needed. It does not change the active
	// session.
	ClusterSession(ctx context.Context, name string) (*cluster.Session, error)
	// PortForwarder returns the engine's port-forward manager. Its
	// port-forwards are listed by PortForwards and stopped by Close.
	PortForwarder() *portforward.Manager
}

var _ ClusterAccess = (*engine)(nil)

// actionsState is the engine state owned by actions: the port-forward
// manager (created on first use, closed by Close).
type actionsState struct {
	once sync.Once
	pf   *portforward.Manager
}

func (s *actionsState) manager() *portforward.Manager {
	s.once.Do(func() { s.pf = portforward.NewManager(portforward.Options{}) })
	return s.pf
}

func (s *actionsState) close() { s.manager().Close() }

// hiddenAction reports actions never listed in menus (internal steps such
// as the apply step of resource.edit).
func hiddenAction(d action.Descriptor) bool { return builtin.IsInternal(d.ID) }

// ClusterSession returns the session of a context, opening it if needed.
// While impersonating, the impersonated context resolves to the temporary
// session: an action never falls back to the real user's identity.
func (e *engine) ClusterSession(ctx context.Context, name string) (*cluster.Session, error) {
	e.mu.RLock()
	closed := e.closed
	e.mu.RUnlock()
	if closed {
		return nil, ErrNoSession
	}
	if s, ok := e.sessionFor(name); ok {
		return s, nil
	}
	ctx, cancel := context.WithTimeout(ctx, e.opts.ConnectTimeout)
	defer cancel()
	s, err := e.mgr.Open(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("open context %q: %w", name, err)
	}
	return s, nil
}

// PortForwarder returns the port-forward manager.
func (e *engine) PortForwarder() *portforward.Manager { return e.acts.manager() }

// PortForwards lists the port-forwards started by actions, every session.
func (e *engine) PortForwards() []PortForward {
	infos := e.acts.manager().List()
	out := make([]PortForward, 0, len(infos))
	for _, i := range infos {
		out = append(out, PortForward{
			ID: i.ID, Context: i.Context, Profile: i.Profile, Target: i.Target, Address: i.Address,
			LocalPort: i.LocalPort, RemotePort: i.RemotePort, Started: i.Started,
			Active: i.Active, Reconnecting: i.Reconnecting, Reconnects: i.Reconnects, Err: i.Err,
		})
	}
	return out
}

// StopPortForward stops one port-forward by ID (or forgets a failed one).
func (e *engine) StopPortForward(id string) error {
	if err := e.acts.manager().Stop(id); err != nil {
		return fmt.Errorf("stop port-forward: %w", err)
	}
	return nil
}

// PortForwardProfiles returns the configured port-forward profiles of the active context.
func (e *engine) PortForwardProfiles() []PortForwardProfileSpec {
	st, _ := e.current()
	if st == nil || e.opts.PortForwardProfiles == nil {
		return nil
	}
	return e.opts.PortForwardProfiles(st.sess.Context)
}

// StartPortForwardProfile resolves and starts every tunnel in the named profile.
func (e *engine) StartPortForwardProfile(ctx context.Context, name string) ([]PortForward, error) {
	st, _ := e.current()
	if st == nil {
		return nil, ErrNoSession
	}
	var prof *PortForwardProfileSpec
	for _, p := range e.PortForwardProfiles() {
		if p.Name == name {
			cp := p
			prof = &cp
			break
		}
	}
	if prof == nil {
		return nil, fmt.Errorf("port-forward profile %q not found", name)
	}
	sess := st.sess
	var started []PortForward
	var errs []error
	for _, entry := range prof.Entries {
		ns := entry.Namespace
		if ns == "" {
			ns = st.sess.Namespace
		}
		if ns == "" {
			ns = "default"
		}
		kindID := resource.Services.ID()
		switch strings.ToLower(strings.TrimSpace(entry.Kind)) {
		case "pod", "po":
			kindID = resource.Pods.ID()
		}
		ref := resource.Ref{Kind: kindID, Namespace: ns, Name: entry.Name}
		remoteParam := entry.RemotePort
		resolved, err := builtin.ResolvePortForward(ctx, sess, ref, remoteParam)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s/%s: %w", ns, entry.Name, err))
			continue
		}
		req := portforward.Request{
			Context:       sess.Context,
			Profile:       name,
			Target:        ref,
			Namespace:     resolved.Namespace,
			Pod:           resolved.Pod,
			LocalPort:     entry.LocalPort,
			RemotePort:    resolved.RemotePort,
			Dial:          resolved.Dial,
			AutoReconnect: true,
			Resolve: func(rctx context.Context) (portforward.Resolved, error) {
				return builtin.ResolvePortForward(rctx, sess, ref, remoteParam)
			},
		}
		info, err := e.acts.manager().Start(req)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s/%s: %w", ns, entry.Name, err))
			continue
		}
		started = append(started, PortForward{
			ID: info.ID, Context: info.Context, Profile: info.Profile, Target: info.Target,
			Address: info.Address, LocalPort: info.LocalPort, RemotePort: info.RemotePort,
			Started: info.Started, Active: info.Active, Reconnecting: info.Reconnecting,
			Reconnects: info.Reconnects, Err: info.Err,
		})
	}
	return started, errors.Join(errs...)
}

// StopPortForwardProfile stops every tunnel belonging to profile name.
func (e *engine) StopPortForwardProfile(name string) int {
	return e.acts.manager().StopProfile(name)
}

// SecretValue fetches one Secret value from the API server of the active
// session, on explicit user request: a fresh GET every time, never cached,
// never logged (§7.4). Binary values are refused (ErrBinarySecret).
func (e *engine) SecretValue(ctx context.Context, ref resource.Ref, key string) (string, error) {
	st, _ := e.current()
	if st == nil {
		return "", ErrNoSession
	}
	if ref.Kind != "" && ref.Kind != resource.Secrets.ID() {
		return "", fmt.Errorf("secret value: %s is not a secret", ref)
	}
	ctx, cancel := context.WithTimeout(ctx, secretValueTimeout)
	defer cancel()
	s, err := st.sess.Clientset().CoreV1().Secrets(ref.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("get secret %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	k, err := builtin.SecretKey(s, key)
	if err != nil {
		return "", fmt.Errorf("secret value: %w", err)
	}
	v := builtin.SecretValueOf(s, k)
	if !utf8.Valid(v) {
		return "", fmt.Errorf("%w (%d bytes)", ErrBinarySecret, len(v))
	}
	return string(v), nil
}

// ActionParams resolves an action's parameters for a target: the action's
// ParamResolver when it has one, else its static Descriptor.Params.
func (e *engine) ActionParams(ctx context.Context, actionID string, t action.Target) ([]action.Param, error) {
	if e.opts.Actions == nil {
		return nil, ErrNoActions
	}
	a, ok := e.opts.Actions.Get(actionID)
	if !ok {
		return nil, fmt.Errorf("unknown action %q", actionID)
	}
	if t.Context == "" {
		if st, _ := e.current(); st != nil {
			t.Context = st.name
		}
	}
	static := a.Descriptor().Params
	r, ok := a.(action.ParamResolver)
	if !ok {
		return static, nil
	}
	params, err := r.ResolveParams(ctx, t)
	if err != nil {
		return static, fmt.Errorf("resolve parameters of %s: %w", actionID, err)
	}
	return params, nil
}
