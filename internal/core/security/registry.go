package security

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Registry errors. They are wrapped with the offending ID; test with errors.Is.
var (
	// ErrInvalidRule is returned when a rule is nil or has no ID or no Source.
	ErrInvalidRule = errors.New("invalid rule")
	// ErrDuplicateRule is returned when a rule ID is already registered.
	ErrDuplicateRule = errors.New("duplicate rule ID")
	// ErrInvalidProvider is returned when a provider is nil or has no ID or no Source.
	ErrInvalidProvider = errors.New("invalid findings provider")
	// ErrDuplicateProvider is returned when a provider ID is already registered.
	ErrDuplicateProvider = errors.New("duplicate findings provider ID")
)

// Volatile is optionally implemented by a Rule whose result depends on
// objects other than the one being checked (e.g. "namespace without
// NetworkPolicy" looks at the namespace's policies). The Evaluator never
// caches the findings of a rule whose Volatile method returns true.
type Volatile interface {
	Volatile() bool
}

// IsVolatile reports whether r implements Volatile and returns true.
func IsVolatile(r Rule) bool {
	v, ok := r.(Volatile)
	return ok && v.Volatile()
}

// RuleRegistry holds the posture rules of a session: the built-in ones and
// those contributed by plugins (ARCHITECTURE.md §9.3, contribution "rules").
// Every rule has a stable, unique ID and a contrib.Source. It is safe for
// concurrent use.
type RuleRegistry struct {
	mu     sync.RWMutex
	rules  map[string]Rule
	gen    uint64
	byKind map[string]kindRules // memo of For(k), reset on every change
}

// kindRules is the memoized split of the rules applicable to one kind.
type kindRules struct {
	static   []Rule // cacheable by (UID, resourceVersion)
	volatile []Rule // evaluated every time
}

// NewRuleRegistry returns an empty registry.
func NewRuleRegistry() *RuleRegistry {
	return &RuleRegistry{rules: map[string]Rule{}, byKind: map[string]kindRules{}}
}

// Register adds rules atomically: if any rule is invalid or its ID is
// already taken (in the registry or earlier in the same call), nothing is
// registered and the error wraps ErrInvalidRule or ErrDuplicateRule.
func (r *RuleRegistry) Register(rules ...Rule) error {
	seen := make(map[string]bool, len(rules))
	for i, rule := range rules {
		if err := validateRule(rule); err != nil {
			return fmt.Errorf("register rule #%d: %w", i, err)
		}
		if seen[rule.ID()] {
			return fmt.Errorf("register rule %q: %w", rule.ID(), ErrDuplicateRule)
		}
		seen[rule.ID()] = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, rule := range rules {
		if _, ok := r.rules[rule.ID()]; ok {
			return fmt.Errorf("register rule %q: %w", rule.ID(), ErrDuplicateRule)
		}
	}
	for _, rule := range rules {
		r.rules[rule.ID()] = rule
	}
	r.changedLocked()
	return nil
}

func validateRule(rule Rule) error {
	if rule == nil {
		return fmt.Errorf("nil rule: %w", ErrInvalidRule)
	}
	id := rule.ID()
	if id == "" || strings.ContainsAny(id, " \t\n") {
		return fmt.Errorf("rule ID %q must be non-empty without spaces: %w", id, ErrInvalidRule)
	}
	if rule.Source() == "" {
		return fmt.Errorf("rule %q has no source: %w", id, ErrInvalidRule)
	}
	return nil
}

// Unregister removes the rule with this ID and reports whether it existed.
func (r *RuleRegistry) Unregister(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.rules[id]; !ok {
		return false
	}
	delete(r.rules, id)
	r.changedLocked()
	return true
}

// UnregisterSource removes every rule contributed by src (a plugin being
// unloaded) and returns how many were removed.
func (r *RuleRegistry) UnregisterSource(src contrib.Source) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for id, rule := range r.rules {
		if rule.Source() == src {
			delete(r.rules, id)
			n++
		}
	}
	if n > 0 {
		r.changedLocked()
	}
	return n
}

// Get returns the rule with this ID.
func (r *RuleRegistry) Get(id string) (Rule, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rule, ok := r.rules[id]
	return rule, ok
}

// All returns every registered rule, sorted by ID.
func (r *RuleRegistry) All() []Rule {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Rule, 0, len(r.rules))
	for _, rule := range r.rules {
		out = append(out, rule)
	}
	sortRules(out)
	return out
}

// For returns the rules that apply to kind k, sorted by ID.
func (r *RuleRegistry) For(k resource.Kind) []Rule {
	kr, _ := r.forKind(k)
	out := make([]Rule, 0, len(kr.static)+len(kr.volatile))
	out = append(out, kr.static...)
	out = append(out, kr.volatile...)
	sortRules(out)
	return out
}

// Generation is incremented on every change; the Evaluator uses it to
// invalidate cached findings when rules come and go.
func (r *RuleRegistry) Generation() uint64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.gen
}

// Len returns the number of registered rules.
func (r *RuleRegistry) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.rules)
}

// forKind returns the memoized rules for k (shared slices: read only) and
// the generation they were computed at.
func (r *RuleRegistry) forKind(k resource.Kind) (kindRules, uint64) {
	id := k.ID()
	r.mu.RLock()
	kr, ok := r.byKind[id]
	gen := r.gen
	r.mu.RUnlock()
	if ok {
		return kr, gen
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if kr, ok := r.byKind[id]; ok {
		return kr, r.gen
	}
	for _, rule := range r.rules {
		if !rule.Applies(k) {
			continue
		}
		if IsVolatile(rule) {
			kr.volatile = append(kr.volatile, rule)
		} else {
			kr.static = append(kr.static, rule)
		}
	}
	sortRules(kr.static)
	sortRules(kr.volatile)
	r.byKind[id] = kr
	return kr, r.gen
}

func (r *RuleRegistry) changedLocked() {
	r.gen++
	clear(r.byKind)
}

func sortRules(rules []Rule) {
	slices.SortFunc(rules, func(a, b Rule) int { return strings.Compare(a.ID(), b.ID()) })
}
