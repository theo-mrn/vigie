package engine

import (
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/core/security/policy"
)

// IDs of the policy findings providers (§7.6).
const (
	policyReportProviderID = "policyreport"
	gatekeeperProviderID   = "gatekeeper"
)

// policyRecheckEvery is how often the session's kinds are re-scanned for
// new report kinds (a ConstraintTemplate creates one constraint kind).
const policyRecheckEvery = 30 * time.Second

// policyProvider exposes the reports of an external policy engine as
// findings: wg-policy PolicyReports/ClusterPolicyReports (Kyverno…) or
// Gatekeeper constraint violations. When the session serves its kinds, it
// watches them (informers on demand, kept running) and re-indexes the
// cached reports, debounced, after every change; a changed index bumps the
// security epoch so the SEC column and the overview are re-evaluated.
// Findings and AllFindings serve the last index only (never the network).
type policyProvider struct {
	ss    *secState
	id    string
	match func(resource.Kind) bool
	parse policy.Parser
	cache *policy.Cache

	index  atomic.Pointer[policy.Index]
	synced atomic.Bool
	// checked is when the kinds were last scanned (unix nanoseconds).
	checked atomic.Int64

	mu      sync.Mutex
	watched []resource.Kind
}

var (
	_ security.Provider      = (*policyProvider)(nil)
	_ security.FindingLister = (*policyProvider)(nil)
)

func newPolicyProviders(ss *secState) []*policyProvider {
	mk := func(id string, match func(resource.Kind) bool, parse policy.Parser) *policyProvider {
		p := &policyProvider{ss: ss, id: id, match: match, parse: parse}
		p.cache = policy.NewCache(parse, ss.resolveKind)
		p.synced.Store(true)
		return p
	}
	return []*policyProvider{
		mk(policyReportProviderID, policy.IsReportKind, policy.ReportFindings),
		mk(gatekeeperProviderID, policy.IsConstraintKind, policy.ConstraintFindings),
	}
}

// ID implements security.Provider.
func (p *policyProvider) ID() string { return p.id }

// Source implements security.Provider.
func (p *policyProvider) Source() contrib.Source { return contrib.Builtin }

// Findings implements security.Provider.
func (p *policyProvider) Findings(ref resource.Ref) []security.Finding {
	return p.index.Load().For(ref)
}

// AllFindings implements security.FindingLister.
func (p *policyProvider) AllFindings(namespace string) []security.Finding {
	return p.index.Load().All(namespace)
}

// ensure starts watching the report kinds served by the session that are
// not watched yet. It scans the kinds at most every policyRecheckEvery and
// reports whether any report kind is watched.
func (p *policyProvider) ensure() bool {
	now := p.ss.e.now().UnixNano()
	last := p.checked.Load()
	if last != 0 && time.Duration(now-last) < policyRecheckEvery {
		return p.watching()
	}
	if !p.checked.CompareAndSwap(last, now) {
		return p.watching()
	}
	var fresh []resource.Kind
	p.mu.Lock()
	for _, k := range p.ss.st.sess.Registry().All() {
		if !p.match(k) || p.isWatchedLocked(k) {
			continue
		}
		p.watched = append(p.watched, k)
		fresh = append(fresh, k)
	}
	watching := len(p.watched) > 0
	p.mu.Unlock()
	if len(fresh) > 0 {
		p.synced.Store(false)
		p.ss.e.watchKinds(p.ss.st, watchSpec{
			kinds: fresh, debounce: depsDebounce, immediate: true, onChange: p.reindex,
		})
	}
	return watching
}

func (p *policyProvider) watching() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.watched) > 0
}

func (p *policyProvider) isWatchedLocked(k resource.Kind) bool {
	for _, w := range p.watched {
		if w.ID() == k.ID() {
			return true
		}
	}
	return false
}

// reindex rebuilds the index from the cached reports of every watched kind.
func (p *policyProvider) reindex() {
	p.mu.Lock()
	kinds := append([]resource.Kind(nil), p.watched...)
	p.mu.Unlock()
	c := p.ss.st.sess.Cache()
	var objs []runtime.Object
	synced := true
	for _, k := range kinds {
		list, cst := c.ListWithStatus(k, "")
		switch {
		case cst.Forbidden:
			slog.Debug("security: policy reports forbidden", "provider", p.id, "kind", k.ID(), "context", p.ss.st.name)
		case !cst.Synced:
			synced = false
		}
		objs = append(objs, list...)
	}
	prev := p.index.Load()
	x := p.cache.Index(objs)
	p.synced.Store(synced)
	if x != prev {
		p.index.Store(x)
		slog.Debug("security: policy findings indexed", "provider", p.id, "findings", x.Len(), "context", p.ss.st.name)
		p.ss.dependenciesChanged()
	}
}

// ensurePolicies starts the policy providers' watches when needed and
// reports whether their findings are complete (informers synced).
func (ss *secState) ensurePolicies() (synced bool) {
	synced = true
	for _, p := range ss.policies {
		if p.ensure() && !p.synced.Load() {
			synced = false
		}
	}
	return synced
}

// resolveKind maps the apiVersion and kind of a report target to the
// session's kind ID (discovered kinds, CRDs included), memoized.
func (ss *secState) resolveKind(apiVersion, kind string) (string, bool, bool) {
	key := apiVersion + "\x00" + kind
	if v, ok := ss.kindMemo.Load(key); ok {
		r := v.(resolvedKind)
		return r.id, r.namespaced, true
	}
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return "", false, false
	}
	for _, k := range ss.st.sess.Registry().All() {
		if k.GVK.Kind == kind && k.GVK.Group == gv.Group {
			ss.kindMemo.Store(key, resolvedKind{id: k.ID(), namespaced: k.Namespaced})
			return k.ID(), k.Namespaced, true
		}
	}
	return "", false, false
}

type resolvedKind struct {
	id         string
	namespaced bool
}
