// Package policy turns the reports of external policy engines into security
// findings (ARCHITECTURE.md §7.6): wg-policy PolicyReports and
// ClusterPolicyReports (wgpolicyk8s.io, written by Kyverno, Trivy, Falco
// adapters…) and the audit violations of Gatekeeper constraints
// (constraints.gatekeeper.sh). It only parses objects handed over by the
// caller (unstructured, from the informer cache); it never talks to the
// API server.
package policy

import (
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

// API groups read by this package.
const (
	// ReportGroup serves PolicyReport and ClusterPolicyReport (v1alpha2, v1beta1).
	ReportGroup = "wgpolicyk8s.io"
	// ConstraintsGroup serves one kind per Gatekeeper ConstraintTemplate.
	ConstraintsGroup = "constraints.gatekeeper.sh"
)

// Values of security.Finding.Source set by this package.
const (
	SourceKyverno      = "kyverno"
	SourceGatekeeper   = "gatekeeper"
	SourcePolicyReport = "policy-report"
)

// IsReportKind reports whether k is PolicyReport or ClusterPolicyReport.
func IsReportKind(k resource.Kind) bool {
	return k.GVR.Group == ReportGroup && (k.GVR.Resource == "policyreports" || k.GVR.Resource == "clusterpolicyreports")
}

// IsConstraintKind reports whether k is a Gatekeeper constraint kind.
func IsConstraintKind(k resource.Kind) bool { return k.GVR.Group == ConstraintsGroup }

// KindResolver maps the apiVersion and kind of a report target to a kind ID
// ("v1", "Pod" → "pods") and tells whether that kind is namespaced. ok is
// false when unknown: DefaultKinds then guesses.
type KindResolver func(apiVersion, kind string) (id string, namespaced, ok bool)

// DefaultKinds resolves builtin kinds, and guesses the lower-case plural
// ("Widget" in "acme.io/v1" → "widgets.acme.io", namespaced) for others.
func DefaultKinds(apiVersion, kind string) (string, bool, bool) {
	gv, _ := schema.ParseGroupVersion(apiVersion)
	for _, k := range resource.Builtins() {
		if k.GVK.Kind == kind && k.GVK.Group == gv.Group {
			return k.ID(), k.Namespaced, true
		}
	}
	id := strings.ToLower(resource.Pluralize(kind))
	if gv.Group != "" {
		id += "." + gv.Group
	}
	return id, true, false
}

func resolve(kinds KindResolver, apiVersion, kind string) (string, bool) {
	if kinds != nil {
		if id, ns, ok := kinds(apiVersion, kind); ok {
			return id, ns
		}
	}
	id, ns, _ := DefaultKinds(apiVersion, kind)
	return id, ns
}

// target builds the reference of a report target; defaultNS fills the
// namespace of namespaced targets that omit it.
func target(kinds KindResolver, m map[string]any, defaultNS string) (resource.Ref, bool) {
	kind, name := str(m["kind"]), str(m["name"])
	if kind == "" || name == "" {
		return resource.Ref{}, false
	}
	id, namespaced := resolve(kinds, str(m["apiVersion"]), kind)
	ref := resource.Ref{Kind: id, Name: name, Namespace: str(m["namespace"]), UID: types.UID(str(m["uid"]))}
	if !namespaced {
		ref.Namespace = ""
	} else if ref.Namespace == "" {
		ref.Namespace = defaultNS
	}
	return ref, true
}

// ReportFindings returns one finding per failed result (result fail, warn or
// error) and target of a PolicyReport or ClusterPolicyReport:
//   - Source is "kyverno" for Kyverno results, else the result's source, else
//     "policy-report";
//   - Severity comes from the result's severity, else fail → medium,
//     warn and error → low;
//   - Target is each of the result's resources, else the report's scope,
//     else the report itself;
//   - RuleID is "policy/rule" ("policy" when the rule is empty).
func ReportFindings(u *unstructured.Unstructured, kinds KindResolver) []security.Finding {
	results, _, _ := unstructured.NestedSlice(u.Object, "results")
	if len(results) == 0 {
		return nil
	}
	reportNS := u.GetNamespace()
	scope, hasScope := u.Object["scope"].(map[string]any)
	self := resource.Ref{Kind: reportKindID(u), Namespace: reportNS, Name: u.GetName(), UID: u.GetUID()}
	var out []security.Finding
	for _, r := range results {
		rm, ok := r.(map[string]any)
		if !ok {
			continue
		}
		outcome := strings.ToLower(str(rm["result"]))
		if outcome != "fail" && outcome != "warn" && outcome != "error" {
			continue
		}
		f := security.Finding{
			RuleID:   ruleID(str(rm["policy"]), str(rm["rule"])),
			Severity: reportSeverity(str(rm["severity"]), outcome),
			Source:   reportSource(str(rm["source"]), u),
		}
		f.Title = reportTitle(rm, outcome)
		f.Detail = reportDetail(rm, outcome)
		f.Fix = reportFix(rm, f.Source)
		var targets []resource.Ref
		if res, ok := rm["resources"].([]any); ok {
			for _, x := range res {
				if xm, ok := x.(map[string]any); ok {
					if ref, ok := target(kinds, xm, reportNS); ok {
						targets = append(targets, ref)
					}
				}
			}
		}
		if len(targets) == 0 && hasScope {
			if ref, ok := target(kinds, scope, reportNS); ok {
				targets = append(targets, ref)
			}
		}
		if len(targets) == 0 && self.Name != "" {
			targets = append(targets, self)
		}
		for _, t := range targets {
			f.Target = t
			out = append(out, f)
		}
	}
	return out
}

func reportKindID(u *unstructured.Unstructured) string {
	if u.GetKind() == "ClusterPolicyReport" {
		return "clusterpolicyreports." + ReportGroup
	}
	return "policyreports." + ReportGroup
}

func ruleID(policy, rule string) string {
	switch {
	case policy == "":
		return rule
	case rule == "":
		return policy
	}
	return policy + "/" + rule
}

func reportSeverity(sev, outcome string) security.Severity {
	switch strings.ToLower(sev) {
	case "critical":
		return security.SeverityCritical
	case "high":
		return security.SeverityHigh
	case "medium":
		return security.SeverityMedium
	case "low":
		return security.SeverityLow
	case "info":
		return security.SeverityInfo
	}
	if outcome == "fail" {
		return security.SeverityMedium
	}
	return security.SeverityLow
}

// managedByLabel tells which tool wrote a report.
const managedByLabel = "app.kubernetes.io/managed-by"

func reportSource(src string, u *unstructured.Unstructured) string {
	if src == "" {
		src = u.GetLabels()[managedByLabel]
	}
	switch {
	case strings.EqualFold(src, SourceKyverno):
		return SourceKyverno
	case src != "":
		return strings.ToLower(src)
	}
	return SourcePolicyReport
}

func reportTitle(rm map[string]any, outcome string) string {
	policy, rule := str(rm["policy"]), str(rm["rule"])
	what := policy
	if rule != "" && rule != policy {
		what += " (" + rule + ")"
	}
	switch outcome {
	case "warn":
		return "Policy warning: " + what
	case "error":
		return "Policy evaluation error: " + what
	}
	return "Policy violation: " + what
}

func reportDetail(rm map[string]any, outcome string) string {
	var b strings.Builder
	if msg := strings.TrimSpace(str(rm["message"])); msg != "" {
		b.WriteString(msg)
	} else {
		fmt.Fprintf(&b, "The object does not satisfy policy %s.", ruleID(str(rm["policy"]), str(rm["rule"])))
	}
	fmt.Fprintf(&b, " (result: %s", outcome)
	if c := str(rm["category"]); c != "" {
		fmt.Fprintf(&b, ", category: %s", c)
	}
	b.WriteString(")")
	return b.String()
}

func reportFix(rm map[string]any, source string) string {
	policy := str(rm["policy"])
	if policy == "" {
		return ""
	}
	if source == SourceKyverno {
		return fmt.Sprintf("Change the object to satisfy the Kyverno policy %q (kubectl get clusterpolicy,policy -A | grep %s), "+
			"or add a PolicyException if the exception is intended.", policy, policy)
	}
	return fmt.Sprintf("Change the object to satisfy policy %q, or ask its owner for an exception.", policy)
}

// ConstraintFindings returns one finding per audit violation of a
// Gatekeeper constraint (status.violations[]): Source "gatekeeper", RuleID
// "<ConstraintKind>/<name>", the violation's enforcementAction in the
// detail; deny and scoped → medium, warn and dryrun → low.
func ConstraintFindings(u *unstructured.Unstructured, kinds KindResolver) []security.Finding {
	violations, _, _ := unstructured.NestedSlice(u.Object, "status", "violations")
	if len(violations) == 0 {
		return nil
	}
	specAction, _, _ := unstructured.NestedString(u.Object, "spec", "enforcementAction")
	id := u.GetKind() + "/" + u.GetName()
	var out []security.Finding
	for _, v := range violations {
		vm, ok := v.(map[string]any)
		if !ok {
			continue
		}
		apiVersion := str(vm["version"])
		if g := str(vm["group"]); g != "" {
			apiVersion = g + "/" + apiVersion
		}
		ref, ok := target(kinds, map[string]any{
			"apiVersion": apiVersion, "kind": vm["kind"], "name": vm["name"], "namespace": vm["namespace"],
		}, "")
		if !ok {
			continue
		}
		action := str(vm["enforcementAction"])
		if action == "" {
			action = specAction
		}
		if action == "" {
			action = "deny"
		}
		msg := strings.TrimSpace(str(vm["message"]))
		if msg == "" {
			msg = "The object violates the constraint."
		}
		out = append(out, security.Finding{
			RuleID: id, Severity: constraintSeverity(action), Target: ref, Source: SourceGatekeeper,
			Title:  "Gatekeeper constraint violated: " + id,
			Detail: fmt.Sprintf("%s (enforcementAction: %s)", msg, action),
			Fix: fmt.Sprintf("Change the object to satisfy the constraint (kubectl get %s %s -o yaml), "+
				"or exclude it in the constraint's spec.match.", strings.ToLower(u.GetKind()), u.GetName()),
		})
	}
	return out
}

func constraintSeverity(action string) security.Severity {
	switch strings.ToLower(action) {
	case "deny", "scoped":
		return security.SeverityMedium
	}
	return security.SeverityLow
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// --- index -------------------------------------------------------------------------

// targetKey identifies a target without its UID (report targets often omit it).
type targetKey struct{ kind, namespace, name string }

func keyOf(r resource.Ref) targetKey { return targetKey{r.Kind, r.Namespace, r.Name} }

// Index is an immutable set of findings, by target.
type Index struct {
	byTarget map[targetKey][]security.Finding
	all      []security.Finding
}

// For returns the findings targeting ref (a copy).
func (x *Index) For(ref resource.Ref) []security.Finding {
	if x == nil {
		return nil
	}
	return slices.Clone(x.byTarget[keyOf(ref)])
}

// All returns every finding of a namespace ("" = all, cluster-scoped
// targets included), a copy.
func (x *Index) All(namespace string) []security.Finding {
	if x == nil {
		return nil
	}
	if namespace == "" {
		return slices.Clone(x.all)
	}
	var out []security.Finding
	for _, f := range x.all {
		if f.Target.Namespace == namespace {
			out = append(out, f)
		}
	}
	return out
}

// Len is the number of findings.
func (x *Index) Len() int {
	if x == nil {
		return 0
	}
	return len(x.all)
}

// Parser extracts the findings of one report object.
type Parser func(u *unstructured.Unstructured, kinds KindResolver) []security.Finding

// Cache builds indexes from report objects, re-parsing only the objects
// whose resourceVersion changed. It is safe for concurrent use.
type Cache struct {
	parse Parser
	kinds KindResolver

	mu      sync.Mutex
	sig     uint64
	index   *Index
	entries map[types.UID]cacheEntry
}

type cacheEntry struct {
	rv       string
	findings []security.Finding
}

// NewCache returns a cache parsing objects with parse and resolving target
// kinds with kinds (nil = DefaultKinds).
func NewCache(parse Parser, kinds KindResolver) *Cache {
	return &Cache{parse: parse, kinds: kinds, entries: map[types.UID]cacheEntry{}}
}

// Index returns the index of objs; the same pointer as the previous call
// when no object changed, so callers can detect changes by identity.
func (c *Cache) Index(objs []runtime.Object) *Index {
	c.mu.Lock()
	defer c.mu.Unlock()
	h := fnv.New64a()
	for _, o := range objs {
		if m, err := meta.Accessor(o); err == nil {
			_, _ = h.Write([]byte(m.GetUID()))
			_, _ = h.Write([]byte{0})
			_, _ = h.Write([]byte(m.GetResourceVersion()))
			_, _ = h.Write([]byte{0})
		}
	}
	sig := h.Sum64() ^ uint64(len(objs))
	if c.index != nil && sig == c.sig {
		return c.index
	}
	x := &Index{byTarget: map[targetKey][]security.Finding{}}
	keep := make(map[types.UID]cacheEntry, len(objs))
	seen := map[string]bool{}
	for _, o := range objs {
		u, ok := o.(*unstructured.Unstructured)
		if !ok {
			continue
		}
		uid, rv := u.GetUID(), u.GetResourceVersion()
		e, hit := c.entries[uid]
		if !hit || e.rv != rv || uid == "" {
			e = cacheEntry{rv: rv, findings: c.parse(u, c.kinds)}
		}
		if uid != "" {
			keep[uid] = e
		}
		for _, f := range e.findings {
			dedup := f.RuleID + "\x00" + f.Target.String() + "\x00" + f.Detail
			if seen[dedup] {
				continue
			}
			seen[dedup] = true
			x.all = append(x.all, f)
			k := keyOf(f.Target)
			x.byTarget[k] = append(x.byTarget[k], f)
		}
	}
	security.SortFindings(x.all)
	for k := range x.byTarget {
		security.SortFindings(x.byTarget[k])
	}
	c.entries, c.sig, c.index = keep, sig, x
	return x
}
