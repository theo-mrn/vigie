// Package diff compares Kubernetes objects or namespaces across two
// kubeconfig contexts, reporting structured drift, security finding deltas,
// and a Secret-free unified YAML diff.
package diff

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

// Request selects what to compare across two contexts.
type Request struct {
	LeftContext  string
	RightContext string
	// KindID is one of Kinds, or "namespaces" to compare the objects of
	// those kinds in Namespace.
	KindID    string
	Namespace string
	Name      string
}

// Kinds are the kinds compared between contexts. Secrets are left out on
// purpose: comparing their values would mean reading them.
var Kinds = []resource.Kind{
	resource.Deployments, resource.StatefulSets, resource.DaemonSets,
	resource.ConfigMaps, resource.Services, resource.Ingresses,
}

// Supported reports whether objects of a kind can be compared.
func Supported(kindID string) bool {
	return slices.ContainsFunc(Kinds, func(k resource.Kind) bool { return k.ID() == kindID })
}

// Ignored reports objects every cluster generates for itself: they differ
// between two contexts by construction.
func Ignored(kindID, name string) bool {
	return kindID == resource.ConfigMaps.ID() && (name == "kube-root-ca.crt" || name == "openshift-service-ca.crt")
}

// ItemChange captures one structured difference between Left and Right.
type ItemChange struct {
	Category string
	Field    string
	Left     string
	Right    string
}

// FindingDelta reports a security finding present on only one side.
type FindingDelta struct {
	Side    string // "-" (only in Left) or "+" (only in Right)
	Finding security.Finding
}

// NamespaceEntry summarizes one resource in a namespace comparison.
type NamespaceEntry struct {
	Kind    string
	Name    string
	Status  string // "only-left", "only-right", "modified", "equal"
	Summary string
}

// Result is the UI-agnostic cross-context comparison output.
type Result struct {
	LeftContext   string
	RightContext  string
	KindID        string
	Namespace     string
	Name          string
	Summary       string
	Changes       []ItemChange
	NamespaceDiff []NamespaceEntry
	// Skipped says which kinds could not be read, and on which context:
	// they are left out of the comparison rather than reported missing.
	Skipped     []string
	Findings    []FindingDelta
	LeftSec     security.Summary
	RightSec    security.Summary
	UnifiedYAML string
}

// CompareObjects computes structured changes, security finding deltas, and a
// redacted unified YAML diff between left and right (either may be nil).
func CompareObjects(left, right runtime.Object, kind resource.Kind, leftFindings, rightFindings []security.Finding) Result {
	res := Result{
		KindID:   kind.ID(),
		LeftSec:  security.Summarize(leftFindings),
		RightSec: security.Summarize(rightFindings),
		Findings: deltaFindings(leftFindings, rightFindings),
	}
	leftYAML := sanitizedYAML(kind, left)
	rightYAML := sanitizedYAML(kind, right)
	res.UnifiedYAML = unifiedDiff(leftYAML, rightYAML)

	switch {
	case left == nil && right == nil:
		res.Summary = "Missing on both contexts"
		return res
	case left == nil:
		res.Summary = "Only present on right context"
		return res
	case right == nil:
		res.Summary = "Only present on left context"
		return res
	}

	res.Changes = structuredChanges(kind, left, right)
	switch {
	case len(res.Changes) == 0 && res.UnifiedYAML == "":
		res.Summary = "No drift detected"
	case len(res.Changes) == 0:
		res.Summary = "YAML differs (no structured field delta)"
	default:
		res.Summary = fmt.Sprintf("%d structured change(s)", len(res.Changes))
	}
	return res
}

// CompareNamespaces compares maps keyed by "kindID/name" across two contexts.
func CompareNamespaces(leftObjs, rightObjs map[string]runtime.Object, leftFindings, rightFindings []security.Finding) Result {
	res := Result{
		KindID:   resource.Namespaces.ID(),
		LeftSec:  security.Summarize(leftFindings),
		RightSec: security.Summarize(rightFindings),
		Findings: deltaFindings(leftFindings, rightFindings),
	}
	allKeys := map[string]bool{}
	for k := range leftObjs {
		allKeys[k] = true
	}
	for k := range rightObjs {
		allKeys[k] = true
	}
	keys := make([]string, 0, len(allKeys))
	for k := range allKeys {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	modified, onlyL, onlyR := 0, 0, 0
	for _, key := range keys {
		kindID, name, _ := strings.Cut(key, "/")
		lo, okL := leftObjs[key]
		ro, okR := rightObjs[key]
		switch {
		case okL && !okR:
			onlyL++
			res.NamespaceDiff = append(res.NamespaceDiff, NamespaceEntry{Kind: kindID, Name: name, Status: "only-left", Summary: "only in left"})
		case !okL && okR:
			onlyR++
			res.NamespaceDiff = append(res.NamespaceDiff, NamespaceEntry{Kind: kindID, Name: name, Status: "only-right", Summary: "only in right"})
		default:
			k := kindFromID(kindID)
			changes := structuredChanges(k, lo, ro)
			if len(changes) > 0 {
				modified++
				res.NamespaceDiff = append(res.NamespaceDiff, NamespaceEntry{
					Kind: kindID, Name: name, Status: "modified",
					Summary: fmt.Sprintf("%d change(s): %s", len(changes), changes[0].Field),
				})
			} else if sanitizedYAML(k, lo) != sanitizedYAML(k, ro) {
				modified++
				res.NamespaceDiff = append(res.NamespaceDiff, NamespaceEntry{
					Kind: kindID, Name: name, Status: "modified", Summary: "YAML differs",
				})
			} else {
				res.NamespaceDiff = append(res.NamespaceDiff, NamespaceEntry{
					Kind: kindID, Name: name, Status: "equal", Summary: "in sync",
				})
			}
		}
	}
	res.Summary = fmt.Sprintf("%d modified, %d only-left, %d only-right", modified, onlyL, onlyR)
	return res
}

func kindFromID(id string) resource.Kind {
	for _, k := range resource.Builtins() {
		if k.ID() == id {
			return k
		}
	}
	return resource.Kind{}
}

func structuredChanges(kind resource.Kind, left, right runtime.Object) []ItemChange {
	var out []ItemChange
	add := func(cat, field, l, r string) {
		if l != r {
			out = append(out, ItemChange{Category: cat, Field: field, Left: l, Right: r})
		}
	}
	switch kind.ID() {
	case resource.Deployments.ID():
		ld, okL := left.(*appsv1.Deployment)
		rd, okR := right.(*appsv1.Deployment)
		if okL && okR {
			add("Replicas", "spec.replicas", int32PtrStr(ld.Spec.Replicas), int32PtrStr(rd.Spec.Replicas))
			comparePodSpec(&ld.Spec.Template.Spec, &rd.Spec.Template.Spec, add)
		}
	case resource.StatefulSets.ID():
		ls, okL := left.(*appsv1.StatefulSet)
		rs, okR := right.(*appsv1.StatefulSet)
		if okL && okR {
			add("Replicas", "spec.replicas", int32PtrStr(ls.Spec.Replicas), int32PtrStr(rs.Spec.Replicas))
			comparePodSpec(&ls.Spec.Template.Spec, &rs.Spec.Template.Spec, add)
		}
	case resource.DaemonSets.ID():
		ld, okL := left.(*appsv1.DaemonSet)
		rd, okR := right.(*appsv1.DaemonSet)
		if okL && okR {
			comparePodSpec(&ld.Spec.Template.Spec, &rd.Spec.Template.Spec, add)
		}
	case resource.ConfigMaps.ID():
		lc, okL := left.(*corev1.ConfigMap)
		rc, okR := right.(*corev1.ConfigMap)
		if okL && okR {
			lk, rk := mapKeys(lc.Data), mapKeys(rc.Data)
			add("Keys", "data keys", strings.Join(lk, ","), strings.Join(rk, ","))
			for _, k := range unionKeys(lk, rk) {
				lv, lok := lc.Data[k]
				rv, rok := rc.Data[k]
				if !lok {
					add("Data", k, "<missing>", fmt.Sprintf("(%d bytes)", len(rv)))
				} else if !rok {
					add("Data", k, fmt.Sprintf("(%d bytes)", len(lv)), "<missing>")
				} else if lv != rv {
					add("Data", k, fmt.Sprintf("(%d bytes)", len(lv)), fmt.Sprintf("(%d bytes)", len(rv)))
				}
			}
		}
	case resource.Services.ID():
		ls, okL := left.(*corev1.Service)
		rs, okR := right.(*corev1.Service)
		if okL && okR {
			add("Type", "spec.type", string(ls.Spec.Type), string(rs.Spec.Type))
			add("Ports", "spec.ports", formatServicePorts(ls.Spec.Ports), formatServicePorts(rs.Spec.Ports))
			add("Selector", "spec.selector", formatStringMap(ls.Spec.Selector), formatStringMap(rs.Spec.Selector))
		}
	case resource.Ingresses.ID():
		li, okL := left.(*networkingv1.Ingress)
		ri, okR := right.(*networkingv1.Ingress)
		if okL && okR {
			add("Routes", "spec.rules", formatIngressRules(li.Spec.Rules), formatIngressRules(ri.Spec.Rules))
			add("TLS", "spec.tls", strconv.Itoa(len(li.Spec.TLS))+" rule(s)", strconv.Itoa(len(ri.Spec.TLS))+" rule(s)")
		}
	}
	return out
}

func comparePodSpec(left, right *corev1.PodSpec, add func(cat, field, l, r string)) {
	add("ServiceAccount", "spec.serviceAccountName", left.ServiceAccountName, right.ServiceAccountName)
	compareContainers("init:", left.InitContainers, right.InitContainers, add)
	compareContainers("", left.Containers, right.Containers, add)
}

func compareContainers(prefix string, left, right []corev1.Container, add func(cat, field, l, r string)) {
	lc := indexContainers(left)
	rc := indexContainers(right)
	for _, name := range unionKeys(mapKeys(lc), mapKeys(rc)) {
		a, okA := lc[name]
		b, okB := rc[name]
		name = prefix + name
		if !okA {
			add("Containers", name, "<missing>", b.Image)
			continue
		}
		if !okB {
			add("Containers", name, a.Image, "<missing>")
			continue
		}
		add("Images", name+".image", a.Image, b.Image)
		add("Resources", name+".requests", formatResList(a.Resources.Requests), formatResList(b.Resources.Requests))
		add("Resources", name+".limits", formatResList(a.Resources.Limits), formatResList(b.Resources.Limits))
		add("Env", name+".env", formatEnv(a.Env), formatEnv(b.Env))
	}
}

func indexContainers(cs []corev1.Container) map[string]corev1.Container {
	out := make(map[string]corev1.Container, len(cs))
	for _, c := range cs {
		out[c.Name] = c
	}
	return out
}

func formatResList(rl corev1.ResourceList) string {
	if len(rl) == 0 {
		return "<none>"
	}
	var parts []string
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		if q, ok := rl[name]; ok {
			parts = append(parts, string(name)+"="+q.String())
		}
	}
	if len(parts) == 0 {
		return "<none>"
	}
	return strings.Join(parts, ",")
}

func formatEnv(envs []corev1.EnvVar) string {
	if len(envs) == 0 {
		return "<none>"
	}
	parts := make([]string, 0, len(envs))
	for _, e := range envs {
		switch {
		case e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil:
			parts = append(parts, e.Name+"=<secret:"+e.ValueFrom.SecretKeyRef.Name+">")
		case e.ValueFrom != nil && e.ValueFrom.ConfigMapKeyRef != nil:
			parts = append(parts, e.Name+"=<cm:"+e.ValueFrom.ConfigMapKeyRef.Name+">")
		case e.ValueFrom != nil:
			parts = append(parts, e.Name+"=<ref>")
		default:
			parts = append(parts, e.Name+"="+e.Value)
		}
	}
	slices.Sort(parts)
	return strings.Join(parts, ",")
}

func formatServicePorts(ports []corev1.ServicePort) string {
	parts := make([]string, 0, len(ports))
	for _, p := range ports {
		parts = append(parts, fmt.Sprintf("%s:%d->%s/%s", p.Name, p.Port, p.TargetPort.String(), p.Protocol))
	}
	slices.Sort(parts)
	return strings.Join(parts, ",")
}

func formatIngressRules(rules []networkingv1.IngressRule) string {
	var parts []string
	for _, rl := range rules {
		if rl.HTTP == nil {
			parts = append(parts, rl.Host)
			continue
		}
		for _, p := range rl.HTTP.Paths {
			svc := ""
			if p.Backend.Service != nil {
				svc = p.Backend.Service.Name
			}
			parts = append(parts, fmt.Sprintf("%s%s->%s", rl.Host, p.Path, svc))
		}
	}
	slices.Sort(parts)
	return strings.Join(parts, ",")
}

func formatStringMap(m map[string]string) string {
	keys := mapKeys(m)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+m[k])
	}
	return strings.Join(parts, ",")
}

func mapKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func unionKeys(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, k := range a {
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	for _, k := range b {
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

func int32PtrStr(p *int32) string {
	if p == nil {
		return "1"
	}
	return strconv.FormatInt(int64(*p), 10)
}

func deltaFindings(left, right []security.Finding) []FindingDelta {
	key := func(f security.Finding) string {
		return f.RuleID + "\x00" + f.Target.Kind + "\x00" + f.Target.Namespace + "\x00" + f.Target.Name + "\x00" + f.Title
	}
	lm := make(map[string]security.Finding, len(left))
	for _, f := range left {
		lm[key(f)] = f
	}
	rm := make(map[string]security.Finding, len(right))
	for _, f := range right {
		rm[key(f)] = f
	}
	var out []FindingDelta
	for k, f := range lm {
		if _, ok := rm[k]; !ok {
			out = append(out, FindingDelta{Side: "-", Finding: f})
		}
	}
	for k, f := range rm {
		if _, ok := lm[k]; !ok {
			out = append(out, FindingDelta{Side: "+", Finding: f})
		}
	}
	slices.SortFunc(out, func(a, b FindingDelta) int {
		if c := security.CompareFindings(a.Finding, b.Finding); c != 0 {
			return c
		}
		return strings.Compare(a.Side, b.Side)
	})
	return out
}

// sanitizedYAML marshals obj to YAML with noisy metadata, status and Secret
// payloads stripped so diffs stay clean and never expose credentials.
func sanitizedYAML(kind resource.Kind, obj runtime.Object) string {
	if obj == nil {
		return ""
	}
	var m map[string]any
	if u, ok := obj.(*unstructured.Unstructured); ok {
		m = u.DeepCopy().Object
	} else {
		raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		if err != nil {
			return ""
		}
		m = raw
	}
	// Fields each cluster fills in for itself are noise between two contexts.
	if kind.ID() == resource.Services.ID() {
		if spec, ok := m["spec"].(map[string]any); ok {
			if spec["clusterIP"] != "None" { // "None" (headless) is the author's choice
				delete(spec, "clusterIP")
				delete(spec, "clusterIPs")
			}
			delete(spec, "healthCheckNodePort")
			if ports, ok := spec["ports"].([]any); ok {
				for _, px := range ports {
					if pm, ok := px.(map[string]any); ok {
						delete(pm, "nodePort")
					}
				}
			}
		}
	}
	if md, ok := m["metadata"].(map[string]any); ok {
		if ann, ok := md["annotations"].(map[string]any); ok {
			delete(ann, "kubectl.kubernetes.io/last-applied-configuration")
			delete(ann, "deployment.kubernetes.io/revision")
			if len(ann) == 0 {
				delete(md, "annotations")
			}
		}
		for _, noisy := range []string{"managedFields", "resourceVersion", "uid", "generation", "creationTimestamp", "selfLink"} {
			delete(md, noisy)
		}
	}
	delete(m, "status")
	if kind.ID() == resource.Secrets.ID() {
		for _, field := range []string{"data", "stringData"} {
			if raw, ok := m[field].(map[string]any); ok {
				redacted := make(map[string]any, len(raw))
				for k := range raw {
					redacted[k] = "<redacted>"
				}
				m[field] = redacted
			}
		}
	}
	data, err := yaml.Marshal(m)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// unifiedDiff produces a compact line-by-line diff (LCS) with 2 lines of context.
func unifiedDiff(left, right string) string {
	if left == right {
		return ""
	}
	a := strings.Split(left, "\n")
	b := strings.Split(right, "\n")
	if left == "" {
		a = nil
	}
	if right == "" {
		b = nil
	}
	// Guard against quadratic memory on huge manifests.
	if len(a)*len(b) > 250_000 {
		var buf strings.Builder
		for _, l := range a {
			buf.WriteString("- " + l + "\n")
		}
		for _, l := range b {
			buf.WriteString("+ " + l + "\n")
		}
		return strings.TrimSuffix(buf.String(), "\n")
	}

	m, n := len(a), len(b)
	dp := make([][]int, m+1)
	for i := range dp {
		dp[i] = make([]int, n+1)
	}
	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else {
				dp[i][j] = max(dp[i+1][j], dp[i][j+1])
			}
		}
	}
	type diffLine struct {
		op   byte
		text string
	}
	var lines []diffLine
	i, j := 0, 0
	for i < m && j < n {
		switch {
		case a[i] == b[j]:
			lines = append(lines, diffLine{' ', a[i]})
			i++
			j++
		case dp[i+1][j] >= dp[i][j+1]:
			lines = append(lines, diffLine{'-', a[i]})
			i++
		default:
			lines = append(lines, diffLine{'+', b[j]})
			j++
		}
	}
	for ; i < m; i++ {
		lines = append(lines, diffLine{'-', a[i]})
	}
	for ; j < n; j++ {
		lines = append(lines, diffLine{'+', b[j]})
	}

	keep := make([]bool, len(lines))
	for idx, l := range lines {
		if l.op == ' ' {
			continue
		}
		for c := max(0, idx-2); c <= min(len(lines)-1, idx+2); c++ {
			keep[c] = true
		}
	}
	var out strings.Builder
	gap := false
	for idx, l := range lines {
		if !keep[idx] {
			gap = true
			continue
		}
		if gap && out.Len() > 0 {
			out.WriteString("  ...\n")
		}
		gap = false
		out.WriteByte(l.op)
		out.WriteByte(' ')
		out.WriteString(l.text)
		out.WriteByte('\n')
	}
	return strings.TrimSuffix(out.String(), "\n")
}
