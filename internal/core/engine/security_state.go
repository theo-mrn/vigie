package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/cache"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/core/security/celrule"
	"github.com/theo-mrn/vigie/internal/core/security/images"
	"github.com/theo-mrn/vigie/internal/core/security/posture"
	"github.com/theo-mrn/vigie/internal/core/security/rbac"
)

// Security background tuning.
const (
	// depsDebounce coalesces changes of the objects volatile rules look at
	// (ServiceAccounts, NetworkPolicies) and of Trivy Operator reports.
	depsDebounce = 200 * time.Millisecond
	// secSweepEvery is how often cached findings of deleted objects are dropped.
	secSweepEvery = time.Minute
	// secBatch is the number of objects a worker evaluates between two
	// checks of the queue (and of cancellation).
	secBatch = 128
	// pluginFindingsEvery is how often the findings of plugins are refreshed.
	pluginFindingsEvery = 30 * time.Second
	// secNotifyEvery throttles the "rows changed" notifications of workers.
	secNotifyEvery = 200 * time.Millisecond
)

// errNotSynced is the "unknown yet" answer of the listers handed to the
// posture rules: the rules then report nothing.
var errNotSynced = errors.New("not synced yet")

// rbacKinds are the kinds the RBAC analysis is built from.
var rbacKinds = []resource.Kind{resource.Roles, resource.ClusterRoles, resource.RoleBindings, resource.ClusterRoleBindings}

// isRBACFindingKind reports whether the findings of a kind come from the RBAC analysis.
func isRBACFindingKind(id string) bool {
	switch id {
	case resource.ServiceAccounts.ID(), resource.RoleBindings.ID(), resource.ClusterRoleBindings.ID(),
		resource.Roles.ID(), resource.ClusterRoles.ID():
		return true
	}
	return false
}

// secState is the security engine of one session: posture rules and their
// evaluator, findings providers (RBAC analysis, image reports), the
// per-object findings cache behind the SEC column and the overview, and the
// background tasks keeping them fresh. Built on first use (see engine.sec).
type secState struct {
	e  *engine
	st *state

	rules     *security.RuleRegistry
	eval      *security.Evaluator
	providers *security.ProviderRegistry
	rbacProv  *rbac.Provider
	pathProv  *rbac.PathProvider
	cli       *images.CLI
	opCache   *images.OperatorCache
	// policies are the PolicyReport and Gatekeeper providers (§7.6).
	policies []*policyProvider
	kindMemo sync.Map // "apiVersion\x00kind" → resolvedKind

	// epoch is bumped when something the cached findings depend on, other
	// than the object itself, changed: ServiceAccounts or NetworkPolicies
	// (volatile rules), the RBAC analysis, image reports.
	epoch atomic.Uint64

	mu         sync.Mutex
	entries    map[types.UID]*secEntry
	queue      map[types.UID]secJob
	workers    int
	touched    map[string]resource.Kind
	lastNotify time.Time
	nextVer    uint64
	colMemo    map[string]colMemo

	rbacOnce   sync.Once
	rbacMu     sync.Mutex
	rbacStatus rbacStatus

	opOnce  sync.Once
	opIndex atomic.Pointer[images.OperatorIndex]
	opSync  atomic.Bool

	scanMu  sync.Mutex
	scanned map[string][]images.Report // by ref key: last scan results (CLI)

	versionOnce sync.Once

	swept time.Time // used by tick only
}

// secEntry is the cached security state of one object.
type secEntry struct {
	kind    resource.Kind
	rv      string
	epoch   uint64
	gen     uint64
	posture []security.Finding // posture findings, sorted
	summary security.Summary   // posture + providers
	cell    render.Cell
	ver     uint64 // changes whenever cell changes; 0 is never used
	stale   bool   // to evaluate again, see objectsChanged
}

type secJob struct {
	kind resource.Kind
	obj  runtime.Object
}

type colMemo struct {
	gen uint64
	ok  bool
}

type rbacStatus struct {
	synced    bool
	forbidden bool
	err       error
}

// sec returns the security engine of a session, building it on first use.
func (e *engine) sec(st *state) *secState {
	st.secOnce.Do(func() { st.sec = e.newSecState(st) })
	return st.sec
}

func (e *engine) newSecState(st *state) *secState {
	ss := &secState{
		e: e, st: st,
		rules:     security.NewRuleRegistry(),
		providers: security.NewProviderRegistry(),
		rbacProv:  rbac.NewProvider(nil),
		pathProv:  rbac.NewPathProvider(nil, nil),
		cli:       images.NewCLI(e.opts.Security.cliOptions(e.now)),
		opCache:   images.NewOperatorCache(),
		entries:   map[types.UID]*secEntry{},
		queue:     map[types.UID]secJob{},
		touched:   map[string]resource.Kind{},
		colMemo:   map[string]colMemo{},
		scanned:   map[string][]images.Report{},
		nextVer:   1,
	}
	so := e.opts.Security
	rules := posture.DefaultRules(posture.Options{
		AllowedRegistries: so.AllowedRegistries,
		NetworkPolicies:   posture.NetworkPolicyListerFunc(ss.networkPolicies),
		ServiceAccounts:   posture.ServiceAccountGetterFunc(ss.serviceAccount),
		ExcludeNamespaces: so.ExcludeNamespaces,
		Disabled:          so.DisabledRules,
	})
	if err := ss.rules.Register(rules...); err != nil {
		slog.Error("security: register posture rules", "err", err)
	}
	if len(so.CustomRules) > 0 || len(so.RuleFiles) > 0 {
		specs := append([]celrule.RuleSpec(nil), so.CustomRules...)
		if len(so.RuleFiles) > 0 {
			loaded, err := celrule.LoadFiles(so.RuleFiles)
			if err != nil {
				slog.Warn("security: load custom rule files", "err", err)
			} else {
				specs = append(specs, loaded...)
			}
		}
		if len(specs) > 0 {
			celRules, err := celrule.Compile(specs, so.ExcludeNamespaces, so.DisabledRules)
			if err != nil {
				slog.Warn("security: compile custom CEL rules", "err", err)
			} else if err := ss.rules.Register(celRules...); err != nil {
				slog.Error("security: register custom CEL rules", "err", err)
			}
		}
	}
	e.attachPluginSecurity(ss)
	ss.eval = security.NewEvaluator(ss.rules, security.WithNormalizer(posture.Typed))
	ss.policies = newPolicyProviders(ss)
	providers := []security.Provider{ss.rbacProv, ss.pathProv, &imageProvider{ss: ss}}
	for _, p := range ss.policies {
		providers = append(providers, p)
	}
	for _, p := range providers {
		if err := ss.providers.Register(p); err != nil {
			slog.Error("security: register provider", "provider", p.ID(), "err", err)
		}
	}
	// Volatile rules look at ServiceAccounts and NetworkPolicies: keep them
	// informed and re-evaluate when they change. The same loop sweeps the
	// cached findings of deleted objects.
	e.watchKinds(st, watchSpec{
		kinds:    []resource.Kind{resource.ServiceAccounts, resource.NetworkPolicies},
		debounce: depsDebounce,
		onChange: ss.dependenciesChanged,
		every:    pluginFindingsEvery,
		onTick:   ss.tick,
	})
	return ss
}

// --- listers handed to the posture rules ----------------------------------------

func (ss *secState) networkPolicies(namespace string) ([]*networkingv1.NetworkPolicy, error) {
	objs, cst := ss.st.sess.Cache().ListWithStatus(ss.st.kind(resource.NetworkPolicies), namespace)
	switch {
	case cst.Forbidden:
		return nil, fmt.Errorf("list networkpolicies: %w", cache.ErrForbidden)
	case !cst.Synced:
		return nil, errNotSynced
	}
	out := make([]*networkingv1.NetworkPolicy, 0, len(objs))
	for _, o := range objs {
		switch np := o.(type) {
		case *networkingv1.NetworkPolicy:
			out = append(out, np)
		case *unstructured.Unstructured:
			typed := &networkingv1.NetworkPolicy{}
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(np.Object, typed); err == nil {
				out = append(out, typed)
			}
		}
	}
	return out, nil
}

func (ss *secState) serviceAccount(namespace, name string) (*corev1.ServiceAccount, error) {
	c := ss.st.sess.Cache()
	k := ss.st.kind(resource.ServiceAccounts)
	if cst := c.Status(k, namespace); !cst.Synced {
		return nil, errNotSynced
	}
	obj, err := c.Get(k, namespace, name)
	if err != nil {
		return nil, fmt.Errorf("get serviceaccount: %w", err)
	}
	switch sa := obj.(type) {
	case *corev1.ServiceAccount:
		return sa, nil
	case *unstructured.Unstructured:
		typed := &corev1.ServiceAccount{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(sa.Object, typed); err != nil {
			return nil, fmt.Errorf("convert serviceaccount: %w", err)
		}
		return typed, nil
	}
	return nil, fmt.Errorf("unexpected serviceaccount type %T", obj)
}

// --- invalidation ---------------------------------------------------------------

// dependenciesChanged invalidates every cached result and wakes the lists
// up so they re-evaluate (in the background, showing the previous badges
// meanwhile).
func (ss *secState) dependenciesChanged() {
	ss.epoch.Add(1)
	ss.notifyAll()
}

// objectsChanged invalidates the results of a few objects only.
func (ss *secState) objectsChanged(uids []types.UID) {
	c := ss.st.sess.Cache()
	kinds := map[string]resource.Kind{}
	ss.mu.Lock()
	for _, uid := range uids {
		if ent := ss.entries[uid]; ent != nil {
			old := *ent // entries are read without the lock
			old.stale = true
			ss.entries[uid] = &old
			kinds[ent.kind.ID()] = ent.kind
		}
	}
	ss.mu.Unlock()
	for _, k := range kinds {
		c.Notify(k)
	}
}

// notifyAll wakes up the subscribers of every kind showing a SEC column.
func (ss *secState) notifyAll() {
	c := ss.st.sess.Cache()
	ss.mu.Lock()
	kinds := map[string]resource.Kind{}
	for _, ent := range ss.entries {
		kinds[ent.kind.ID()] = ent.kind
	}
	ss.mu.Unlock()
	for _, k := range kinds {
		c.Notify(k)
	}
}

// tick refreshes the findings of plugins, and sweeps once in a while.
func (ss *secState) tick() {
	if m := ss.e.plug.mgr; m != nil {
		if cur, _ := ss.e.current(); cur == ss.st {
			m.RefreshFindings(ss.st.name)
		}
	}
	if now := time.Now(); now.Sub(ss.swept) >= secSweepEvery {
		ss.swept = now
		ss.sweep()
	}
}

// sweep drops the cached findings of objects that left the cache, and of
// kinds whose informer was stopped (nobody looks at them anymore).
func (ss *secState) sweep() {
	c := ss.st.sess.Cache()
	ss.mu.Lock()
	byKind := map[string]resource.Kind{}
	for _, ent := range ss.entries {
		byKind[ent.kind.ID()] = ent.kind
	}
	ss.mu.Unlock()
	for id, k := range byKind {
		present := map[types.UID]bool{}
		running := c.IsRunning(k, "")
		if running {
			objs, _ := c.ListWithStatus(k, "")
			for _, o := range objs {
				if m, err := meta.Accessor(o); err == nil {
					present[m.GetUID()] = true
				}
			}
		}
		var gone []types.UID
		ss.mu.Lock()
		for uid, ent := range ss.entries {
			if ent.kind.ID() == id && !present[uid] {
				delete(ss.entries, uid)
				gone = append(gone, uid)
			}
		}
		ss.mu.Unlock()
		for _, uid := range gone {
			ss.eval.Forget(uid)
		}
	}
}

// --- per-object findings ------------------------------------------------------------

// fresh reports whether ent is up to date for an object at resourceVersion rv.
func (ss *secState) fresh(ent *secEntry, rv string, epoch, gen uint64) bool {
	return ent != nil && !ent.stale && ent.rv == rv && ent.epoch == epoch && ent.gen == gen
}

// compute evaluates the posture rules and the providers on one object.
func (ss *secState) compute(k resource.Kind, obj runtime.Object) (postureFs []security.Finding, sum security.Summary) {
	postureFs = ss.eval.Evaluate(k, obj)
	sum = security.Summarize(postureFs)
	sum.Merge(security.Summarize(ss.providers.Findings(security.TargetOf(k, obj))))
	return postureFs, sum
}

// entry returns the up-to-date cached state of obj, computing it when
// needed. changed is true when the SEC cell of the object changed.
func (ss *secState) entry(k resource.Kind, obj runtime.Object) (ent *secEntry, changed bool) {
	m, err := meta.Accessor(obj)
	if err != nil {
		return nil, false
	}
	uid, rv := m.GetUID(), m.GetResourceVersion()
	epoch, gen := ss.epoch.Load(), ss.rules.Generation()
	ss.mu.Lock()
	cur := ss.entries[uid]
	ss.mu.Unlock()
	if uid != "" && ss.fresh(cur, rv, epoch, gen) {
		return cur, false
	}
	p, sum := ss.compute(k, obj)
	return ss.store(uid, k, rv, epoch, gen, p, sum)
}

// store records a computed result, unless a newer one is already there.
func (ss *secState) store(uid types.UID, k resource.Kind, rv string, epoch, gen uint64, p []security.Finding, sum security.Summary) (*secEntry, bool) {
	ent := &secEntry{kind: k, rv: rv, epoch: epoch, gen: gen, posture: p, summary: sum, cell: badgeCell(sum)}
	if uid == "" {
		return ent, false
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	cur := ss.entries[uid]
	if cur != nil && cur.rv == rv && cur.epoch > epoch {
		return cur, false // computed meanwhile with newer dependencies
	}
	changed := cur == nil || cur.cell != ent.cell || cur.rv != rv
	if cur != nil && !changed {
		ent.ver = cur.ver
	} else {
		ss.nextVer++
		ent.ver = ss.nextVer
	}
	ss.entries[uid] = ent
	if changed {
		ss.touched[k.ID()] = k
	}
	return ent, changed
}

// flushTouched notifies the subscribers of the kinds whose cells changed.
func (ss *secState) flushTouched(force bool) {
	now := time.Now()
	ss.mu.Lock()
	if len(ss.touched) == 0 || (!force && now.Sub(ss.lastNotify) < secNotifyEvery) {
		ss.mu.Unlock()
		return
	}
	kinds := make([]resource.Kind, 0, len(ss.touched))
	for id, k := range ss.touched {
		kinds = append(kinds, k)
		delete(ss.touched, id)
	}
	ss.lastNotify = now
	ss.mu.Unlock()
	c := ss.st.sess.Cache()
	for _, k := range kinds {
		c.Notify(k)
	}
}

// --- RBAC ---------------------------------------------------------------------

// ensureRBAC starts watching the RBAC kinds (once per session) and rebuilds
// the analysis, debounced, whenever they change.
func (ss *secState) ensureRBAC() {
	ss.rbacOnce.Do(func() {
		ss.e.watchKinds(ss.st, watchSpec{
			kinds:     rbacKinds,
			debounce:  ss.e.opts.Security.RBACDebounce,
			immediate: true,
			onChange:  ss.rebuildRBAC,
		})
	})
}

// rebuildRBAC builds a new analyzer from the cached RBAC objects once every
// RBAC informer has synced.
func (ss *secState) rebuildRBAC() {
	c := ss.st.sess.Cache()
	var objs []runtime.Object
	status := rbacStatus{synced: true}
	for _, k := range rbacKinds {
		list, cst := c.ListWithStatus(ss.st.kind(k), "")
		switch {
		case cst.Forbidden:
			status = rbacStatus{forbidden: true, err: fmt.Errorf("list %s: %w", k.ID(), ErrRBACForbidden)}
		case !cst.Synced:
			if !status.forbidden {
				status.synced = false
				if cst.Err != nil {
					status.err = fmt.Errorf("list %s: %w", k.ID(), cst.Err)
				}
			}
		}
		objs = append(objs, list...)
	}
	if !status.synced || status.forbidden {
		ss.setRBACStatus(status)
		return
	}
	snap, err := rbac.SnapshotFromObjects(objs...)
	if err != nil {
		ss.setRBACStatus(rbacStatus{err: fmt.Errorf("RBAC snapshot: %w", err)})
		return
	}
	start := time.Now()
	a := rbac.NewAnalyzer(snap, rbac.Options{})
	ss.rbacProv.Update(a)
	var cachedPods []*corev1.Pod
	if podObjs, ok := c.PeekList(ss.st.kind(resource.Pods), ""); ok {
		cachedPods = typedList[corev1.Pod](podObjs)
	}
	ss.pathProv.Update(a, cachedPods)
	slog.Debug("security: RBAC analysis rebuilt", "context", ss.st.name, "objects", len(objs), "took", time.Since(start))
	ss.setRBACStatus(status)
	ss.dependenciesChanged()
	for _, k := range rbacKinds {
		c.Notify(ss.st.kind(k))
	}
	c.Notify(ss.st.kind(resource.ServiceAccounts))
}

func (ss *secState) setRBACStatus(s rbacStatus) {
	ss.rbacMu.Lock()
	ss.rbacStatus = s
	ss.rbacMu.Unlock()
}

func (ss *secState) rbacState() rbacStatus {
	ss.rbacMu.Lock()
	defer ss.rbacMu.Unlock()
	return ss.rbacStatus
}

// analyzer returns the current RBAC analyzer, or a clear error while it is
// not available.
func (ss *secState) analyzer() (*rbac.Analyzer, error) {
	ss.ensureRBAC()
	if a := ss.rbacProv.Analyzer(); a != nil {
		return a, nil
	}
	s := ss.rbacState()
	switch {
	case s.forbidden:
		return nil, s.err
	case s.err != nil:
		return nil, fmt.Errorf("%w: %w", ErrRBACNotSynced, s.err)
	}
	return nil, ErrRBACNotSynced
}

// --- background watch loops --------------------------------------------------------

// watchSpec describes a background loop reacting to cache changes.
type watchSpec struct {
	kinds    []resource.Kind
	debounce time.Duration
	// immediate runs onChange once right away.
	immediate bool
	onChange  func()
	// every > 0 runs onTick periodically.
	every  time.Duration
	onTick func()
}

// watchKinds subscribes to the kinds (which keeps their informers running)
// and calls onChange at most once per debounce period after changes. The
// loop ends with the engine, or when the session's cache is stopped (its
// subscription channels are closed).
func (e *engine) watchKinds(st *state, w watchSpec) {
	c := st.sess.Cache()
	chans := make([]<-chan struct{}, 0, len(w.kinds))
	unsubs := make([]func(), 0, len(w.kinds))
	for _, k := range w.kinds {
		ch, unsub := c.SubscribeData(st.kind(k), "") // onChange may call Notify
		chans = append(chans, ch)
		unsubs = append(unsubs, unsub)
	}
	release := func() {
		for _, u := range unsubs {
			u()
		}
	}
	e.mu.RLock()
	if e.closed {
		e.mu.RUnlock()
		release()
		return
	}
	e.wg.Add(1)
	e.mu.RUnlock()
	go func() {
		defer e.wg.Done()
		defer release()
		runLoop(e.ctx, chans, w)
	}()
}

// runLoop is the select loop of watchKinds.
func runLoop(ctx context.Context, chans []<-chan struct{}, w watchSpec) {
	timer := time.NewTimer(w.debounce)
	defer timer.Stop()
	armed := w.immediate
	if !armed {
		timer.Stop()
	} else {
		timer.Reset(0)
	}
	var tick <-chan time.Time
	if w.every > 0 && w.onTick != nil {
		t := time.NewTicker(w.every)
		defer t.Stop()
		tick = t.C
	}
	const fixed = 3 // ctx, timer, ticker
	cases := make([]reflect.SelectCase, fixed+len(chans))
	cases[0] = reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ctx.Done())}
	cases[2] = reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(tick)}
	for i, ch := range chans {
		cases[fixed+i] = reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ch)}
	}
	var never <-chan time.Time
	for {
		if armed {
			cases[1] = reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(timer.C)}
		} else {
			cases[1] = reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(never)}
		}
		chosen, _, ok := reflect.Select(cases)
		switch chosen {
		case 0:
			return
		case 1:
			armed = false
			if w.onChange != nil {
				w.onChange()
			}
		case 2:
			w.onTick()
		default:
			if !ok {
				return // cache stopped: the session is closed
			}
			if !armed {
				timer.Reset(w.debounce)
				armed = true
			}
		}
	}
}
