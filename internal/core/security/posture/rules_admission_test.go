package posture

import (
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	vres "github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

func TestAdmissionRules(t *testing.T) {
	failRule := ruleByID(t, Options{}, RuleAdmissionFailKubeSystem)
	vwc := &admissionv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "risky-vwc"},
		Webhooks: []admissionv1.ValidatingWebhook{{
			Name: "check.example.com",
			Rules: []admissionv1.RuleWithOperations{{
				Operations: []admissionv1.OperationType{admissionv1.Create},
				Rule:       admissionv1.Rule{APIGroups: []string{""}, Resources: []string{"pods"}},
			}},
		}},
	}
	fs := failRule.Check(vres.ValidatingWebhookConfigurations, vwc)
	if len(fs) != 1 || fs[0].Severity != security.SeverityHigh {
		t.Fatalf("expected 1 high finding for default Fail policy without kube-system exclusion, got %+v", fs)
	}

	// Unstructured input is normalized cleanly.
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(vwc)
	if err != nil {
		t.Fatal(err)
	}
	if ufs := failRule.Check(vres.ValidatingWebhookConfigurations, &unstructured.Unstructured{Object: m}); len(ufs) != 1 {
		t.Fatalf("expected 1 finding on unstructured vwc, got %+v", ufs)
	}

	// Excluding kube-system clears the finding.
	vwc.Webhooks[0].NamespaceSelector = &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: "kubernetes.io/metadata.name", Operator: metav1.LabelSelectorOpNotIn, Values: []string{"kube-system"},
		}},
	}
	if fs := failRule.Check(vres.ValidatingWebhookConfigurations, vwc); len(fs) != 0 {
		t.Fatalf("expected 0 findings when kube-system excluded, got %+v", fs)
	}

	// MatchLabels on metadata.name != kube-system also excludes kube-system.
	mwc := &admissionv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "scoped-mwc"},
		Webhooks: []admissionv1.MutatingWebhook{{
			Name:              "inject.example.com",
			FailurePolicy:     ptr.To(admissionv1.Fail),
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "payments"}},
			Rules: []admissionv1.RuleWithOperations{{
				Rule: admissionv1.Rule{APIGroups: []string{""}, Resources: []string{"pods"}},
			}},
		}},
	}
	if fs := failRule.Check(vres.MutatingWebhookConfigurations, mwc); len(fs) != 0 {
		t.Fatalf("expected 0 findings for matchLabels != kube-system, got %+v", fs)
	}

	// Cluster-scoped-only webhook is skipped.
	clusterScope := admissionv1.ClusterScope
	mwc.Webhooks[0].NamespaceSelector = nil
	mwc.Webhooks[0].Rules[0].Scope = &clusterScope
	if fs := failRule.Check(vres.MutatingWebhookConfigurations, mwc); len(fs) != 0 {
		t.Fatalf("expected 0 findings for cluster-scoped webhook, got %+v", fs)
	}

	// ValidatingAdmissionPolicyBinding without Deny.
	bindRule := ruleByID(t, Options{}, RuleAdmissionPolicyNotEnforced)
	pb := &admissionv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "audit-only"},
		Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        "no-latest",
			ValidationActions: []admissionv1.ValidationAction{admissionv1.Audit, admissionv1.Warn},
		},
	}
	if fs := bindRule.Check(vres.ValidatingAdmissionPolicyBindings, pb); len(fs) != 1 || fs[0].Severity != security.SeverityMedium {
		t.Fatalf("expected 1 medium finding for Audit/Warn binding, got %+v", fs)
	}
	pb.Spec.ValidationActions = []admissionv1.ValidationAction{admissionv1.Deny}
	if fs := bindRule.Check(vres.ValidatingAdmissionPolicyBindings, pb); len(fs) != 0 {
		t.Fatalf("expected 0 findings with Deny, got %+v", fs)
	}

	// ValidatingAdmissionPolicy with failurePolicy: Ignore.
	ignoreRule := ruleByID(t, Options{}, RuleAdmissionPolicyFailureIgnore)
	vap := &admissionv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "lenient"},
		Spec:       admissionv1.ValidatingAdmissionPolicySpec{FailurePolicy: ptr.To(admissionv1.Ignore)},
	}
	if fs := ignoreRule.Check(vres.ValidatingAdmissionPolicies, vap); len(fs) != 1 || fs[0].Severity != security.SeverityMedium {
		t.Fatalf("expected 1 medium finding for failurePolicy Ignore, got %+v", fs)
	}
	vap.Spec.FailurePolicy = ptr.To(admissionv1.Fail)
	if fs := ignoreRule.Check(vres.ValidatingAdmissionPolicies, vap); len(fs) != 0 {
		t.Fatalf("expected 0 findings for failurePolicy Fail, got %+v", fs)
	}
}
