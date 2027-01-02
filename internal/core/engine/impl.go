package engine

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Background task timeouts.
const (
	accessRefreshTimeout = 20 * time.Second
	crdFetchTimeout      = 10 * time.Second
	crdRetryAfter        = 30 * time.Second
	registryRefreshEvery = 30 * time.Second
)

// engine is the Engine implementation on top of cluster.Manager.
type engine struct {
	opts      Options
	now       func() time.Time
	renderers render.Registry
	mgr       *cluster.Manager

	ctx    context.Context // cancelled by Close: background tasks
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu     sync.RWMutex
	id     uint64
	active *state
	// startErr is why the initial context could not be opened
	// (Options.StartOffline); nil once a session is active.
	startErr error
	states   map[string]*state // by context name
	closed   bool

	acts     actionsState  // port-forwards… (actions_ext.go)
	plug     pluginsState  // plugin host (plugin_backend.go)
	watchdog watchdogState // pinned context health (watchdog.go)
}

// state is the engine's per-session data: row caches and CRD renderers.
type state struct {
	name          string
	baseContext   string
	impersonating bool
	sess          *cluster.Session

	rowsMu sync.Mutex
	rows   map[rowKey]*rowCache

	crdMu      sync.Mutex
	crd        map[string]render.Renderer // kind ID → renderer from printer columns
	crdGen     map[string]uint64
	crdPending map[string]bool
	crdRetry   map[string]time.Time

	accessBusy      atomic.Bool
	lastRegRefresh  atomic.Int64 // unix nanoseconds
	registryRefresh atomic.Bool

	secOnce sync.Once
	sec     *secState // security engine of the session, built on first use

	metricsOnce sync.Once
	metrics     *metricsState // metrics-server integration, built on first use

	clusterOnce sync.Once
	cluster     *clusterState // cluster monitoring (ADR 0010), built on first use

	problems problemsMemo // last Problems reports, by namespace
	apps     appsMemo     // last Apps reports, by namespace
}

// New builds the engine: it loads the kubeconfig and, unless opts.Lazy,
// connects to the initial context (bounded by opts.ConnectTimeout).
func New(opts Options) (Engine, error) {
	opts.withDefaults()
	mgr, err := cluster.NewManager(cluster.ManagerOptions{
		Load:           cluster.LoadOptions{Kubeconfig: opts.Kubeconfig, Discover: opts.KubeconfigDiscover, Context: opts.Context, Namespace: opts.Namespace},
		SessionIdleTTL: opts.SessionIdleTTL,
		CacheIdleTTL:   opts.CacheIdleTTL,
		Now:            opts.Now,
		NewClients:     opts.ClientFactory,
	})
	if err != nil {
		return nil, fmt.Errorf("engine: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := &engine{
		opts: opts, now: opts.Now, renderers: opts.Renderers, mgr: mgr,
		ctx: ctx, cancel: cancel, states: map[string]*state{},
	}
	e.initPlugins()
	if opts.Lazy {
		return e, nil
	}
	name, err := mgr.InitialContext()
	if err != nil {
		e.Close()
		return nil, fmt.Errorf("engine: %w", err)
	}
	cctx, ccancel := context.WithTimeout(ctx, opts.ConnectTimeout)
	defer ccancel()
	if _, err := e.SwitchContext(cctx, name); err != nil {
		if opts.StartOffline {
			slog.Warn("starting without a session", "context", name, "err", err)
			e.mu.Lock()
			e.startErr = err
			e.mu.Unlock()
			return e, nil
		}
		e.Close()
		return nil, fmt.Errorf("engine: %w", err)
	}
	if opts.ImpersonateUser != "" || len(opts.ImpersonateGroups) > 0 {
		if _, err := e.Impersonate(cctx, opts.ImpersonateUser, opts.ImpersonateGroups); err != nil {
			e.Close()
			return nil, fmt.Errorf("engine: %w", err)
		}
	}
	return e, nil
}

// current returns the active session state and the session ID.
func (e *engine) current() (*state, uint64) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.closed {
		return nil, 0
	}
	return e.active, e.id
}

func (e *engine) policy(name string) (labels map[string]string, protected, readOnly bool) {
	if e.opts.ContextPolicy != nil {
		labels, protected, readOnly = e.opts.ContextPolicy(name)
	}
	return labels, protected, readOnly || e.opts.ReadOnly
}

func (e *engine) readOnly() bool {
	st, _ := e.current()
	if st == nil {
		return e.opts.ReadOnly
	}
	if st.impersonating {
		return true
	}
	_, _, ro := e.policy(st.name)
	return ro
}

func (e *engine) info(st *state, id uint64) SessionInfo {
	labels, protected, ro := e.policy(st.name)
	s := st.sess
	if st.impersonating {
		ro = true
	}
	return SessionInfo{
		ID: id, Context: s.Context, Cluster: s.Cluster, User: s.User, Namespace: s.Namespace,
		Labels: labels, Protected: protected, ReadOnly: ro, Server: s.Server,
		Impersonating: s.Impersonate.User, ImpersonateGroups: s.Impersonate.Groups,
	}
}

// Session returns the active session, or ErrNoSession.
func (e *engine) Session() (SessionInfo, error) {
	st, id := e.current()
	if st == nil {
		e.mu.RLock()
		cause := e.startErr
		e.mu.RUnlock()
		if cause != nil {
			return SessionInfo{}, fmt.Errorf("%w: %w", ErrNoSession, cause)
		}
		return SessionInfo{}, ErrNoSession
	}
	return e.info(st, id), nil
}

// Contexts lists the kubeconfig contexts, decorated with the context policy.
func (e *engine) Contexts() ([]ContextInfo, error) {
	ctxs, err := e.mgr.Contexts()
	if err != nil {
		return nil, fmt.Errorf("list contexts: %w", err)
	}
	st, _ := e.current()
	out := make([]ContextInfo, 0, len(ctxs))
	for _, c := range ctxs {
		labels, protected, ro := e.policy(c.Name)
		out = append(out, ContextInfo{
			Name: c.Name, Cluster: c.Cluster, User: c.User, Namespace: c.Namespace, Current: c.Current, Source: c.Source,
			Active: st != nil && st.name == c.Name, Labels: labels, Protected: protected, ReadOnly: ro,
		})
	}
	return out, nil
}

// SwitchContext opens (or reuses a warm) session and makes it active. The
// session ID changes on every call; the previous session stays warm until
// its idle TTL.
func (e *engine) SwitchContext(ctx context.Context, name string) (SessionInfo, error) {
	sess, err := e.mgr.Open(ctx, name)
	if err != nil {
		return SessionInfo{}, fmt.Errorf("switch to context %q: %w", name, err)
	}
	if err := e.mgr.SetActive(name); err != nil {
		return SessionInfo{}, fmt.Errorf("switch to context %q: %w", name, err)
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return SessionInfo{}, ErrNoSession
	}
	st := e.stateForLocked(name, sess)
	var prevTemp *cluster.Session
	if e.active != nil && e.active.impersonating && e.active != st {
		prevTemp = e.active.sess
	}
	e.active = st
	e.startErr = nil
	e.id++
	id := e.id
	e.mu.Unlock()
	if prevTemp != nil {
		prevTemp.Close()
	}

	// Keep the namespace list warm and refresh the permissions in the background.
	sess.Cache().Status(resource.Namespaces, "")
	e.refreshAccess(st, sess.Namespace)
	if e.opts.Metrics.Background {
		e.cluster(st).ensure() // node metrics and disk for the whole session
	}
	e.pluginsContextChanged()
	slog.Info("active context", "context", name, "session", id)
	return e.info(st, id), nil
}

// stateForLocked returns the engine state of a session, dropping states of
// sessions the manager has closed since. Callers hold e.mu.
func (e *engine) stateForLocked(name string, sess *cluster.Session) *state {
	for n, st := range e.states {
		if s, ok := e.mgr.Get(n); !ok || s != st.sess {
			delete(e.states, n)
		}
	}
	if st, ok := e.states[name]; ok && st.sess == sess {
		return st
	}
	st := &state{
		name: name, sess: sess,
		rows: map[rowKey]*rowCache{},
		crd:  map[string]render.Renderer{}, crdGen: map[string]uint64{},
		crdPending: map[string]bool{}, crdRetry: map[string]time.Time{},
	}
	e.states[name] = st
	return st
}

// refreshAccess re-reads the permissions for namespace in the background,
// unless a refresh is already running.
func (e *engine) refreshAccess(st *state, namespace string) {
	if !st.accessBusy.CompareAndSwap(false, true) {
		return
	}
	e.goBackground(func(ctx context.Context) {
		defer st.accessBusy.Store(false)
		ctx, cancel := context.WithTimeout(ctx, accessRefreshTimeout)
		defer cancel()
		if err := st.sess.Access().Refresh(ctx, namespace, st.sess.Registry().All()); err != nil {
			slog.Debug("permission check failed, assuming allowed", "context", st.name, "err", err)
		}
	})
}

// maybeRefreshAccess refreshes the permissions when the namespace changed.
func (e *engine) maybeRefreshAccess(st *state, namespace string) {
	if namespace == AllNamespaces {
		return
	}
	if st.sess.Access().Namespace() == namespace {
		return
	}
	e.refreshAccess(st, namespace)
}

// goBackground runs f in a goroutine tracked by Close.
func (e *engine) goBackground(f func(ctx context.Context)) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.closed {
		return
	}
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		f(e.ctx)
	}()
}

// Kinds lists the kinds the user may list, sorted by title.
func (e *engine) Kinds() []resource.Kind {
	st, _ := e.current()
	if st == nil {
		kinds := resource.Builtins()
		sort.SliceStable(kinds, func(i, j int) bool { return kinds[i].Title() < kinds[j].Title() })
		return kinds
	}
	all := st.sess.Registry().All()
	access := st.sess.Access()
	out := all[:0]
	for _, k := range all {
		if access.CanList(k) {
			out = append(out, k)
		}
	}
	return out
}

// LookupKind resolves an alias, resource name or ID. A miss triggers a
// background discovery refresh (at most every 30s) so new CRDs show up.
func (e *engine) LookupKind(aliasOrName string) (resource.Kind, bool) {
	st, _ := e.current()
	if st == nil {
		for _, k := range resource.Builtins() {
			if k.Matches(aliasOrName) || k.ID() == aliasOrName {
				return k, true
			}
		}
		return resource.Kind{}, false
	}
	if k, ok := st.sess.Registry().Lookup(aliasOrName); ok {
		return k, true
	}
	e.refreshRegistry(st)
	return resource.Kind{}, false
}

func (e *engine) refreshRegistry(st *state) {
	now := e.now()
	if now.Sub(time.Unix(0, st.lastRegRefresh.Load())) < registryRefreshEvery {
		return
	}
	if !st.registryRefresh.CompareAndSwap(false, true) {
		return
	}
	st.lastRegRefresh.Store(now.UnixNano())
	e.goBackground(func(ctx context.Context) {
		defer st.registryRefresh.Store(false)
		ctx, cancel := context.WithTimeout(ctx, cluster.RequestTimeout)
		defer cancel()
		if err := st.sess.Registry().Refresh(ctx); err != nil {
			slog.Debug("discovery refresh failed", "context", st.name, "err", err)
		}
	})
}

// kind resolves a kind against the session registry (discovered verbs and
// versions), falling back to the given one.
func (st *state) kind(k resource.Kind) resource.Kind {
	if rk, ok := st.sess.Registry().ByID(k.ID()); ok {
		return rk
	}
	return k
}

// kindByID resolves a kind ID (resource.Ref.Kind).
func (st *state) kindByID(id string) (resource.Kind, bool) {
	if k, ok := st.sess.Registry().ByID(id); ok {
		return k, true
	}
	for _, k := range resource.Builtins() {
		if k.ID() == id {
			return k, true
		}
	}
	return resource.Kind{}, false
}

// Namespaces lists namespace names from the hot namespace informer. When
// listing namespaces is forbidden (or not loaded yet) it falls back to the
// context's namespace.
func (e *engine) Namespaces() ([]string, error) {
	st, _ := e.current()
	if st == nil {
		return nil, ErrNoSession
	}
	objs, cst := st.sess.Cache().ListWithStatus(resource.Namespaces, "")
	if cst.Forbidden || len(objs) == 0 {
		return []string{st.sess.Namespace}, nil
	}
	names := make([]string, 0, len(objs))
	for _, o := range objs {
		if m, err := meta.Accessor(o); err == nil {
			names = append(names, m.GetName())
		}
	}
	sort.Strings(names)
	return names, nil
}

// object returns the cached object behind a reference.
func (e *engine) object(st *state, ref resource.Ref) (resource.Kind, runtime.Object, error) {
	k, ok := st.kindByID(ref.Kind)
	if !ok {
		return resource.Kind{}, nil, fmt.Errorf("unknown kind %q", ref.Kind)
	}
	obj, err := st.sess.Cache().Get(k, ref.Namespace, ref.Name)
	if err != nil {
		return k, nil, fmt.Errorf("get %s: %w", ref, err)
	}
	return k, obj, nil
}

// Actions lists the actions applicable to a kind; write actions are hidden
// in read-only mode, internal actions (steps planned through Result.Next)
// always.
func (e *engine) Actions(k resource.Kind) []action.Descriptor {
	if e.opts.Actions == nil {
		return nil
	}
	ro := e.readOnly()
	var out []action.Descriptor
	for _, a := range e.opts.Actions.For(k) {
		d := a.Descriptor()
		if ro && leadsToWrite(d) || hiddenAction(d) {
			continue
		}
		out = append(out, d)
	}
	return out
}

// leadsToWrite reports whether read-only mode refuses an action: it writes,
// or it only exists to lead to a write (resource.edit).
func leadsToWrite(d action.Descriptor) bool { return d.Writes || d.Destructive || d.WriteIntent }

// Plan delegates to the executor, filling the target context.
func (e *engine) Plan(ctx context.Context, actionID string, t action.Target) (action.Plan, error) {
	if e.opts.Executor == nil {
		return action.Plan{}, ErrNoActions
	}
	if t.Context == "" {
		if st, _ := e.current(); st != nil {
			t.Context = st.name
		}
	}
	p, err := e.opts.Executor.Plan(ctx, actionID, t)
	if err != nil {
		return p, fmt.Errorf("plan %s: %w", actionID, err)
	}
	if leadsToWrite(p.Action) && p.Blocked == "" && e.readOnly() {
		p.Blocked = ErrReadOnly.Error()
	}
	return p, nil
}

// Execute delegates a confirmed plan to the executor (the audited write path).
func (e *engine) Execute(ctx context.Context, p action.Plan) (action.Result, error) {
	if e.opts.Executor == nil {
		return action.Result{}, ErrNoActions
	}
	if leadsToWrite(p.Action) && e.readOnly() {
		return action.Result{}, ErrReadOnly
	}
	res, err := e.opts.Executor.Execute(ctx, p)
	if err != nil {
		return res, fmt.Errorf("execute %s: %w", p.Action.ID, err)
	}
	return res, nil
}

// Close stops every session, informer and background task.
func (e *engine) Close() {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.closed = true
	var prevTemp *cluster.Session
	if e.active != nil && e.active.impersonating {
		prevTemp = e.active.sess
	}
	e.active = nil
	e.mu.Unlock()
	e.cancel()
	e.acts.close()
	e.closePlugins()
	if prevTemp != nil {
		prevTemp.Close()
	}
	e.mgr.CloseAll()
	e.wg.Wait()
}
