package security_test

import (
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/core/security/internal/fixture"
	"github.com/theo-mrn/vigie/internal/core/security/posture"
	"github.com/theo-mrn/vigie/internal/core/security/rbac"
)

// TestSeed checks the findings of the e2e seed (testdata/e2e/seed.yaml), the
// cluster shown in demos and used by `make kind-up`.
func TestSeed(t *testing.T) {
	objs := fixture.Load(t, "testdata/e2e/seed.yaml")

	reg := security.NewRuleRegistry()
	opts := posture.Options{NetworkPolicies: posture.NetworkPolicyListerFunc(
		func(string) ([]*networkingv1.NetworkPolicy, error) { return nil, nil })}
	if err := reg.Register(posture.DefaultRules(opts)...); err != nil {
		t.Fatal(err)
	}
	ev := security.NewEvaluator(reg, security.WithNormalizer(posture.Typed))

	findings := map[string][]security.Finding{}
	byKey := map[string]fixture.Object{}
	var rbacObjs []runtime.Object
	for _, o := range objs {
		m, err := meta.Accessor(o.Obj)
		if err != nil {
			t.Fatal(err)
		}
		key := o.Kind.ID() + "/" + m.GetName()
		byKey[key] = o
		findings[key] = ev.Evaluate(o.Kind, o.Obj)
		rbacObjs = append(rbacObjs, o.Obj)
	}
	has := func(fs []security.Finding, id string, sev security.Severity) bool {
		for _, f := range fs {
			if f.RuleID == id && f.Severity == sev {
				return true
			}
		}
		return false
	}

	t.Run("risky is privileged with high and critical findings", func(t *testing.T) {
		o := byKey["deployments.apps/risky"]
		if l, _, _ := posture.LevelOf(o.Kind, o.Obj); l != posture.LevelPrivileged {
			t.Fatalf("level = %v", l)
		}
		fs := findings["deployments.apps/risky"]
		for _, want := range []struct {
			id  string
			sev security.Severity
		}{
			{posture.RulePrivileged, security.SeverityCritical},
			{posture.RuleHostNetwork, security.SeverityHigh},
			{posture.RuleDangerousCaps, security.SeverityCritical},
			{posture.RuleHostPath, security.SeverityMedium},
			{posture.RuleMutableTag, security.SeverityMedium},
			{posture.RulePSSBaseline, security.SeverityHigh},
		} {
			if !has(fs, want.id, want.sev) {
				t.Errorf("missing %s (%v)", want.id, want.sev)
			}
		}
		s := security.Summarize(fs)
		if s.AtLeast(security.SeverityHigh) < 4 {
			t.Errorf("summary = %s", s.Badge())
		}
		if fs[0].Severity != security.SeverityCritical || fs[0].Target.Kind != "deployments.apps" || fs[0].Target.Name != "risky" {
			t.Errorf("first finding = %+v", fs[0])
		}
	})

	t.Run("api is baseline without high findings", func(t *testing.T) {
		o := byKey["deployments.apps/api"]
		if l, _, _ := posture.LevelOf(o.Kind, o.Obj); l != posture.LevelBaseline {
			t.Fatalf("level = %v", l)
		}
		fs := findings["deployments.apps/api"]
		if h, _ := security.HighestSeverity(fs); h >= security.SeverityHigh {
			t.Errorf("api has %v findings: %+v", h, security.FilterMinSeverity(fs, security.SeverityHigh))
		}
		if !has(fs, posture.RulePSSRestricted, security.SeverityInfo) {
			t.Error("api should report it is not restricted")
		}
	})

	t.Run("api-public NodePort", func(t *testing.T) {
		if !has(findings["services/api-public"], posture.RuleNodePort, security.SeverityMedium) {
			t.Errorf("findings = %+v", findings["services/api-public"])
		}
		if len(findings["services/api"]) != 0 {
			t.Errorf("ClusterIP service flagged: %+v", findings["services/api"])
		}
	})

	t.Run("namespaces without NetworkPolicy", func(t *testing.T) {
		if !has(findings["namespaces/payments"], posture.RuleNoNetworkPolicy, security.SeverityMedium) {
			t.Error("payments has no NetworkPolicy")
		}
	})

	t.Run("deployer bound to cluster-admin", func(t *testing.T) {
		snap, err := rbac.SnapshotFromObjects(rbacObjs...)
		if err != nil {
			t.Fatal(err)
		}
		a := rbac.NewAnalyzer(snap, rbac.Options{})
		providers := security.NewProviderRegistry()
		if err := providers.Register(rbac.NewProvider(a)); err != nil {
			t.Fatal(err)
		}
		sa := resource.Ref{Kind: resource.ServiceAccounts.ID(), Namespace: "tooling", Name: "deployer"}
		fs := providers.Findings(sa)
		if len(fs) == 0 || fs[0].RuleID != rbac.RuleWildcard || fs[0].Severity != security.SeverityCritical ||
			fs[0].Target.Name != "deployer-admin" || fs[0].Source != security.SourceRBAC {
			t.Fatalf("findings = %+v", fs)
		}
		got, err := a.WhoCan(rbac.Request{Verb: "get", Resource: "secrets", Namespace: "payments"})
		if err != nil || len(got) != 1 || got[0].Subject != rbac.ServiceAccount("tooling", "deployer") {
			t.Fatalf("who can get secrets in payments: %+v %v", got, err)
		}
	})
}
