package security

import (
	"slices"
	"sync"
	"unique"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Normalizer converts an object once before the rules run, typically from
// *unstructured.Unstructured to its typed form (see posture.Typed). It must
// return obj unchanged when it has nothing to do.
type Normalizer func(k resource.Kind, obj runtime.Object) runtime.Object

// EvaluatorOption configures an Evaluator.
type EvaluatorOption func(*Evaluator)

// WithNormalizer sets the function applied to objects before the rules run.
func WithNormalizer(n Normalizer) EvaluatorOption {
	return func(e *Evaluator) { e.normalize = n }
}

// Evaluator runs the applicable rules of a RuleRegistry on objects, caching
// the results by (UID, resourceVersion): an object that did not change is not
// re-evaluated. Rules implementing Volatile are re-run on every call. The
// cache is invalidated when the registry changes. Safe for concurrent use.
type Evaluator struct {
	rules     *RuleRegistry
	normalize Normalizer

	mu      sync.Mutex
	entries map[types.UID]cacheEntry
}

type cacheEntry struct {
	kind     string
	rv       string
	gen      uint64
	findings []Finding // findings of the static rules, sorted
}

// NewEvaluator returns an evaluator over the rules of reg.
func NewEvaluator(reg *RuleRegistry, opts ...EvaluatorOption) *Evaluator {
	e := &Evaluator{rules: reg, entries: map[types.UID]cacheEntry{}}
	for _, o := range opts {
		o(e)
	}
	return e
}

// Evaluate returns the findings of every rule applicable to k on obj, sorted
// with SortFindings. Findings that leave Target, RuleID or Source empty get
// them filled from the object and the rule. The returned slice belongs to
// the caller. Objects without UID or resourceVersion are never cached.
func (e *Evaluator) Evaluate(k resource.Kind, obj runtime.Object) []Finding {
	if obj == nil || e.rules == nil {
		return nil
	}
	kr, gen := e.rules.forKind(k)
	if len(kr.static) == 0 && len(kr.volatile) == 0 {
		return nil
	}
	kindID := k.ID()
	uid, rv := identity(obj)
	cacheable := uid != "" && rv != ""

	var static []Finding
	hit := false
	if cacheable {
		e.mu.Lock()
		if ent, ok := e.entries[uid]; ok && ent.rv == rv && ent.gen == gen && ent.kind == kindID {
			static, hit = ent.findings, true
		}
		e.mu.Unlock()
	}

	var norm runtime.Object
	normalized := func() runtime.Object {
		if norm == nil {
			norm = obj
			if e.normalize != nil {
				if n := e.normalize(k, obj); n != nil {
					norm = n
				}
			}
		}
		return norm
	}

	if !hit {
		static = runRules(kr.static, k, normalized(), obj)
		SortFindings(static)
		if cacheable {
			e.mu.Lock()
			e.entries[uid] = cacheEntry{kind: kindID, rv: rv, gen: gen, findings: static}
			e.mu.Unlock()
		}
	}

	if len(kr.volatile) == 0 {
		return slices.Clone(static)
	}
	out := make([]Finding, 0, len(static)+2)
	out = append(out, static...)
	out = append(out, runRules(kr.volatile, k, normalized(), obj)...)
	SortFindings(out)
	return out
}

// Forget drops the cached findings of an object (call it on deletion).
func (e *Evaluator) Forget(uid types.UID) {
	e.mu.Lock()
	delete(e.entries, uid)
	e.mu.Unlock()
}

// Reset drops every cached result (context switch, configuration change).
func (e *Evaluator) Reset() {
	e.mu.Lock()
	clear(e.entries)
	e.mu.Unlock()
}

// Len returns the number of objects whose findings are cached.
func (e *Evaluator) Len() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.entries)
}

func runRules(rules []Rule, k resource.Kind, obj, original runtime.Object) []Finding {
	var out []Finding
	for _, r := range rules {
		fs := r.Check(k, obj)
		for i := range fs {
			f := &fs[i]
			if f.RuleID == "" {
				f.RuleID = r.ID()
			}
			if f.Source == "" {
				f.Source = r.Source().String()
			}
			if f.Target.Name == "" {
				f.Target = TargetOf(k, original)
			}
			// Objects of one template have the same findings: one copy of
			// their texts is kept for all.
			f.Detail, f.Fix = intern(f.Detail), intern(f.Fix)
		}
		out = append(out, fs...)
	}
	return out
}

func intern(s string) string {
	if s == "" {
		return s
	}
	return unique.Make(s).Value()
}

// TargetOf builds the Ref of obj, of kind k. It returns a Ref with only the
// kind set when obj has no object metadata.
func TargetOf(k resource.Kind, obj runtime.Object) resource.Ref {
	ref := resource.Ref{Kind: k.ID()}
	m, err := meta.Accessor(obj)
	if err != nil {
		return ref
	}
	ref.Namespace, ref.Name, ref.UID = m.GetNamespace(), m.GetName(), m.GetUID()
	return ref
}

func identity(obj runtime.Object) (types.UID, string) {
	m, err := meta.Accessor(obj)
	if err != nil {
		return "", ""
	}
	return m.GetUID(), m.GetResourceVersion()
}
