package render

import (
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestAdmissionRenderersRegistered(t *testing.T) {
	reg := NewRegistry()
	for _, k := range []resource.Kind{
		resource.ValidatingWebhookConfigurations,
		resource.MutatingWebhookConfigurations,
		resource.ValidatingAdmissionPolicies,
		resource.ValidatingAdmissionPolicyBindings,
	} {
		if !reg.HasDedicated(k.ID()) {
			t.Errorf("expected dedicated renderer for %s", k.ID())
		}
	}
}

func TestWebhookRendererRowAndDetails(t *testing.T) {
	vwc := &admissionv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "gatekeeper", CreationTimestamp: metav1.NewTime(testNow.Add(-2 * 3600e9))},
		Webhooks: []admissionv1.ValidatingWebhook{
			{
				Name:           "check.example.com",
				FailurePolicy:  ptr.To(admissionv1.Fail),
				TimeoutSeconds: ptr.To(int32(5)),
				SideEffects:    ptr.To(admissionv1.SideEffectClassNone),
				ClientConfig: admissionv1.WebhookClientConfig{
					Service: &admissionv1.ServiceReference{Namespace: "gatekeeper", Name: "webhook", Port: ptr.To(int32(8443))},
				},
				Rules: []admissionv1.RuleWithOperations{{
					Operations: []admissionv1.OperationType{admissionv1.Create},
					Rule:       admissionv1.Rule{APIGroups: []string{""}, Resources: []string{"pods"}},
				}},
			},
		},
	}
	r := validatingWebhookRenderer{}
	row := r.Row(vwc, testNow)
	if row.Health != HealthWarn {
		t.Fatalf("expected HealthWarn when Fail does not exclude kube-system, got %v", row.Health)
	}
	if got := row.Cells[2].Text; got != "Fail" {
		t.Fatalf("policy = %q, want Fail", got)
	}
	if got := row.Cells[3].Text; got != "gatekeeper/webhook:8443" {
		t.Fatalf("target = %q", got)
	}
	if got := row.Cells[5].Text; got != "5s" {
		t.Fatalf("timeout = %q", got)
	}
	d := r.Details(vwc)
	if len(d.Sections) < 2 {
		t.Fatalf("expected summary + webhook section, got %d", len(d.Sections))
	}

	// Unstructured conversion works identically.
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(vwc)
	if err != nil {
		t.Fatal(err)
	}
	u := &unstructured.Unstructured{Object: m}
	if urow := r.Row(u, testNow); urow.Cells[3].Text != "gatekeeper/webhook:8443" {
		t.Fatalf("unstructured target = %q", urow.Cells[3].Text)
	}

	// Excluding kube-system makes the webhook HealthOK.
	vwc.Webhooks[0].NamespaceSelector = &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: "kubernetes.io/metadata.name", Operator: metav1.LabelSelectorOpNotIn, Values: []string{"kube-system"},
		}},
	}
	if okRow := r.Row(vwc, testNow); okRow.Health != HealthOK {
		t.Fatalf("expected HealthOK when kube-system excluded, got %v", okRow.Health)
	}
}

func TestValidatingAdmissionPolicyRenderers(t *testing.T) {
	vap := &admissionv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "no-latest", Generation: 2},
		Spec: admissionv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: ptr.To(admissionv1.Ignore),
			MatchConstraints: &admissionv1.MatchResources{
				ResourceRules: []admissionv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionv1.RuleWithOperations{
						Rule: admissionv1.Rule{APIGroups: []string{"apps"}, Resources: []string{"deployments"}},
					},
				}},
			},
			Validations: []admissionv1.Validation{{Expression: "true", Message: "ok"}},
		},
	}
	vr := validatingAdmissionPolicyRenderer{}
	vrow := vr.Row(vap, testNow)
	if vrow.Health != HealthWarn || vrow.Cells[2].Text != "Ignore" {
		t.Fatalf("unexpected vap row: health=%v cells=%+v", vrow.Health, vrow.Cells)
	}
	if vd := vr.Details(vap); len(vd.Sections) < 2 {
		t.Fatalf("expected policy + validations sections, got %d", len(vd.Sections))
	}

	pb := &admissionv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "no-latest-audit"},
		Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        "no-latest",
			ValidationActions: []admissionv1.ValidationAction{admissionv1.Audit, admissionv1.Warn},
		},
	}
	br := validatingAdmissionPolicyBindingRenderer{}
	brow := br.Row(pb, testNow)
	if brow.Health != HealthWarn || brow.Cells[2].Text != "Audit, Warn" {
		t.Fatalf("unexpected vapb row: health=%v cells=%+v", brow.Health, brow.Cells)
	}
	pb.Spec.ValidationActions = []admissionv1.ValidationAction{admissionv1.Deny}
	if okRow := br.Row(pb, testNow); okRow.Health != HealthOK {
		t.Fatalf("expected HealthOK with Deny, got %v", okRow.Health)
	}
}
