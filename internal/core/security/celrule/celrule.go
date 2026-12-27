// Package celrule compiles and evaluates user-declared posture rules written
// in CEL (Common Expression Language), using the same expression semantics as
// Kubernetes ValidatingAdmissionPolicy: an expression returning true passes;
// returning false produces a security.Finding.
//
// Secret values are redacted before evaluation: rules may inspect Secret
// metadata and data keys, never raw Secret payloads.
package celrule

import (
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/ext"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

// defaultCostLimit bounds per-object CEL evaluation cost to guard against
// runaway comprehensions in user-defined expressions.
const defaultCostLimit uint64 = 100_000

// RuleSpec declares a custom CEL posture rule (from config.yaml or a rule file).
type RuleSpec struct {
	ID         string   `yaml:"id"`
	Title      string   `yaml:"title"`
	Severity   string   `yaml:"severity"`
	Kinds      []string `yaml:"kinds"`
	Expression string   `yaml:"expression"`
	Message    string   `yaml:"message"`
	Fix        string   `yaml:"fix"`
}

func newEnv() (*cel.Env, error) {
	return cel.NewEnv(
		cel.Variable("object", cel.DynType),
		ext.Strings(),
	)
}

// ValidateExpression checks that expr compiles as a boolean-or-dynamic CEL
// expression referencing `object`.
func ValidateExpression(expr string) error {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return fmt.Errorf("CEL expression must not be empty")
	}
	env, err := newEnv()
	if err != nil {
		return fmt.Errorf("create CEL environment: %w", err)
	}
	ast, iss := env.Compile(expr)
	if iss.Err() != nil {
		return fmt.Errorf("invalid CEL expression: %w", iss.Err())
	}
	if !ast.OutputType().IsExactType(cel.BoolType) && !ast.OutputType().IsExactType(cel.DynType) {
		return fmt.Errorf("CEL expression must return bool, got %s", ast.OutputType().String())
	}
	if _, err := env.Program(ast, cel.CostLimit(defaultCostLimit)); err != nil {
		return fmt.Errorf("compile CEL program: %w", err)
	}
	return nil
}

// Compile validates and compiles specs into security.Rule implementations.
// Specs whose ID appears in disabled are skipped.
func Compile(specs []RuleSpec, excludeNamespaces, disabled []string) ([]security.Rule, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	env, err := newEnv()
	if err != nil {
		return nil, fmt.Errorf("create CEL environment: %w", err)
	}
	seen := make(map[string]bool, len(specs))
	out := make([]security.Rule, 0, len(specs))
	for _, spec := range specs {
		id := strings.TrimSpace(spec.ID)
		if id == "" {
			return nil, fmt.Errorf("custom CEL rule: id must not be empty")
		}
		if seen[id] {
			return nil, fmt.Errorf("custom CEL rule %q: duplicate id", id)
		}
		seen[id] = true
		if slices.Contains(disabled, id) {
			continue
		}
		title := strings.TrimSpace(spec.Title)
		if title == "" {
			return nil, fmt.Errorf("custom CEL rule %q: title must not be empty", id)
		}
		sev, err := parseRuleSeverity(spec.Severity)
		if err != nil {
			return nil, fmt.Errorf("custom CEL rule %q: %w", id, err)
		}
		kinds := normalizeKinds(spec.Kinds)
		if len(kinds) == 0 {
			return nil, fmt.Errorf("custom CEL rule %q: at least one kind is required", id)
		}
		expr := strings.TrimSpace(spec.Expression)
		if expr == "" {
			return nil, fmt.Errorf("custom CEL rule %q: expression must not be empty", id)
		}
		ast, iss := env.Compile(expr)
		if iss.Err() != nil {
			return nil, fmt.Errorf("custom CEL rule %q: invalid CEL expression: %w", id, iss.Err())
		}
		if !ast.OutputType().IsExactType(cel.BoolType) && !ast.OutputType().IsExactType(cel.DynType) {
			return nil, fmt.Errorf("custom CEL rule %q: expression must return bool, got %s", id, ast.OutputType().String())
		}
		prog, err := env.Program(ast, cel.CostLimit(defaultCostLimit))
		if err != nil {
			return nil, fmt.Errorf("custom CEL rule %q: compile CEL program: %w", id, err)
		}
		msg := strings.TrimSpace(spec.Message)
		if msg == "" {
			msg = title
		}
		out = append(out, &celRule{
			id:      id,
			title:   title,
			sev:     sev,
			kinds:   kinds,
			prog:    prog,
			message: msg,
			fix:     spec.Fix,
			exclude: excludeNamespaces,
		})
	}
	return out, nil
}

func parseRuleSeverity(s string) (security.Severity, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return security.SeverityMedium, nil
	case "info":
		return security.SeverityInfo, nil
	case "low":
		return security.SeverityLow, nil
	case "medium":
		return security.SeverityMedium, nil
	case "high":
		return security.SeverityHigh, nil
	case "critical":
		return security.SeverityCritical, nil
	default:
		return 0, fmt.Errorf("invalid severity %q (want info, low, medium, high or critical)", s)
	}
}

func normalizeKinds(in []string) []string {
	out := make([]string, 0, len(in))
	for _, k := range in {
		k = strings.ToLower(strings.TrimSpace(k))
		if k != "" {
			out = append(out, k)
		}
	}
	return out
}

type celRule struct {
	id      string
	title   string
	sev     security.Severity
	kinds   []string
	prog    cel.Program
	message string
	fix     string
	exclude []string
}

var _ security.Rule = (*celRule)(nil)

func (r *celRule) ID() string                  { return r.id }
func (r *celRule) Title() string               { return r.title }
func (r *celRule) Severity() security.Severity { return r.sev }
func (r *celRule) Source() contrib.Source      { return contrib.Source(security.SourceCustom) }

func (r *celRule) Applies(k resource.Kind) bool {
	for _, want := range r.kinds {
		if want == "*" {
			return true
		}
		if strings.EqualFold(want, k.ID()) || strings.EqualFold(want, k.GVR.Resource) ||
			strings.EqualFold(want, k.GVK.Kind) || strings.EqualFold(want, k.Singular) {
			return true
		}
		for _, a := range k.Aliases {
			if strings.EqualFold(want, a) {
				return true
			}
		}
	}
	return false
}

func (r *celRule) Check(k resource.Kind, obj runtime.Object) []security.Finding {
	if obj == nil || !r.Applies(k) || r.excluded(k, obj) {
		return nil
	}
	objMap, err := toObjectMap(k, obj)
	if err != nil {
		slog.Debug("celrule: convert object failed", "rule", r.id, "kind", k.ID(), "err", err)
		return nil
	}
	val, _, err := r.prog.Eval(map[string]any{"object": objMap})
	if err != nil {
		slog.Debug("celrule: evaluation failed", "rule", r.id, "kind", k.ID(), "err", err)
		return nil
	}
	b, ok := val.(types.Bool)
	if !ok || bool(b) {
		return nil
	}
	return []security.Finding{{
		RuleID:   r.id,
		Severity: r.sev,
		Target:   security.TargetOf(k, obj),
		Title:    r.title,
		Detail:   r.message,
		Fix:      r.fix,
		Source:   security.SourceCustom,
	}}
}

func (r *celRule) excluded(k resource.Kind, obj runtime.Object) bool {
	if len(r.exclude) == 0 {
		return false
	}
	m, err := meta.Accessor(obj)
	if err != nil {
		return false
	}
	ns := m.GetNamespace()
	if k.ID() == resource.Namespaces.ID() {
		ns = m.GetName()
	}
	return slices.Contains(r.exclude, ns)
}

// toObjectMap converts a Kubernetes object into a plain map for CEL evaluation,
// ensuring apiVersion/kind are populated and Secret payloads are always redacted
// without mutating the source object.
func toObjectMap(k resource.Kind, obj runtime.Object) (map[string]any, error) {
	var m map[string]any
	isSecret := k.ID() == resource.Secrets.ID() || strings.EqualFold(k.GVK.Kind, "Secret")
	if u, ok := obj.(*unstructured.Unstructured); ok {
		if u.GetKind() == "Secret" {
			isSecret = true
		}
		if isSecret {
			m = u.DeepCopy().Object
		} else {
			m = maps.Clone(u.Object)
		}
	} else {
		raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		if err != nil {
			return nil, err
		}
		m = raw
	}
	if m == nil {
		return nil, fmt.Errorf("empty object map")
	}
	if _, ok := m["apiVersion"]; !ok && k.GVK.Version != "" {
		m["apiVersion"] = k.GVK.GroupVersion().String()
	}
	if _, ok := m["kind"]; !ok && k.GVK.Kind != "" {
		m["kind"] = k.GVK.Kind
	}
	if isSecret {
		redactSecretMap(m)
	}
	return m, nil
}

func redactSecretMap(m map[string]any) {
	for _, field := range []string{"data", "stringData"} {
		raw, ok := m[field].(map[string]any)
		if !ok || len(raw) == 0 {
			continue
		}
		redacted := make(map[string]any, len(raw))
		for k := range raw {
			redacted[k] = ""
		}
		m[field] = redacted
	}
}
