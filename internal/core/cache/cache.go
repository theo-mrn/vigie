// Package cache serves Kubernetes objects from local informers started on
// demand (ARCHITECTURE.md §5.3).
//
// One informer runs per (kind, scope), each with its own stop channel so it
// can be shut down individually after an idle TTL. The scope is cluster-wide
// when RBAC allows it, with an automatic fallback to per-namespace informers
// on 403. Every object goes through Transform before being stored (no
// managedFields, no last-applied annotation, no Secret values). Changes are
// broadcast on 1-slot channels with non-blocking sends, which coalesces bursts.
package cache

import (
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	toolscache "k8s.io/client-go/tools/cache"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Defaults of Options.
const (
	DefaultIdleTTL        = 5 * time.Minute
	DefaultForbiddenRetry = 2 * time.Minute
)

// ErrForbidden is returned (wrapped) when RBAC denies listing a kind in a scope.
var ErrForbidden = errors.New("forbidden")

// ErrStopped is returned once the cache has been stopped.
var ErrStopped = errors.New("cache stopped")

// DefaultHot lists the kinds whose informers are never stopped while the
// session lives: pods and events (§5.3) and namespaces (palette, header).
func DefaultHot() []string {
	return []string{resource.Pods.ID(), resource.Events.ID(), resource.Namespaces.ID()}
}

// Options configures a Cache. Zero values mean defaults.
type Options struct {
	// IdleTTL stops an informer nobody listed or subscribed to for this long.
	IdleTTL time.Duration
	// Hot are kind IDs whose informers are never stopped (nil = DefaultHot()).
	Hot []string
	// Now is the clock (tests); nil = time.Now.
	Now func() time.Time
	// SweepInterval is how often idle informers are looked for; 0 = derived
	// from IdleTTL, < 0 disables the background sweeper (call Sweep yourself).
	SweepInterval time.Duration
	// ForbiddenRetry is how long a 403 is remembered before retrying.
	ForbiddenRetry time.Duration
}

// Status is the state of the informer serving a (kind, namespace).
type Status struct {
	// Synced is true once the initial list is in the cache.
	Synced bool
	// Forbidden is true when RBAC denies listing in this scope.
	Forbidden bool
	// Err is the last non-RBAC error while the cache is not synced.
	Err error
}

// Cache is a set of on-demand informers for one cluster session. It is safe
// for concurrent use.
type Cache struct {
	kube kubernetes.Interface
	dyn  dynamic.Interface
	opts Options
	hot  map[string]bool

	mu               sync.Mutex
	entries          map[scopeKey]*entry
	clusterForbidden map[string]time.Time // kind ID → when a cluster-wide 403 was seen
	stopped          bool

	subMu   sync.RWMutex
	subs    map[string]map[uint64]*subscriber // kind ID → subscribers
	nextSub uint64

	shared sharer

	rev atomic.Uint64 // bumped by every change of the cached objects

	done chan struct{}
	wg   sync.WaitGroup
}

type scopeKey struct {
	kind string
	ns   string // "" = cluster-wide
}

type subscriber struct {
	ch   chan struct{}
	ns   string
	data bool // not woken up by Notify
}

type entry struct {
	key      scopeKey
	kind     resource.Kind
	informer toolscache.SharedIndexInformer
	stop     chan struct{}
	stopOnce sync.Once
	lastUsed atomic.Int64 // unix nanoseconds

	forbidden   atomic.Bool
	forbiddenAt atomic.Int64

	errMu sync.Mutex
	err   error
}

func (e *entry) close() { e.stopOnce.Do(func() { close(e.stop) }) }

func (e *entry) setErr(err error) {
	e.errMu.Lock()
	e.err = err
	e.errMu.Unlock()
}

func (e *entry) getErr() error {
	e.errMu.Lock()
	defer e.errMu.Unlock()
	return e.err
}

// New returns a cache for the given clients. kube serves the builtin kinds
// with typed objects (*corev1.Pod…); dyn serves CRDs and any kind the typed
// factory does not know, as *unstructured.Unstructured. Either may be nil.
func New(kube kubernetes.Interface, dyn dynamic.Interface, opts Options) *Cache {
	if opts.IdleTTL <= 0 {
		opts.IdleTTL = DefaultIdleTTL
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.ForbiddenRetry <= 0 {
		opts.ForbiddenRetry = DefaultForbiddenRetry
	}
	if opts.Hot == nil {
		opts.Hot = DefaultHot()
	}
	if opts.SweepInterval == 0 {
		opts.SweepInterval = min(max(opts.IdleTTL/5, time.Second), time.Minute)
	}
	c := &Cache{
		kube: kube, dyn: dyn, opts: opts, hot: map[string]bool{},
		entries:          map[scopeKey]*entry{},
		clusterForbidden: map[string]time.Time{},
		subs:             map[string]map[uint64]*subscriber{},
		done:             make(chan struct{}),
	}
	for _, id := range opts.Hot {
		c.hot[id] = true
	}
	if opts.SweepInterval > 0 {
		c.wg.Add(1)
		go c.sweeper(opts.SweepInterval)
	}
	return c
}

// List returns the cached objects of a kind in a namespace ("" = all, ignored
// for cluster-scoped kinds), starting the informer on first use. Before the
// initial sync it returns what has been received so far. Objects are shared
// with the cache and must not be modified.
func (c *Cache) List(k resource.Kind, ns string) ([]runtime.Object, error) {
	objs, st := c.ListWithStatus(k, ns)
	if st.Forbidden {
		return nil, fmt.Errorf("list %s: %w", k.ID(), ErrForbidden)
	}
	return objs, st.Err
}

// ListWithStatus is List plus the status of the serving informer.
func (c *Cache) ListWithStatus(k resource.Kind, ns string) ([]runtime.Object, Status) {
	e, st := c.acquire(k, ns)
	if e == nil {
		return nil, st
	}
	var items []any
	idx := e.informer.GetIndexer()
	if !k.Namespaced || ns == "" || e.key.ns != "" {
		items = idx.List()
	} else {
		var err error
		items, err = idx.ByIndex(toolscache.NamespaceIndex, ns)
		if err != nil {
			st.Err = fmt.Errorf("namespace index: %w", err)
			return nil, st
		}
	}
	out := make([]runtime.Object, 0, len(items))
	for _, it := range items {
		if o, ok := it.(runtime.Object); ok {
			out = append(out, o)
		}
	}
	return out, st
}

// Get returns one cached object, starting the informer on first use.
// A missing object gives a NotFound API error.
func (c *Cache) Get(k resource.Kind, ns, name string) (runtime.Object, error) {
	e, st := c.acquire(k, ns)
	if e == nil {
		if st.Forbidden {
			return nil, fmt.Errorf("get %s %s/%s: %w", k.ID(), ns, name, ErrForbidden)
		}
		return nil, fmt.Errorf("get %s %s/%s: %w", k.ID(), ns, name, st.Err)
	}
	key := name
	if k.Namespaced {
		key = ns + "/" + name
	}
	it, ok, err := e.informer.GetIndexer().GetByKey(key)
	if err != nil {
		return nil, fmt.Errorf("get %s %s: %w", k.ID(), key, err)
	}
	if !ok {
		return nil, apierrors.NewNotFound(k.GVR.GroupResource(), name)
	}
	o, ok := it.(runtime.Object)
	if !ok {
		return nil, fmt.Errorf("get %s %s: unexpected cached type %T", k.ID(), key, it)
	}
	return o, nil
}

// Status returns the state of the informer serving (kind, ns), starting it
// on first use.
func (c *Cache) Status(k resource.Kind, ns string) Status {
	_, st := c.acquire(k, ns)
	return st
}

// HasSynced reports whether the informer serving (kind, ns) has synced.
func (c *Cache) HasSynced(k resource.Kind, ns string) bool { return c.Status(k, ns).Synced }

// Forbidden reports whether RBAC denies listing the kind in this scope.
func (c *Cache) Forbidden(k resource.Kind, ns string) bool { return c.Status(k, ns).Forbidden }

// Watch is Subscribe for every namespace (ARCHITECTURE.md §5.3 Store.Watch).
func (c *Cache) Watch(k resource.Kind) (<-chan struct{}, func()) { return c.Subscribe(k, "") }

// Subscribe returns a 1-slot channel notified (non-blocking, coalesced) when
// objects of the kind change in ns ("" = any namespace), when the informer
// syncs, or when its scope or RBAC status changes. It starts the informer and
// keeps it alive until the returned function is called. Subscriptions survive
// informer restarts; the channel is closed on unsubscribe or Stop.
func (c *Cache) Subscribe(k resource.Kind, ns string) (<-chan struct{}, func()) {
	return c.subscribe(k, ns, false)
}

// SubscribeData is Subscribe without the calls of Notify: for what computes
// something from the objects, and may itself call Notify with the result.
func (c *Cache) SubscribeData(k resource.Kind, ns string) (<-chan struct{}, func()) {
	return c.subscribe(k, ns, true)
}

func (c *Cache) subscribe(k resource.Kind, ns string, data bool) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	c.subMu.Lock()
	c.mu.Lock()
	stopped := c.stopped
	c.mu.Unlock()
	if stopped {
		c.subMu.Unlock()
		close(ch)
		return ch, func() {}
	}
	c.nextSub++
	id := c.nextSub
	m := c.subs[k.ID()]
	if m == nil {
		m = map[uint64]*subscriber{}
		c.subs[k.ID()] = m
	}
	m[id] = &subscriber{ch: ch, ns: ns, data: data}
	c.subMu.Unlock()

	c.acquire(k, ns)

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			c.subMu.Lock()
			defer c.subMu.Unlock()
			if m := c.subs[k.ID()]; m != nil {
				if s, ok := m[id]; ok {
					delete(m, id)
					close(s.ch)
				}
				if len(m) == 0 {
					delete(c.subs, k.ID())
				}
			}
		})
	}
}

// Notify wakes up the subscribers of the kind although its objects did not
// change (for example when its renderer did), see SubscribeData.
func (c *Cache) Notify(k resource.Kind) { c.wake(k.ID(), "", false) }

// ResetForbidden forgets every remembered 403 so the next use retries
// (call it after a permission change or a namespace switch).
func (c *Cache) ResetForbidden() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.clusterForbidden)
	for key, e := range c.entries {
		if e.forbidden.Load() {
			e.close()
			delete(c.entries, key)
		}
	}
}

// Running returns the number of running informers (tests, diagnostics).
func (c *Cache) Running() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, e := range c.entries {
		select {
		case <-e.stop:
		default:
			n++
		}
	}
	return n
}

// Count returns the number of cached objects of a kind in a namespace (""
// = all) when a synced informer already serves it. It never starts an
// informer: ok is false when none runs, so a count costs no API call.
func (c *Cache) Count(k resource.Kind, ns string) (n int, ok bool) {
	if !k.Namespaced {
		ns = ""
	}
	c.mu.Lock()
	var e *entry
	for _, scope := range []string{"", ns} {
		if x, found := c.entries[scopeKey{k.ID(), scope}]; found && !x.forbidden.Load() {
			select {
			case <-x.stop:
			default:
				e = x
			}
		}
		if e != nil || ns == "" {
			break
		}
	}
	c.mu.Unlock()
	if e == nil || !e.informer.HasSynced() {
		return 0, false
	}
	idx := e.informer.GetIndexer()
	if !k.Namespaced || ns == "" || e.key.ns != "" {
		return len(idx.ListKeys()), true
	}
	keys, err := idx.IndexKeys(toolscache.NamespaceIndex, ns)
	if err != nil {
		return 0, false
	}
	return len(keys), true
}

// PeekList returns the cached objects of a kind in a namespace ("" = all)
// when a synced, non-forbidden informer already serves it. It never starts
// an informer: ok is false when none runs, so peeking costs no API call.
func (c *Cache) PeekList(k resource.Kind, ns string) ([]runtime.Object, bool) {
	if !k.Namespaced {
		ns = ""
	}
	c.mu.Lock()
	var e *entry
	for _, scope := range []string{"", ns} {
		if x, found := c.entries[scopeKey{k.ID(), scope}]; found && !x.forbidden.Load() {
			select {
			case <-x.stop:
			default:
				e = x
			}
		}
		if e != nil || ns == "" {
			break
		}
	}
	c.mu.Unlock()
	if e == nil || !e.informer.HasSynced() {
		return nil, false
	}
	idx := e.informer.GetIndexer()
	var items []any
	if !k.Namespaced || ns == "" || e.key.ns != "" {
		items = idx.List()
	} else {
		var err error
		items, err = idx.ByIndex(toolscache.NamespaceIndex, ns)
		if err != nil {
			return nil, false
		}
	}
	out := make([]runtime.Object, 0, len(items))
	for _, it := range items {
		if obj, ok := it.(runtime.Object); ok {
			out = append(out, obj)
		}
	}
	return out, true
}

// CachedKinds returns the distinct kinds currently served by running, synced,
// non-forbidden informers, sorted by kind ID. It never starts an informer.
func (c *Cache) CachedKinds() []resource.Kind {
	c.mu.Lock()
	seen := make(map[string]resource.Kind, len(c.entries))
	for _, e := range c.entries {
		if e.forbidden.Load() {
			continue
		}
		select {
		case <-e.stop:
			continue
		default:
		}
		if !e.informer.HasSynced() {
			continue
		}
		seen[e.kind.ID()] = e.kind
	}
	c.mu.Unlock()
	out := make([]resource.Kind, 0, len(seen))
	for _, k := range seen {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID() < out[j].ID() })
	return out
}

// IsRunning reports whether an informer for (kind, scope) is running; scope
// is "" for the cluster-wide informer.
func (c *Cache) IsRunning(k resource.Kind, scope string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[scopeKey{k.ID(), scope}]
	if !ok {
		return false
	}
	select {
	case <-e.stop:
		return false
	default:
		return true
	}
}

// Sweep stops the informers that are idle: not hot, no subscriber, and not
// used for IdleTTL. It runs periodically in the background.
func (c *Cache) Sweep() {
	now := c.opts.Now()
	// Lock order everywhere: subMu, then mu.
	c.subMu.RLock()
	defer c.subMu.RUnlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, e := range c.entries {
		if c.hot[key.kind] && !e.forbidden.Load() {
			continue
		}
		if c.inUseLocked(e) {
			continue
		}
		if now.Sub(time.Unix(0, e.lastUsed.Load())) < c.opts.IdleTTL {
			continue
		}
		slog.Debug("cache: stopping idle informer", "kind", key.kind, "namespace", key.ns)
		e.close()
		delete(c.entries, key)
		c.rev.Add(1)
	}
}

// Stop stops every informer, closes every subscription and waits for the
// background goroutines. The cache cannot be used afterwards.
func (c *Cache) Stop() {
	c.subMu.Lock()
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		c.subMu.Unlock()
		return
	}
	c.stopped = true
	close(c.done)
	for key, e := range c.entries {
		e.close()
		delete(c.entries, key)
	}
	c.mu.Unlock()
	for kind, m := range c.subs {
		for _, s := range m {
			close(s.ch)
		}
		delete(c.subs, kind)
	}
	c.subMu.Unlock()
	c.wg.Wait()
}

func (c *Cache) sweeper(every time.Duration) {
	defer c.wg.Done()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
			c.Sweep()
		}
	}
}

// inUseLocked reports whether a subscriber depends on the entry. Callers hold subMu.
func (c *Cache) inUseLocked(e *entry) bool {
	for _, s := range c.subs[e.key.kind] {
		if e.key.ns == "" || s.ns == "" || s.ns == e.key.ns {
			return true
		}
	}
	return false
}

// acquire returns the entry serving (k, ns), starting it if needed, and
// marks it used. It returns a nil entry when the scope is forbidden or the
// informer cannot be created.
func (c *Cache) acquire(k resource.Kind, ns string) (*entry, Status) {
	now := c.opts.Now()
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return nil, Status{Err: ErrStopped}
	}
	id := k.ID()
	if !k.Namespaced {
		ns = ""
	}
	scope := ""
	if k.Namespaced {
		if at, ok := c.clusterForbidden[id]; ok {
			if now.Sub(at) < c.opts.ForbiddenRetry {
				if ns == "" {
					c.mu.Unlock()
					return nil, Status{Forbidden: true}
				}
				scope = ns
			} else {
				delete(c.clusterForbidden, id)
				if e, ok := c.entries[scopeKey{id, ""}]; ok {
					e.close()
					delete(c.entries, scopeKey{id, ""})
				}
			}
		}
	}
	key := scopeKey{id, scope}
	e, ok := c.entries[key]
	if ok && e.forbidden.Load() && now.Sub(time.Unix(0, e.forbiddenAt.Load())) >= c.opts.ForbiddenRetry {
		e.close()
		delete(c.entries, key)
		ok = false
	}
	if !ok {
		var err error
		e, err = c.startLocked(k, key, now)
		if err != nil {
			c.mu.Unlock()
			return nil, Status{Err: err}
		}
	}
	e.lastUsed.Store(now.UnixNano())
	c.mu.Unlock()

	if e.forbidden.Load() {
		return e, Status{Forbidden: true}
	}
	st := Status{Synced: e.informer.HasSynced()}
	if !st.Synced {
		st.Err = e.getErr()
	}
	return e, st
}

// startLocked creates and runs the informer for key. Callers hold c.mu.
func (c *Cache) startLocked(k resource.Kind, key scopeKey, now time.Time) (*entry, error) {
	inf, err := c.newInformer(k, key.ns)
	if err != nil {
		return nil, err
	}
	e := &entry{key: key, kind: k, informer: inf, stop: make(chan struct{})}
	e.lastUsed.Store(now.UnixNano())
	if err := inf.SetTransform(c.shared.transform); err != nil {
		return nil, fmt.Errorf("set transform for %s: %w", k.ID(), err)
	}
	if err := inf.SetWatchErrorHandler(func(_ *toolscache.Reflector, err error) { c.onWatchError(e, err) }); err != nil {
		return nil, fmt.Errorf("set watch error handler for %s: %w", k.ID(), err)
	}
	notify := func(obj any) { c.notify(key.kind, namespaceOf(obj)) }
	if _, err := inf.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc:    notify,
		UpdateFunc: func(_, obj any) { notify(obj) },
		DeleteFunc: notify,
	}); err != nil {
		return nil, fmt.Errorf("add event handler for %s: %w", k.ID(), err)
	}
	c.entries[key] = e
	slog.Debug("cache: starting informer", "kind", key.kind, "namespace", key.ns)
	c.wg.Add(2)
	go func() {
		defer c.wg.Done()
		inf.Run(e.stop)
	}()
	go func() {
		defer c.wg.Done()
		if toolscache.WaitForCacheSync(e.stop, inf.HasSynced) {
			e.setErr(nil)
			c.notify(key.kind, key.ns)
		}
	}()
	return e, nil
}

func (c *Cache) newInformer(k resource.Kind, ns string) (toolscache.SharedIndexInformer, error) {
	if c.kube != nil && !k.CRD {
		f := informers.NewSharedInformerFactoryWithOptions(c.kube, 0, informers.WithNamespace(ns))
		if gi, err := f.ForResource(k.GVR); err == nil {
			return gi.Informer(), nil
		}
	}
	if c.dyn == nil {
		return nil, fmt.Errorf("no client can watch %s", k.ID())
	}
	indexers := toolscache.Indexers{toolscache.NamespaceIndex: toolscache.MetaNamespaceIndexFunc}
	return dynamicinformer.NewFilteredDynamicInformer(c.dyn, k.GVR, ns, 0, indexers, nil).Informer(), nil
}

func (c *Cache) onWatchError(e *entry, err error) {
	if apierrors.IsForbidden(err) {
		now := c.opts.Now()
		e.forbiddenAt.Store(now.UnixNano())
		first := !e.forbidden.Swap(true)
		if e.key.ns == "" && e.kind.Namespaced {
			c.mu.Lock()
			c.clusterForbidden[e.key.kind] = now
			c.mu.Unlock()
		}
		// Stop retrying: the scope is remembered as forbidden and retried
		// after ForbiddenRetry (or ResetForbidden).
		e.close()
		if first {
			slog.Debug("cache: forbidden", "kind", e.key.kind, "namespace", e.key.ns)
			c.notify(e.key.kind, "")
		}
		return
	}
	select {
	case <-e.stop:
		return // shutting down
	default:
	}
	prev := e.getErr()
	e.setErr(err)
	if prev == nil || prev.Error() != err.Error() {
		slog.Debug("cache: watch error", "kind", e.key.kind, "namespace", e.key.ns, "err", err)
		c.notify(e.key.kind, e.key.ns)
	}
}

func (c *Cache) notify(kind, ns string) {
	c.rev.Add(1)
	c.wake(kind, ns, true)
}

// Revision changes whenever a cached object is added, updated or deleted
// (an informer starting or stopping included): equal revisions mean the
// same objects.
func (c *Cache) Revision() uint64 { return c.rev.Load() }

func (c *Cache) wake(kind, ns string, data bool) {
	c.subMu.RLock()
	defer c.subMu.RUnlock()
	for _, s := range c.subs[kind] {
		if s.ns != "" && ns != "" && s.ns != ns || s.data && !data {
			continue
		}
		select {
		case s.ch <- struct{}{}:
		default: // a notification is already pending: coalesced
		}
	}
}

func namespaceOf(obj any) string {
	if d, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
		ns, _, err := toolscache.SplitMetaNamespaceKey(d.Key)
		if err != nil {
			return ""
		}
		return ns
	}
	m, err := meta.Accessor(obj)
	if err != nil {
		return ""
	}
	return m.GetNamespace()
}
