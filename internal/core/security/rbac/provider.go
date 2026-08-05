package rbac

import (
	"sync/atomic"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

// ProviderID is the ID of the RBAC findings provider.
const ProviderID = "rbac"

// Provider exposes the dangerous-permission findings of the current
// Analyzer as a security.Provider, so the UI shows them on bindings, roles
// and ServiceAccounts. The engine swaps the Analyzer with Update whenever
// RBAC objects change. Safe for concurrent use.
type Provider struct {
	current atomic.Pointer[Analyzer]
}

var (
	_ security.Provider      = (*Provider)(nil)
	_ security.FindingLister = (*Provider)(nil)
)

// NewProvider returns a provider serving a (nil means empty).
func NewProvider(a *Analyzer) *Provider {
	p := &Provider{}
	p.Update(a)
	return p
}

// Update replaces the analyzer served.
func (p *Provider) Update(a *Analyzer) { p.current.Store(a) }

// Analyzer returns the analyzer currently served (nil when none).
func (p *Provider) Analyzer() *Analyzer { return p.current.Load() }

// ID implements security.Provider.
func (p *Provider) ID() string { return ProviderID }

// Source implements security.Provider.
func (p *Provider) Source() contrib.Source { return contrib.Builtin }

// Findings implements security.Provider (see Analyzer.FindingsForRef).
func (p *Provider) Findings(ref resource.Ref) []security.Finding {
	a := p.current.Load()
	if a == nil {
		return nil
	}
	return a.FindingsForRef(ref)
}

// AllFindings implements security.FindingLister.
func (p *Provider) AllFindings(namespace string) []security.Finding {
	a := p.current.Load()
	if a == nil {
		return nil
	}
	return a.AllFindings(namespace)
}
