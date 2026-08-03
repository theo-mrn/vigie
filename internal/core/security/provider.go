package security

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Provider is an external source of findings (ARCHITECTURE.md §9.3,
// contribution "findingsProviders"): image scanners (Trivy reports),
// PolicyReports (Kyverno, Gatekeeper), Falco alerts, the RBAC analysis or a
// plugin.
//
// Contract:
//   - ID is stable and unique among providers ("rbac", "trivy-operator",
//     "plugin:falco/alerts"); it is also used as Finding.Source when a
//     finding leaves it empty.
//   - Findings must be fast and non-blocking: it serves the provider's own
//     cache (filled asynchronously by the provider) and never waits on the
//     network. It returns nil when it knows nothing about ref.
//   - Findings returns what is relevant to ref. A finding's Target may differ
//     from ref: for instance the RBAC provider returns, for a ServiceAccount,
//     the findings that target the bindings granting it dangerous rights.
//   - The returned slice belongs to the caller.
type Provider interface {
	ID() string
	Source() contrib.Source
	Findings(ref resource.Ref) []Finding
}

// FindingLister is optionally implemented by providers able to enumerate all
// their findings, for the "Security overview" views. namespace "" means
// every namespace (cluster-scoped findings included); otherwise only
// findings whose Target is in that namespace are returned.
type FindingLister interface {
	AllFindings(namespace string) []Finding
}

// ProviderRegistry holds the findings providers of a session. It is safe for
// concurrent use.
type ProviderRegistry struct {
	mu        sync.RWMutex
	providers map[string]Provider
}

// NewProviderRegistry returns an empty registry.
func NewProviderRegistry() *ProviderRegistry {
	return &ProviderRegistry{providers: map[string]Provider{}}
}

// Register adds a provider. The error wraps ErrInvalidProvider or
// ErrDuplicateProvider.
func (r *ProviderRegistry) Register(p Provider) error {
	if p == nil {
		return fmt.Errorf("register provider: nil: %w", ErrInvalidProvider)
	}
	id := p.ID()
	if id == "" || strings.ContainsAny(id, " \t\n") {
		return fmt.Errorf("register provider %q: ID must be non-empty without spaces: %w", id, ErrInvalidProvider)
	}
	if p.Source() == "" {
		return fmt.Errorf("register provider %q: no source: %w", id, ErrInvalidProvider)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.providers[id]; ok {
		return fmt.Errorf("register provider %q: %w", id, ErrDuplicateProvider)
	}
	r.providers[id] = p
	return nil
}

// Unregister removes the provider with this ID and reports whether it existed.
func (r *ProviderRegistry) Unregister(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.providers[id]; !ok {
		return false
	}
	delete(r.providers, id)
	return true
}

// UnregisterSource removes every provider contributed by src and returns
// how many were removed.
func (r *ProviderRegistry) UnregisterSource(src contrib.Source) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for id, p := range r.providers {
		if p.Source() == src {
			delete(r.providers, id)
			n++
		}
	}
	return n
}

// Get returns the provider with this ID.
func (r *ProviderRegistry) Get(id string) (Provider, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[id]
	return p, ok
}

// All returns every provider, sorted by ID.
func (r *ProviderRegistry) All() []Provider {
	r.mu.RLock()
	out := make([]Provider, 0, len(r.providers))
	for _, p := range r.providers {
		out = append(out, p)
	}
	r.mu.RUnlock()
	slices.SortFunc(out, func(a, b Provider) int { return strings.Compare(a.ID(), b.ID()) })
	return out
}

// Findings aggregates the findings of every provider for ref, with an empty
// Source replaced by the provider ID, sorted with SortFindings.
func (r *ProviderRegistry) Findings(ref resource.Ref) []Finding {
	var out []Finding
	for _, p := range r.All() {
		out = appendFrom(out, p.ID(), p.Findings(ref))
	}
	SortFindings(out)
	return out
}

// AllFindings aggregates AllFindings of every provider implementing
// FindingLister, sorted with SortFindings.
func (r *ProviderRegistry) AllFindings(namespace string) []Finding {
	var out []Finding
	for _, p := range r.All() {
		if l, ok := p.(FindingLister); ok {
			out = appendFrom(out, p.ID(), l.AllFindings(namespace))
		}
	}
	SortFindings(out)
	return out
}

func appendFrom(out []Finding, providerID string, fs []Finding) []Finding {
	for _, f := range fs {
		if f.Source == "" {
			f.Source = providerID
		}
		out = append(out, f)
	}
	return out
}
