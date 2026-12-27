package report

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/core/security/celrule"
)

func TestLoadAndEvaluateLocalManifests(t *testing.T) {
	dir := t.TempDir()
	manifest := `apiVersion: v1
kind: Pod
metadata:
  name: risky-pod
  namespace: prod
spec:
  containers:
    - name: app
      image: nginx:latest
      securityContext:
        privileged: true
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingWebhookConfiguration
metadata:
  name: open-fail
webhooks:
  - name: check.example.com
    admissionReviewVersions: [v1]
    sideEffects: None
    failurePolicy: Fail
    rules:
      - operations: [CREATE]
        apiGroups: [""]
        apiVersions: [v1]
        resources: [pods]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: cluster-admin
rules:
  - apiGroups: ["*"]
    resources: ["*"]
    verbs: ["*"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: admin-sa
subjects:
  - kind: ServiceAccount
    name: admin
    namespace: prod
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: cluster-admin
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: ci-deploy
  namespace: prod
rules:
  - apiGroups: [apps]
    resources: [deployments]
    verbs: [create, patch]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: ci-rb
  namespace: prod
subjects:
  - kind: ServiceAccount
    name: ci
    namespace: prod
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: ci-deploy
`
	fp := filepath.Join(dir, "stack.yaml")
	if err := os.WriteFile(fp, []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}

	objs, err := LoadManifests([]string{dir}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 6 {
		t.Fatalf("expected 6 decoded objects, got %d", len(objs))
	}
	if objs[0].Line != 1 || objs[1].Line != 13 {
		t.Fatalf("unexpected line numbers: obj0=%d obj1=%d", objs[0].Line, objs[1].Line)
	}

	res, err := EvaluateLocal(objs, LocalOptions{
		CustomRules: []celrule.RuleSpec{{
			ID:         "TEAM-001",
			Title:      "Pod requires owner label",
			Severity:   "medium",
			Kinds:      []string{"pods"},
			Expression: `has(object.metadata.labels) && has(object.metadata.labels.owner)`,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	rules := map[string]bool{}
	for _, f := range res.Findings {
		rules[f.RuleID] = true
	}
	for _, want := range []string{"VIG-POD-001", "VIG-ADM-001", "VIG-RBAC-001", "VIG-PATH-001", "TEAM-001"} {
		if !rules[want] {
			t.Errorf("expected rule %s in findings; got rules %v", want, rules)
		}
	}

	// Verify stdin loading.
	stdinObjs, err := LoadManifests([]string{"-"}, strings.NewReader(manifest))
	if err != nil || len(stdinObjs) != 6 || stdinObjs[0].File != "<stdin>" {
		t.Fatalf("stdin load failed: len=%d err=%v", len(stdinObjs), err)
	}

	// Verify SARIF 2.1.0 output.
	sarifBytes, err := FormatSARIF(res.Findings, res.Locations, "test")
	if err != nil {
		t.Fatal(err)
	}
	var sarif map[string]any
	if err := json.Unmarshal(sarifBytes, &sarif); err != nil {
		t.Fatal(err)
	}
	if sarif["version"] != "2.1.0" {
		t.Fatalf("sarif version = %v, want 2.1.0", sarif["version"])
	}
	if !strings.Contains(string(sarifBytes), `"primaryLocationLineHash"`) || !strings.Contains(string(sarifBytes), `"security-severity"`) {
		t.Fatal("SARIF missing expected fingerprints or security-severity properties")
	}

	// Verify Markdown output with PSS / NSA-CISA mapping.
	md := FormatMarkdown(res.Findings, ReportMeta{
		Scope:       dir,
		ToolVersion: "0.3.0-test",
		Complete:    true,
		Now:         time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC),
		Locations:   res.Locations,
	})
	for _, want := range []string{"# Vigie Security Audit Report", "## PSS & NSA-CISA Mapping", "PSS Baseline", "NSA-CISA §AuthN & AuthZ (RBAC)", "VIG-PATH-001"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown missing %q", want)
		}
	}

	// Verify JSON & table outputs.
	jb, err := FormatJSON(res.Findings, ReportMeta{Scope: dir, Complete: true, Locations: res.Locations})
	if err != nil || !strings.Contains(string(jb), `"fingerprint"`) {
		t.Fatalf("json format failed: err=%v", err)
	}
	tbl := FormatTable(res.Findings, ReportMeta{Scope: dir, Complete: true, Locations: res.Locations})
	if !strings.Contains(tbl, "SEVERITY") || !strings.Contains(tbl, "VIG-ADM-001") {
		t.Fatalf("table format unexpected:\n%s", tbl)
	}
}

func TestBaselineAndFilters(t *testing.T) {
	f1 := security.Finding{RuleID: "VIG-POD-001", Severity: security.SeverityCritical, Title: "Privileged"}
	f1.Target.Kind, f1.Target.Namespace, f1.Target.Name = "pods", "prod", "a"
	f2 := security.Finding{RuleID: "VIG-IMG-001", Severity: security.SeverityMedium, Title: "Latest"}
	f2.Target.Kind, f2.Target.Namespace, f2.Target.Name = "pods", "dev", "b"

	path := filepath.Join(t.TempDir(), "baseline.json")
	if err := SaveBaseline(path, []security.Finding{f1}); err != nil {
		t.Fatal(err)
	}
	b, err := LoadBaseline(path)
	if err != nil {
		t.Fatal(err)
	}
	kept, sup := FilterBaseline([]security.Finding{f1, f2}, b)
	if sup != 1 || len(kept) != 1 || kept[0].RuleID != "VIG-IMG-001" {
		t.Fatalf("baseline filter failed: kept=%+v sup=%d", kept, sup)
	}

	filtered := FilterFindings([]security.Finding{f1, f2}, []string{"VIG-IMG-001"}, []string{"prod"})
	if len(filtered) != 0 {
		t.Fatalf("expected all findings filtered, got %+v", filtered)
	}

	if sev, ok, err := ParseFailOn("high"); err != nil || !ok || sev != security.SeverityHigh {
		t.Fatalf("ParseFailOn(high) = (%v, %v, %v)", sev, ok, err)
	}
	if _, ok, err := ParseFailOn("never"); err != nil || ok {
		t.Fatalf("ParseFailOn(never) = (%v, %v)", ok, err)
	}
	if _, _, err := ParseFailOn("bogus"); err == nil {
		t.Fatal("expected ParseFailOn error")
	}
}
