package security

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// fakeRule counts its evaluations.
type fakeRule struct {
	id       string
	src      contrib.Source
	kinds    []string
	volatile bool
	calls    atomic.Int64
	out      func(obj runtime.Object) []Finding
}

func (r *fakeRule) ID() string             { return r.id }
func (r *fakeRule) Title() string          { return "title " + r.id }
func (r *fakeRule) Severity() Severity     { return SeverityMedium }
func (r *fakeRule) Source() contrib.Source { return r.src }
func (r *fakeRule) Volatile() bool         { return r.volatile }
func (r *fakeRule) Applies(k resource.Kind) bool {
	for _, id := range r.kinds {
		if id == k.ID() {
			return true
		}
	}
	return false
}

func (r *fakeRule) Check(_ resource.Kind, obj runtime.Object) []Finding {
	r.calls.Add(1)
	if r.out != nil {
		return r.out(obj)
	}
	return []Finding{{Severity: SeverityMedium, Title: r.id}}
}

func newFake(id string, kinds ...string) *fakeRule {
	return &fakeRule{id: id, src: contrib.Builtin, kinds: kinds}
}

func pod(name, uid, rv string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: types.UID(uid), ResourceVersion: rv}}
}

func TestRuleRegistry(t *testing.T) {
	r := NewRuleRegistry()
	a, b := newFake("B-1", "pods"), newFake("A-1", "pods", "deployments.apps")
	if err := r.Register(a, b); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if got := r.All(); len(got) != 2 || got[0].ID() != "A-1" {
		t.Fatalf("All not sorted: %v", got)
	}
	if got := r.For(resource.Deployments); len(got) != 1 || got[0].ID() != "A-1" {
		t.Fatalf("For(deployments) = %v", got)
	}
	gen := r.Generation()

	tests := []struct {
		name  string
		rules []Rule
		want  error
	}{
		{"duplicate existing", []Rule{newFake("A-1")}, ErrDuplicateRule},
		{"duplicate in call", []Rule{newFake("C-1"), newFake("C-1")}, ErrDuplicateRule},
		{"nil", []Rule{nil}, ErrInvalidRule},
		{"empty id", []Rule{newFake("")}, ErrInvalidRule},
		{"space in id", []Rule{newFake("A 1")}, ErrInvalidRule},
		{"no source", []Rule{&fakeRule{id: "D-1"}}, ErrInvalidRule},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := r.Register(tt.rules...)
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}
	if r.Len() != 2 || r.Generation() != gen {
		t.Fatalf("failed registrations must not change the registry")
	}
	if _, ok := r.Get("C-1"); ok {
		t.Fatal("atomicity: C-1 must not be registered")
	}

	p := &fakeRule{id: "P-1", src: contrib.Plugin("acme"), kinds: []string{"pods"}}
	p2 := &fakeRule{id: "P-2", src: contrib.Plugin("acme"), kinds: []string{"pods"}}
	if err := r.Register(p, p2); err != nil {
		t.Fatal(err)
	}
	if got := len(r.For(resource.Pods)); got != 4 {
		t.Fatalf("For(pods) = %d rules, want 4", got)
	}
	if n := r.UnregisterSource(contrib.Plugin("acme")); n != 2 {
		t.Fatalf("UnregisterSource = %d", n)
	}
	if !r.Unregister("B-1") || r.Unregister("B-1") {
		t.Fatal("Unregister must report existence")
	}
	if got := r.For(resource.Pods); len(got) != 1 {
		t.Fatalf("For after unregister = %v", got)
	}
}

func TestRuleRegistryConcurrent(t *testing.T) {
	r := NewRuleRegistry()
	e := NewEvaluator(r)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := range 50 {
				id := fmt.Sprintf("R-%d-%d", i, j)
				_ = r.Register(newFake(id, "pods"))
				r.Unregister(id)
			}
		}()
		go func() {
			defer wg.Done()
			for j := range 50 {
				_ = e.Evaluate(resource.Pods, pod("p", fmt.Sprint(j), "1"))
				_ = r.For(resource.Pods)
			}
		}()
	}
	wg.Wait()
}

func TestEvaluatorCaching(t *testing.T) {
	r := NewRuleRegistry()
	static := newFake("S-1", "pods")
	vol := newFake("V-1", "pods")
	vol.volatile = true
	if err := r.Register(static, vol); err != nil {
		t.Fatal(err)
	}
	normalized := 0
	e := NewEvaluator(r, WithNormalizer(func(_ resource.Kind, obj runtime.Object) runtime.Object {
		normalized++
		return obj
	}))

	p := pod("api", "uid-1", "10")
	fs := e.Evaluate(resource.Pods, p)
	if len(fs) != 2 {
		t.Fatalf("findings = %d, want 2", len(fs))
	}
	for _, f := range fs {
		if f.Target != (resource.Ref{Kind: "pods", Namespace: "ns", Name: "api", UID: "uid-1"}) {
			t.Errorf("target not filled: %+v", f.Target)
		}
		if f.Source != "builtin" || f.RuleID == "" {
			t.Errorf("source/rule not filled: %+v", f)
		}
	}
	fs[0].Title = "mutated" // the caller owns the slice

	e.Evaluate(resource.Pods, p)
	if static.calls.Load() != 1 || vol.calls.Load() != 2 {
		t.Fatalf("calls static=%d volatile=%d, want 1 and 2", static.calls.Load(), vol.calls.Load())
	}
	if got := e.Evaluate(resource.Pods, p); got[0].Title == "mutated" || got[1].Title == "mutated" {
		t.Fatal("cache aliased with a returned slice")
	}

	e.Evaluate(resource.Pods, pod("api", "uid-1", "11")) // new resourceVersion
	if static.calls.Load() != 2 {
		t.Fatalf("resourceVersion change must re-evaluate")
	}
	e.Evaluate(resource.Pods, pod("tmp", "", "")) // no identity: never cached
	e.Evaluate(resource.Pods, pod("tmp", "", ""))
	if static.calls.Load() != 4 {
		t.Fatalf("objects without UID must not be cached (calls=%d)", static.calls.Load())
	}
	if e.Len() != 1 {
		t.Fatalf("Len = %d", e.Len())
	}

	if err := r.Register(newFake("S-2", "pods")); err != nil {
		t.Fatal(err)
	}
	if got := e.Evaluate(resource.Pods, pod("api", "uid-1", "11")); len(got) != 3 {
		t.Fatalf("registry change must invalidate the cache: %d findings", len(got))
	}
	e.Forget("uid-1")
	if e.Len() != 0 {
		t.Fatal("Forget")
	}
	e.Evaluate(resource.Pods, p)
	e.Reset()
	if e.Len() != 0 {
		t.Fatal("Reset")
	}
	if normalized == 0 {
		t.Fatal("normalizer never called")
	}
	if got := e.Evaluate(resource.Services, p); got != nil {
		t.Fatalf("no rule applies to services: %v", got)
	}
}

type fakeProvider struct {
	id  string
	src contrib.Source
	fs  []Finding
}

func (p *fakeProvider) ID() string                      { return p.id }
func (p *fakeProvider) Source() contrib.Source          { return p.src }
func (p *fakeProvider) Findings(resource.Ref) []Finding { return append([]Finding(nil), p.fs...) }

type listingProvider struct{ fakeProvider }

func (p *listingProvider) AllFindings(string) []Finding { return p.fs }

func TestProviderRegistry(t *testing.T) {
	r := NewProviderRegistry()
	trivy := &fakeProvider{id: "trivy", src: contrib.Builtin, fs: []Finding{{RuleID: "CVE-1", Severity: SeverityHigh}}}
	pol := &listingProvider{fakeProvider{id: "kyverno", src: contrib.Plugin("kyv"), fs: []Finding{
		{RuleID: "K-1", Severity: SeverityCritical, Source: "kyverno-policy"},
	}}}
	if err := r.Register(trivy); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(pol); err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]Provider{
		"nil":       nil,
		"empty id":  &fakeProvider{src: contrib.Builtin},
		"no source": &fakeProvider{id: "x"},
	} {
		if err := r.Register(p); !errors.Is(err, ErrInvalidProvider) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if err := r.Register(&fakeProvider{id: "trivy", src: contrib.Builtin}); !errors.Is(err, ErrDuplicateProvider) {
		t.Fatalf("duplicate: %v", err)
	}
	fs := r.Findings(resource.Ref{Kind: "pods", Name: "x"})
	if len(fs) != 2 || fs[0].RuleID != "K-1" || fs[1].Source != "trivy" || fs[0].Source != "kyverno-policy" {
		t.Fatalf("Findings = %+v", fs)
	}
	if all := r.AllFindings(""); len(all) != 1 || all[0].RuleID != "K-1" {
		t.Fatalf("AllFindings = %+v", all)
	}
	if got := r.All(); len(got) != 2 || got[0].ID() != "kyverno" {
		t.Fatalf("All = %v", got)
	}
	if _, ok := r.Get("trivy"); !ok {
		t.Fatal("Get")
	}
	if r.UnregisterSource(contrib.Plugin("kyv")) != 1 || !r.Unregister("trivy") || r.Unregister("trivy") {
		t.Fatal("unregister")
	}
}

func TestSummaryAndSort(t *testing.T) {
	fs := []Finding{
		{RuleID: "B", Severity: SeverityLow, Target: resource.Ref{Kind: "pods", Name: "b"}},
		{RuleID: "A", Severity: SeverityCritical, Target: resource.Ref{Kind: "pods", Name: "z"}},
		{RuleID: "A", Severity: SeverityCritical, Target: resource.Ref{Kind: "pods", Name: "a"}},
		{RuleID: "C", Severity: SeverityInfo},
		{RuleID: "A", Severity: SeverityHigh},
	}
	SortFindings(fs)
	order := ""
	for _, f := range fs {
		order += f.RuleID + f.Target.Name + ","
	}
	if order != "Aa,Az,A,Bb,C," {
		t.Fatalf("order = %s", order)
	}
	s := Summarize(fs)
	if s.Total != 5 || s.Count(SeverityCritical) != 2 || s.AtLeast(SeverityHigh) != 3 || s.Count(Severity(42)) != 0 {
		t.Fatalf("summary = %+v", s)
	}
	if h, ok := s.Highest(); !ok || h != SeverityCritical {
		t.Fatalf("Highest = %v %v", h, ok)
	}
	if h, ok := HighestSeverity(fs[3:]); !ok || h != SeverityLow {
		t.Fatalf("HighestSeverity = %v", h)
	}
	if _, ok := HighestSeverity(nil); ok {
		t.Fatal("HighestSeverity(nil)")
	}
	if b := s.Badge(); b.String() != "2C 1H 1L" || b.Highest != SeverityCritical || b.Empty() {
		t.Fatalf("Badge = %q", b.String())
	}
	if b := s.BadgeAtLeast(SeverityInfo); b.String() != "2C 1H 1L 1I" {
		t.Fatalf("BadgeAtLeast = %q", b.String())
	}
	if b := (Summary{}).Badge(); !b.Empty() || b.String() != "" {
		t.Fatal("empty badge")
	}
	if got := FilterMinSeverity(fs, SeverityHigh); len(got) != 3 {
		t.Fatalf("FilterMinSeverity = %d", len(got))
	}
	var m Summary
	m.Merge(s)
	m.Add(Severity(-3))
	if m.Total != 6 || m.Count(SeverityInfo) != 2 {
		t.Fatalf("Merge/Add = %+v", m)
	}
	for _, sev := range Severities() {
		if ParseSeverity(sev.String()) != sev || len(sev.Letter()) != 1 {
			t.Errorf("severity %v round trip", sev)
		}
	}
}
