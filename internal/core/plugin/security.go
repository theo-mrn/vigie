package plugin

import (
	"context"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/plugin/host"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// Plugin rules and findings providers never block the SEC evaluator: they
// answer from caches filled by background calls (security/check batches,
// security/findings refreshes) and tell the engine when results arrive
// (Backend.FindingsChanged), which re-evaluates the badges.
const (
	// findingsDelay coalesces FindingsChanged calls.
	findingsDelay = 300 * time.Millisecond
	// providerTTL is how long provider findings are served before a refresh.
	providerTTL = 30 * time.Second
	// checkRetry is the delay before re-checking objects whose check failed.
	checkRetry = 30 * time.Second
)

// ruleAdapter is a plugin rule bound to one context.
type ruleAdapter struct {
	m       *Manager
	context string
	plugin  string
	def     manifest.Rule
	sev     security.Severity
}

func (r *ruleAdapter) ID() string { return r.def.ID }
func (r *ruleAdapter) Title() string {
	return protocol.SanitizeLine(r.def.Title, protocol.MaxCellRunes)
}
func (r *ruleAdapter) Severity() security.Severity  { return r.sev }
func (r *ruleAdapter) Source() contrib.Source       { return source(r.plugin) }
func (r *ruleAdapter) Applies(k resource.Kind) bool { return appliesTo(r.def.Kinds, k.ID()) }

// Volatile implements security.Volatile: results come from a cache that
// changes without the object changing, so the evaluator never memoizes.
func (r *ruleAdapter) Volatile() bool { return true }

// Check implements security.Rule from the cache; objects not checked for
// their resourceVersion are queued (previous findings are kept meanwhile).
func (r *ruleAdapter) Check(k resource.Kind, obj runtime.Object) []security.Finding {
	return r.m.checks.lookup(r, k, obj)
}

type checkKey struct {
	context, rule string
	uid           types.UID
}

type checkEntry struct {
	rv       string
	findings []security.Finding
	computed bool
	retry    time.Time
	queued   string
	used     time.Time
}

type checkBatchKey struct {
	context, plugin, rule, kind string
}

type checkCache struct {
	m       *Manager
	mu      sync.Mutex
	entries map[checkKey]*checkEntry
	queue   map[checkBatchKey]map[types.UID]runtime.Object
	running map[checkBatchKey]bool
	rules   map[checkBatchKey]*ruleAdapter
	kinds   map[checkBatchKey]resource.Kind
	changed *coalescer
}

func newCheckCache(m *Manager) *checkCache {
	return &checkCache{
		m: m, entries: map[checkKey]*checkEntry{},
		queue: map[checkBatchKey]map[types.UID]runtime.Object{}, running: map[checkBatchKey]bool{},
		rules:   map[checkBatchKey]*ruleAdapter{},
		kinds:   map[checkBatchKey]resource.Kind{},
		changed: newFindingsCoalescer(m),
	}
}

func newFindingsCoalescer(m *Manager) *coalescer {
	return newCoalescer(m, findingsDelay, func(ctxName string) {
		if b := m.currentBackend(); b != nil {
			b.FindingsChanged(ctxName)
		}
	})
}

func (c *checkCache) lookup(r *ruleAdapter, k resource.Kind, obj runtime.Object) []security.Finding {
	m, err := meta.Accessor(obj)
	if err != nil || m.GetUID() == "" {
		return nil
	}
	uid, rv, now := m.GetUID(), m.GetResourceVersion(), time.Now()
	key := checkKey{context: r.context, rule: r.def.ID, uid: uid}
	c.mu.Lock()
	e := c.entries[key]
	if e == nil {
		e = &checkEntry{}
		c.entries[key] = e
	}
	e.used = now
	out := clone(e.findings)
	need := (!e.computed || e.rv != rv) && e.queued != rv && now.After(e.retry)
	start := false
	bk := checkBatchKey{context: r.context, plugin: r.plugin, rule: r.def.ID, kind: k.ID()}
	if need {
		e.queued = rv
		q := c.queue[bk]
		if q == nil {
			q = map[types.UID]runtime.Object{}
			c.queue[bk] = q
		}
		q[uid] = obj
		c.rules[bk] = r
		c.kinds[bk] = k
		if !c.running[bk] {
			c.running[bk] = true
			start = true
		}
	}
	c.mu.Unlock()
	if start && !c.m.goBackground(func(ctx context.Context) { c.work(ctx, bk) }) {
		c.mu.Lock()
		delete(c.running, bk)
		c.mu.Unlock()
	}
	return out
}

func clone(fs []security.Finding) []security.Finding {
	if len(fs) == 0 {
		return nil
	}
	return append([]security.Finding(nil), fs...)
}

func (c *checkCache) work(ctx context.Context, bk checkBatchKey) {
	// Let the evaluator queue a whole list before the first call.
	select {
	case <-time.After(20 * time.Millisecond):
	case <-ctx.Done():
	}
	limit := protocol.DefaultMaxBatchObjects
	if s := c.m.Shared(); s != nil && s.Limits().MaxBatchObjects > 0 {
		limit = s.Limits().MaxBatchObjects
	}
	for {
		c.mu.Lock()
		q := c.queue[bk]
		r := c.rules[bk]
		k := c.kinds[bk]
		if len(q) == 0 || ctx.Err() != nil {
			delete(c.queue, bk)
			delete(c.running, bk)
			delete(c.rules, bk)
			delete(c.kinds, bk)
			c.mu.Unlock()
			return
		}
		batch := make(map[types.UID]runtime.Object, min(len(q), limit))
		for uid, o := range q {
			batch[uid] = o
			delete(q, uid)
			if len(batch) == limit {
				break
			}
		}
		c.mu.Unlock()
		c.check(ctx, bk, k, r, batch)
	}
}

func (c *checkCache) check(ctx context.Context, bk checkBatchKey, kind resource.Kind, r *ruleAdapter, batch map[types.UID]runtime.Object) {
	var res protocol.FindingsResult
	byName := map[string]types.UID{}
	err := func() error {
		in, err := c.m.instance(bk.plugin)
		if err != nil {
			return err
		}
		perms := in.Permissions()
		objs := make([]protocol.Object, 0, len(batch))
		for uid, o := range batch {
			wo, err := host.WireObject(kind, o, perms, r.def.Fields)
			if err != nil {
				continue
			}
			byName[wo.Namespace+"/"+wo.Name] = uid
			objs = append(objs, wo)
		}
		return in.Call(ctx, protocol.MethodSecurityCheck, bk.rule, protocol.SecurityCheckParams{
			Rule: bk.rule, Context: bk.context, Objects: objs,
		}, &res)
	}()
	found := map[types.UID][]security.Finding{}
	if err == nil {
		for _, f := range res.Findings {
			uid := types.UID(f.Target.UID)
			if _, ok := batch[uid]; !ok || f.Target.Kind != bk.kind {
				// Findings must target an object of the batch.
				if u, ok := byName[f.Target.Namespace+"/"+f.Target.Name]; ok && f.Target.Kind == bk.kind {
					uid = u
				} else {
					continue
				}
			}
			sf := toFinding(bk.plugin, bk.rule, r.sev, f)
			sf.Target.UID = uid
			found[uid] = append(found[uid], sf)
		}
	} else if ctx.Err() == nil {
		c.m.log.Debug("plugin rule failed", "plugin", bk.plugin, "rule", bk.rule, "err", err)
	}
	now := time.Now()
	c.mu.Lock()
	for uid, o := range batch {
		e := c.entries[checkKey{context: bk.context, rule: bk.rule, uid: uid}]
		if e == nil {
			continue
		}
		rv := resourceVersion(o)
		if e.queued == rv {
			e.queued = ""
		}
		if err != nil {
			e.retry = now.Add(checkRetry)
			continue
		}
		e.rv, e.computed, e.findings = rv, true, found[uid]
	}
	if len(c.entries) > 8192 {
		for k, e := range c.entries {
			if now.Sub(e.used) > cellIdle && e.queued == "" {
				delete(c.entries, k)
			}
		}
	}
	c.mu.Unlock()
	if err == nil {
		c.changed.add(bk.context)
	}
}

func (c *checkCache) dropPlugin(plugin string) {
	rules := map[string]bool{}
	if mf := c.m.manifestOf(plugin); mf != nil {
		for _, r := range mf.Contributes.Rules {
			rules[r.ID] = true
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for bk := range c.queue {
		if bk.plugin == plugin {
			delete(c.queue, bk)
			delete(c.kinds, bk)
			delete(c.rules, bk)
			rules[bk.rule] = true
		}
	}
	for k := range c.entries {
		if rules[k.rule] {
			delete(c.entries, k)
		}
	}
}

// providerAdapter is a plugin findings provider bound to one context.
type providerAdapter struct {
	m       *Manager
	context string
	plugin  string
	def     manifest.FindingsProvider
}

func (p *providerAdapter) ID() string             { return p.def.ID }
func (p *providerAdapter) Source() contrib.Source { return source(p.plugin) }

// Findings implements security.Provider from the cache.
func (p *providerAdapter) Findings(ref resource.Ref) []security.Finding {
	var out []security.Finding
	for _, f := range p.m.providers.get(p) {
		if f.Target.Kind == ref.Kind && f.Target.Namespace == ref.Namespace && f.Target.Name == ref.Name {
			out = append(out, f)
		}
	}
	return out
}

// AllFindings implements security.FindingLister.
func (p *providerAdapter) AllFindings(namespace string) []security.Finding {
	var out []security.Finding
	for _, f := range p.m.providers.get(p) {
		if namespace == "" || f.Target.Namespace == namespace {
			out = append(out, f)
		}
	}
	return out
}

type providerKey struct{ context, plugin, provider string }

type providerEntry struct {
	findings []security.Finding
	fetched  time.Time
	failed   time.Time
	inflight bool
}

type providerCache struct {
	m       *Manager
	mu      sync.Mutex
	entries map[providerKey]*providerEntry
	changed *coalescer
}

func newProviderCache(m *Manager) *providerCache {
	return &providerCache{m: m, entries: map[providerKey]*providerEntry{}, changed: newFindingsCoalescer(m)}
}

// get returns the cached findings of a provider, refreshing them in the
// background when stale.
func (c *providerCache) get(p *providerAdapter) []security.Finding {
	key := providerKey{context: p.context, plugin: p.plugin, provider: p.def.ID}
	now := time.Now()
	c.mu.Lock()
	e := c.entries[key]
	if e == nil {
		e = &providerEntry{}
		c.entries[key] = e
	}
	out := e.findings
	refresh := !e.inflight && now.Sub(e.fetched) > providerTTL && now.Sub(e.failed) > checkRetry
	if refresh {
		e.inflight = true
	}
	c.mu.Unlock()
	if refresh && !c.m.goBackground(func(ctx context.Context) { c.refresh(ctx, key) }) {
		c.mu.Lock()
		e.inflight = false
		c.mu.Unlock()
	}
	return out
}

func (c *providerCache) refresh(ctx context.Context, key providerKey) {
	var res protocol.FindingsResult
	err := c.m.Call(ctx, key.plugin, protocol.MethodSecurityFindings, key.provider, protocol.SecurityFindingsParams{
		Provider: key.provider, Context: key.context,
	}, &res)
	var fs []security.Finding
	if err == nil {
		for _, f := range res.Findings {
			if !protocol.ValidKindID(f.Target.Kind) || f.Target.Name == "" {
				continue
			}
			fs = append(fs, toFinding(key.plugin, key.provider, security.SeverityInfo, f))
		}
	}
	c.mu.Lock()
	e := c.entries[key]
	if e != nil {
		e.inflight = false
		if err != nil {
			e.failed = time.Now()
		} else {
			e.findings, e.fetched = fs, time.Now()
		}
	}
	c.mu.Unlock()
	if err != nil {
		c.m.log.Debug("plugin findings provider failed", "plugin", key.plugin, "provider", key.provider, "err", err)
		return
	}
	c.changed.add(key.context)
}

func (c *providerCache) dropPlugin(plugin string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.entries {
		if k.plugin == plugin {
			delete(c.entries, k)
		}
	}
}
