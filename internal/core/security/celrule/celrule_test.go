package celrule

import (
	"os"
	"path/filepath"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

func TestCompileAndEvaluate(t *testing.T) {
	specs := []RuleSpec{
		{
			ID:         "TEAM-001",
			Title:      "Deployments must carry an owner label",
			Severity:   "high",
			Kinds:      []string{"deployments"},
			Expression: `has(object.metadata.labels) && has(object.metadata.labels.owner) && object.metadata.labels.owner.startsWith("team-")`,
			Message:    "Add metadata.labels.owner starting with team-",
			Fix:        "metadata:\n  labels:\n    owner: team-platform",
		},
		{
			ID:         "TEAM-002",
			Title:      "Disabled rule",
			Severity:   "low",
			Kinds:      []string{"*"},
			Expression: "false",
		},
	}
	rules, err := Compile(specs, []string{"kube-system"}, []string{"TEAM-002"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 1 || rules[0].ID() != "TEAM-001" || rules[0].Source() != security.SourceCustom {
		t.Fatalf("unexpected compiled rules: %+v", rules)
	}
	r := rules[0]

	bad := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: "api"}}
	fs := r.Check(resource.Deployments, bad)
	if len(fs) != 1 || fs[0].Severity != security.SeverityHigh || fs[0].Source != security.SourceCustom || fs[0].RuleID != "TEAM-001" {
		t.Fatalf("expected 1 high finding, got %+v", fs)
	}

	good := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: "api", Labels: map[string]string{"owner": "team-pay"}}}
	if fs := r.Check(resource.Deployments, good); len(fs) != 0 {
		t.Fatalf("expected 0 findings, got %+v", fs)
	}

	// Excluded namespace skipped.
	sys := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "coredns"}}
	if fs := r.Check(resource.Deployments, sys); len(fs) != 0 {
		t.Fatalf("expected excluded namespace to be skipped, got %+v", fs)
	}

	// Unstructured matching works.
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"namespace": "prod", "name": "worker"},
	}}
	if fs := r.Check(resource.Deployments, u); len(fs) != 1 {
		t.Fatalf("expected 1 finding on unstructured deployment, got %+v", fs)
	}
}

func TestSecretValuesAreRedacted(t *testing.T) {
	rules, err := Compile([]RuleSpec{
		{
			ID:         "SEC-KEY-001",
			Title:      "Secret must have token key",
			Kinds:      []string{"secrets"},
			Expression: `has(object.data) && has(object.data.token)`,
		},
		{
			ID:         "SEC-VAL-001",
			Title:      "Secret payload must be empty to CEL",
			Kinds:      []string{"secrets"},
			Expression: `object.data.token == ""`,
		},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: "api-token"},
		Data:       map[string][]byte{"token": []byte("not-empty")},
	}
	for _, r := range rules {
		if fs := r.Check(resource.Secrets, sec); len(fs) != 0 {
			t.Fatalf("rule %s failed unexpectedly: %+v", r.ID(), fs)
		}
	}
	// Original object must not be mutated.
	if string(sec.Data["token"]) != "not-empty" {
		t.Fatalf("secret object was mutated: %q", string(sec.Data["token"]))
	}
}

func TestValidationErrors(t *testing.T) {
	if err := ValidateExpression("object.metadata.name + 'x'"); err == nil {
		t.Fatal("expected non-bool CEL expression error")
	}
	if err := ValidateExpression("object.metadata.("); err == nil {
		t.Fatal("expected syntax error")
	}
	if _, err := Compile([]RuleSpec{{ID: "A", Title: "a", Kinds: []string{"pods"}, Expression: "true", Severity: "bogus"}}, nil, nil); err == nil {
		t.Fatal("expected invalid severity error")
	}
	if _, err := Compile([]RuleSpec{
		{ID: "DUP", Title: "a", Kinds: []string{"pods"}, Expression: "true"},
		{ID: "DUP", Title: "b", Kinds: []string{"pods"}, Expression: "true"},
	}, nil, nil); err == nil {
		t.Fatal("expected duplicate id error")
	}
}

func TestLoadFiles(t *testing.T) {
	dir := t.TempDir()
	seq := filepath.Join(dir, "01-seq.yaml")
	if err := os.WriteFile(seq, []byte(`
- id: R1
  title: Require app label
  kinds: [pods]
  expression: "has(object.metadata.labels)"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	wrap := filepath.Join(dir, "02-wrap.yaml")
	if err := os.WriteFile(wrap, []byte(`
rules:
  - id: R2
    title: Require team label
    kinds: [deployments]
    expression: "has(object.metadata.labels)"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	specs, err := LoadFiles([]string{dir})
	if err != nil {
		t.Fatal(err)
	}
	if len(specs) != 2 || specs[0].ID != "R1" || specs[1].ID != "R2" {
		t.Fatalf("unexpected specs: %+v", specs)
	}
	if _, err := LoadFiles([]string{filepath.Join(dir, "missing.yaml")}); err == nil {
		t.Fatal("expected missing file error")
	}
}
