package report

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/theo-mrn/vigie/internal/core/graph"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/core/security/celrule"
	"github.com/theo-mrn/vigie/internal/core/security/policy"
	"github.com/theo-mrn/vigie/internal/core/security/posture"
	"github.com/theo-mrn/vigie/internal/core/security/rbac"
	"github.com/theo-mrn/vigie/internal/core/security/toxic"
)

// DecodedObject is one Kubernetes manifest object with its source location.
type DecodedObject struct {
	Kind   resource.Kind
	Object runtime.Object
	File   string
	Line   int
}

// LocalOptions configures offline evaluation of local manifests.
type LocalOptions struct {
	AllowedRegistries []string
	ExcludeNamespaces []string
	DisabledRules     []string
	CustomRules       []celrule.RuleSpec
	RuleFiles         []string
}

// LocalResult holds the findings and source locations of an offline scan.
type LocalResult struct {
	Findings  []security.Finding
	Locations map[string]Location
	Objects   int
}

// LoadManifests reads Kubernetes YAML/JSON manifests from files, directories
// (recursively) and "-" (stdin). Multi-document YAML streams and List objects
// are unpacked with 1-based file/line metadata.
func LoadManifests(paths []string, stdin io.Reader) ([]DecodedObject, error) {
	var out []DecodedObject
	for _, p := range paths {
		if p == "-" {
			if stdin == nil {
				return nil, fmt.Errorf("stdin requested but not available")
			}
			data, err := io.ReadAll(stdin)
			if err != nil {
				return nil, fmt.Errorf("read stdin: %w", err)
			}
			objs, err := decodeStream(data, "<stdin>")
			if err != nil {
				return nil, err
			}
			out = append(out, objs...)
			continue
		}
		info, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", p, err)
		}
		if !info.IsDir() {
			objs, err := loadManifestFile(p)
			if err != nil {
				return nil, err
			}
			out = append(out, objs...)
			continue
		}
		var files []string
		err = filepath.WalkDir(p, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if path != p && strings.HasPrefix(d.Name(), ".") {
					return filepath.SkipDir
				}
				return nil
			}
			ext := strings.ToLower(filepath.Ext(d.Name()))
			if ext == ".yaml" || ext == ".yml" || ext == ".json" {
				files = append(files, path)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("walk %s: %w", p, err)
		}
		slices.Sort(files)
		for _, f := range files {
			objs, err := loadManifestFile(f)
			if err != nil {
				return nil, err
			}
			out = append(out, objs...)
		}
	}
	return out, nil
}

func loadManifestFile(path string) ([]DecodedObject, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return decodeStream(data, path)
}

func decodeStream(data []byte, file string) ([]DecodedObject, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var out []DecodedObject
	for {
		var node yaml.Node
		err := dec.Decode(&node)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", file, err)
		}
		if node.Kind == 0 || len(node.Content) == 0 {
			continue
		}
		docNode := node.Content[0]
		if docNode.Kind == yaml.ScalarNode && (docNode.Tag == "!!null" || strings.TrimSpace(docNode.Value) == "") {
			continue
		}
		objs, err := decodeNode(docNode, file)
		if err != nil {
			return nil, fmt.Errorf("decode %s:%d: %w", file, docNode.Line, err)
		}
		out = append(out, objs...)
	}
	return out, nil
}

func decodeNode(node *yaml.Node, file string) ([]DecodedObject, error) {
	var raw any
	if err := node.Decode(&raw); err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, nil
	}
	j, err := json.Marshal(normalizeYAML(raw))
	if err != nil {
		return nil, err
	}
	u := &unstructured.Unstructured{}
	if err := u.UnmarshalJSON(j); err != nil {
		return nil, err
	}
	if u.GetKind() == "" {
		return nil, nil
	}
	if u.GetKind() == "List" {
		if itemsNode := mappingValue(node, "items"); itemsNode != nil && itemsNode.Kind == yaml.SequenceNode {
			var out []DecodedObject
			for _, item := range itemsNode.Content {
				objs, err := decodeNode(item, file)
				if err != nil {
					return nil, err
				}
				out = append(out, objs...)
			}
			return out, nil
		}
	}
	k := resolveKind(u.GroupVersionKind())
	obj := convertKnownObject(k, u)
	return []DecodedObject{{Kind: k, Object: obj, File: file, Line: node.Line}}, nil
}

func mappingValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// normalizeYAML converts map[any]any (if any) to map[string]any so encoding/json succeeds.
func normalizeYAML(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = normalizeYAML(val)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[fmt.Sprint(k)] = normalizeYAML(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = normalizeYAML(val)
		}
		return out
	default:
		return v
	}
}

func resolveKind(gvk schema.GroupVersionKind) resource.Kind {
	for _, k := range resource.Builtins() {
		if k.GVK.Group == gvk.Group && k.GVK.Kind == gvk.Kind {
			return k
		}
	}
	id, namespaced, _ := policy.DefaultKinds(gvk.GroupVersion().String(), gvk.Kind)
	resName := id
	if i := strings.IndexByte(id, '.'); i > 0 {
		resName = id[:i]
	}
	return resource.Kind{
		GVR:        gvk.GroupVersion().WithResource(resName),
		GVK:        gvk,
		Namespaced: namespaced,
		Singular:   strings.ToLower(gvk.Kind),
		CRD:        true,
	}
}

func convertKnownObject(k resource.Kind, u *unstructured.Unstructured) runtime.Object {
	if t := posture.Typed(k, u); t != u {
		return t
	}
	switch k.ID() {
	case resource.NetworkPolicies.ID():
		var np networkingv1.NetworkPolicy
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &np); err == nil {
			return &np
		}
	case resource.ServiceAccounts.ID():
		var sa corev1.ServiceAccount
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &sa); err == nil {
			return &sa
		}
	}
	return u
}

// EvaluateLocal runs posture rules, custom CEL rules, RBAC dangerous-permission
// checks, RBAC multi-hop attack paths, and PolicyReport/Gatekeeper parsing
// offline against decoded manifests.
func EvaluateLocal(objs []DecodedObject, opts LocalOptions) (LocalResult, error) {
	res := LocalResult{
		Locations: make(map[string]Location, len(objs)),
		Objects:   len(objs),
	}

	netpols := map[string][]*networkingv1.NetworkPolicy{}
	sas := map[string]*corev1.ServiceAccount{}
	var pods []*corev1.Pod
	var expSnap graph.ExposureSnapshot
	var rbacObjs []runtime.Object
	var policyReports []*unstructured.Unstructured
	var constraints []*unstructured.Unstructured

	for _, o := range objs {
		ref := security.TargetOf(o.Kind, o.Object)
		if ref.Name != "" {
			res.Locations[RefKey(ref)] = Location{File: o.File, Line: o.Line}
		}
		switch v := o.Object.(type) {
		case *networkingv1.NetworkPolicy:
			netpols[v.Namespace] = append(netpols[v.Namespace], v)
			expSnap.NetworkPolicies = append(expSnap.NetworkPolicies, v)
		case *networkingv1.Ingress:
			expSnap.Ingresses = append(expSnap.Ingresses, v)
		case *corev1.Service:
			expSnap.Services = append(expSnap.Services, v)
		case *corev1.Endpoints: //nolint:staticcheck // manifests may still carry them
			expSnap.Endpoints = append(expSnap.Endpoints, v)
		case *discoveryv1.EndpointSlice:
			expSnap.EndpointSlices = append(expSnap.EndpointSlices, v)
		case *appsv1.Deployment:
			expSnap.Deployments = append(expSnap.Deployments, v)
		case *corev1.ServiceAccount:
			sas[v.Namespace+"/"+v.Name] = v
		case *corev1.Pod:
			pods = append(pods, v)
			expSnap.Pods = append(expSnap.Pods, v)
		case *unstructured.Unstructured:
			switch {
			case policy.IsReportKind(o.Kind):
				policyReports = append(policyReports, v)
			case policy.IsConstraintKind(o.Kind):
				constraints = append(constraints, v)
			case o.Kind.ID() == resource.GatewayKindID:
				expSnap.Gateways = append(expSnap.Gateways, v)
			case o.Kind.ID() == resource.HTTPRouteKindID:
				expSnap.HTTPRoutes = append(expSnap.HTTPRoutes, v)
			case o.Kind.ID() == resource.GRPCRouteKindID:
				expSnap.GRPCRoutes = append(expSnap.GRPCRoutes, v)
			}
		}
		switch o.Kind.ID() {
		case resource.Roles.ID(), resource.ClusterRoles.ID(), resource.RoleBindings.ID(), resource.ClusterRoleBindings.ID():
			rbacObjs = append(rbacObjs, o.Object)
		}
	}

	reg := security.NewRuleRegistry()
	postureOpts := posture.Options{
		AllowedRegistries: opts.AllowedRegistries,
		ExcludeNamespaces: opts.ExcludeNamespaces,
		Disabled:          opts.DisabledRules,
	}
	if len(netpols) > 0 {
		postureOpts.NetworkPolicies = posture.NetworkPolicyListerFunc(func(ns string) ([]*networkingv1.NetworkPolicy, error) {
			return netpols[ns], nil
		})
	}
	if len(sas) > 0 {
		postureOpts.ServiceAccounts = posture.ServiceAccountGetterFunc(func(ns, name string) (*corev1.ServiceAccount, error) {
			sa, ok := sas[ns+"/"+name]
			if !ok {
				return nil, nil
			}
			return sa, nil
		})
	}
	if err := reg.Register(posture.DefaultRules(postureOpts)...); err != nil {
		return res, err
	}

	specs := append([]celrule.RuleSpec(nil), opts.CustomRules...)
	if len(opts.RuleFiles) > 0 {
		loaded, err := celrule.LoadFiles(opts.RuleFiles)
		if err != nil {
			return res, err
		}
		specs = append(specs, loaded...)
	}
	if len(specs) > 0 {
		celRules, err := celrule.Compile(specs, opts.ExcludeNamespaces, opts.DisabledRules)
		if err != nil {
			return res, err
		}
		if err := reg.Register(celRules...); err != nil {
			return res, err
		}
	}

	eval := security.NewEvaluator(reg, security.WithNormalizer(posture.Typed))
	var findings []security.Finding
	for _, o := range objs {
		findings = append(findings, eval.Evaluate(o.Kind, o.Object)...)
	}

	var analyzer *rbac.Analyzer
	if len(rbacObjs) > 0 {
		snap, err := rbac.SnapshotFromObjects(rbacObjs...)
		if err != nil {
			return res, fmt.Errorf("analyze RBAC manifests: %w", err)
		}
		analyzer = rbac.NewAnalyzer(snap, rbac.Options{})
		findings = append(findings, analyzer.Findings()...)
		findings = append(findings, analyzer.AttackPathFindings(pods)...)
	}
	for _, pr := range policyReports {
		findings = append(findings, policy.ReportFindings(pr, policy.DefaultKinds)...)
	}
	for _, c := range constraints {
		findings = append(findings, policy.ConstraintFindings(c, policy.DefaultKinds)...)
	}

	// Detect toxic combinations (external exposure + severe risk) offline.
	if len(expSnap.Services) > 0 || len(expSnap.Pods) > 0 || len(expSnap.Deployments) > 0 {
		byRef := map[string][]security.Finding{}
		for _, f := range findings {
			k := RefKey(f.Target)
			byRef[k] = append(byRef[k], f)
		}
		var pathProv *rbac.PathProvider
		if analyzer != nil {
			pathProv = rbac.NewPathProvider(analyzer, pods)
		}
		saFindings := func(ns, name string) []security.Finding {
			if analyzer == nil {
				return nil
			}
			if name == "" {
				name = "default"
			}
			out := analyzer.FindingsFor(rbac.ServiceAccount(ns, name))
			if pathProv != nil {
				out = append(out, pathProv.Findings(resource.Ref{Kind: resource.ServiceAccounts.ID(), Namespace: ns, Name: name})...)
			}
			return out
		}
		var toxInputs []toxic.Input
		for _, d := range expSnap.Deployments {
			ref := resource.Ref{Kind: resource.Deployments.ID(), Namespace: d.Namespace, Name: d.Name, UID: d.UID}
			toxInputs = append(toxInputs, toxic.Input{
				Ref:        ref,
				Exposure:   func() graph.ExposureReport { return graph.ComputeExposure(ref, expSnap) },
				Findings:   byRef[RefKey(ref)],
				SAFindings: saFindings(d.Namespace, d.Spec.Template.Spec.ServiceAccountName),
			})
		}
		for _, p := range expSnap.Pods {
			if len(p.OwnerReferences) > 0 {
				continue
			}
			ref := resource.Ref{Kind: resource.Pods.ID(), Namespace: p.Namespace, Name: p.Name, UID: p.UID}
			toxInputs = append(toxInputs, toxic.Input{
				Ref:        ref,
				Exposure:   func() graph.ExposureReport { return graph.ComputeExposure(ref, expSnap) },
				Findings:   byRef[RefKey(ref)],
				SAFindings: saFindings(p.Namespace, p.Spec.ServiceAccountName),
			})
		}
		findings = append(findings, toxic.Detect(toxInputs)...)
	}

	findings = FilterFindings(findings, opts.DisabledRules, opts.ExcludeNamespaces)
	security.SortFindings(findings)
	res.Findings = findings
	return res, nil
}
