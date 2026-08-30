//go:build integration

package engine

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/core/security/posture"
	"github.com/theo-mrn/vigie/internal/core/security/rbac"
)

// TestIntegrationSecurity checks the security layer against the kind
// cluster seeded from testdata/e2e/seed.yaml.
func TestIntegrationSecurity(t *testing.T) {
	eng, err := New(Options{Context: kindContext, Security: SecurityOptions{
		Trivy: TrivyOptions{Enabled: "false", CacheDir: filepath.Join(t.TempDir(), "trivy")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	poll := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(60 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	var rep SecurityReport
	poll("synced overview of payments", func() bool { rep = eng.SecurityOverview("payments"); return rep.Synced })
	critical := func(rule string) bool {
		return slices.ContainsFunc(rep.Findings, func(f security.Finding) bool {
			return f.RuleID == rule && f.Severity == security.SeverityCritical && f.Target.Kind == "deployments.apps" && f.Target.Name == "risky"
		})
	}
	if !critical(posture.RulePrivileged) || !critical(posture.RuleDangerousCaps) {
		t.Fatalf("overview misses critical findings on risky: %d findings, %+v", len(rep.Findings), rep.Summary)
	}
	if slices.ContainsFunc(rep.Findings, func(f security.Finding) bool {
		return f.RuleID == posture.RulePrivileged && f.Target.Kind == "pods" && strings.HasPrefix(f.Target.Name, "risky-")
	}) {
		t.Error("risky pod findings not deduplicated on the deployment")
	}
	if !slices.ContainsFunc(rep.Findings, func(f security.Finding) bool {
		return f.RuleID == posture.RuleNodePort && f.Target.Name == "api-public"
	}) {
		t.Error("NodePort service finding missing")
	}

	sa := resource.Ref{Kind: "serviceaccounts", Namespace: "tooling", Name: "deployer"}
	poll("VIG-RBAC-001 on tooling/deployer", func() bool {
		return slices.ContainsFunc(eng.Findings(sa), func(f security.Finding) bool { return f.RuleID == rbac.RuleWildcard })
	})
	who, err := eng.WhoCan(rbac.Request{Verb: "get", Resource: "secrets", Namespace: "payments"})
	if err != nil || !slices.ContainsFunc(who, func(s rbac.SubjectAccess) bool { return s.Subject == rbac.ServiceAccount("tooling", "deployer") }) {
		t.Fatalf("who can get secrets in payments = %+v %v", who, err)
	}
	perms, err := eng.SubjectPermissions(rbac.ServiceAccount("tooling", "deployer"))
	if err != nil || len(perms.Grants) == 0 {
		t.Fatalf("deployer permissions = %+v %v", perms, err)
	}
	m, err := eng.MyPermissions(t.Context(), "payments")
	if err != nil || !m.Allows(rbac.Request{Verb: "list", Resource: "pods", Namespace: "payments"}) {
		t.Fatalf("my permissions = %+v %v", m, err)
	}

	q := Query{Kind: resource.Pods, Namespace: "payments"}
	pods := waitSnap(t, eng, q, func(s Snapshot) bool { return s.Synced && len(s.Rows) >= 5 && !hasPending(s) })
	col := slices.IndexFunc(pods.Columns, func(c render.Column) bool { return c.ID == SecurityColumnID })
	if col < 0 {
		t.Fatal("no SEC column on pods")
	}
	for _, r := range pods.Rows {
		c := r.Cells[col]
		if c.Text == "" {
			t.Errorf("pod %s: empty SEC cell", r.Name)
		}
		if strings.HasPrefix(r.Name, "risky-") && !strings.Contains(c.Text, "C") {
			t.Errorf("risky pod SEC cell = %q", c.Text)
		}
	}
}
