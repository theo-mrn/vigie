package posture

import (
	"slices"
	"strings"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

// Admission control rule IDs.
const (
	RuleAdmissionFailKubeSystem      = "VIG-ADM-001"
	RuleAdmissionPolicyNotEnforced   = "VIG-ADM-002"
	RuleAdmissionPolicyFailureIgnore = "VIG-ADM-003"
)

func admissionRules() []*rule {
	return []*rule{
		{
			id:      RuleAdmissionFailKubeSystem,
			title:   "Webhook with failurePolicy Fail does not exclude kube-system",
			sev:     security.SeverityHigh,
			applies: isWebhookKind,
			check:   checkWebhookFailKubeSystem,
		},
		{
			id:      RuleAdmissionPolicyNotEnforced,
			title:   "ValidatingAdmissionPolicyBinding is not enforcing Deny",
			sev:     security.SeverityMedium,
			applies: kindIs(kindValidatingAdmissionPolicyBindings),
			check:   checkPolicyBindingNotEnforced,
		},
		{
			id:      RuleAdmissionPolicyFailureIgnore,
			title:   "ValidatingAdmissionPolicy uses failurePolicy Ignore",
			sev:     security.SeverityMedium,
			applies: kindIs(kindValidatingAdmissionPolicies),
			check:   checkPolicyFailureIgnore,
		},
	}
}

func isWebhookKind(k resource.Kind) bool {
	return k.ID() == kindValidatingWebhookConfigurations || k.ID() == kindMutatingWebhookConfigurations
}

func checkWebhookFailKubeSystem(r *rule, k resource.Kind, obj runtime.Object) []security.Finding {
	var ref resource.Ref
	var offenders []string
	var configKind string

	switch o := Typed(k, obj).(type) {
	case *admissionv1.ValidatingWebhookConfiguration:
		ref = resource.Ref{Kind: k.ID(), Name: o.Name, UID: o.UID}
		configKind = "ValidatingWebhookConfiguration"
		for i := range o.Webhooks {
			wh := &o.Webhooks[i]
			if isFailPolicy(wh.FailurePolicy) && webhookMatchesNamespaced(wh.Rules) && !excludesKubeSystem(wh.NamespaceSelector) {
				offenders = append(offenders, wh.Name)
			}
		}
	case *admissionv1.MutatingWebhookConfiguration:
		ref = resource.Ref{Kind: k.ID(), Name: o.Name, UID: o.UID}
		configKind = "MutatingWebhookConfiguration"
		for i := range o.Webhooks {
			wh := &o.Webhooks[i]
			if isFailPolicy(wh.FailurePolicy) && webhookMatchesNamespaced(wh.Rules) && !excludesKubeSystem(wh.NamespaceSelector) {
				offenders = append(offenders, wh.Name)
			}
		}
	default:
		return nil
	}
	if len(offenders) == 0 {
		return nil
	}
	detail := configKind + " " + ref.Name + " has webhook(s) " + quoteList(offenders) +
		" with failurePolicy: Fail (default) that do not exclude kube-system: an outage of the webhook server can lock out critical control-plane workloads."
	fix := "# Exclude kube-system from the webhook namespaceSelector (or set failurePolicy: Ignore if non-critical).\n" +
		"webhooks:\n" +
		"  - name: " + offenders[0] + "\n" +
		"    namespaceSelector:\n" +
		"      matchExpressions:\n" +
		"        - key: kubernetes.io/metadata.name\n" +
		"          operator: NotIn\n" +
		"          values: [kube-system]"
	return []security.Finding{r.finding(ref, r.sev, detail, fix)}
}

func isFailPolicy(fp *admissionv1.FailurePolicyType) bool {
	return fp == nil || *fp == admissionv1.Fail
}

func webhookMatchesNamespaced(rules []admissionv1.RuleWithOperations) bool {
	if len(rules) == 0 {
		return false
	}
	for _, rl := range rules {
		if rl.Scope == nil || *rl.Scope == admissionv1.AllScopes || *rl.Scope == admissionv1.NamespacedScope {
			return true
		}
	}
	return false
}

func excludesKubeSystem(sel *metav1.LabelSelector) bool {
	if sel == nil {
		return false
	}
	if v, ok := sel.MatchLabels["kubernetes.io/metadata.name"]; ok && v != "kube-system" {
		return true
	}
	if v, ok := sel.MatchLabels["name"]; ok && v != "kube-system" {
		return true
	}
	for _, expr := range sel.MatchExpressions {
		if expr.Key != "kubernetes.io/metadata.name" && expr.Key != "name" {
			continue
		}
		switch expr.Operator {
		case metav1.LabelSelectorOpNotIn:
			if slices.Contains(expr.Values, "kube-system") {
				return true
			}
		case metav1.LabelSelectorOpIn:
			if len(expr.Values) > 0 && !slices.Contains(expr.Values, "kube-system") {
				return true
			}
		}
	}
	return false
}

func checkPolicyBindingNotEnforced(r *rule, k resource.Kind, obj runtime.Object) []security.Finding {
	pb, ok := Typed(k, obj).(*admissionv1.ValidatingAdmissionPolicyBinding)
	if !ok {
		return nil
	}
	actions := make([]string, len(pb.Spec.ValidationActions))
	for i, a := range pb.Spec.ValidationActions {
		if a == admissionv1.Deny {
			return nil
		}
		actions[i] = string(a)
	}
	ref := resource.Ref{Kind: k.ID(), Name: pb.Name, UID: pb.UID}
	mode := "no validationActions"
	if len(actions) > 0 {
		mode = "validationActions [" + strings.Join(actions, ", ") + "]"
	}
	detail := "ValidatingAdmissionPolicyBinding " + pb.Name + " (policy " + pb.Spec.PolicyName + ") has " + mode +
		": violations are not blocked at admission time."
	fix := "# Add Deny to enforce the policy (after validating Audit/Warn findings).\n" +
		"spec:\n  validationActions: [Deny]"
	return []security.Finding{r.finding(ref, r.sev, detail, fix)}
}

func checkPolicyFailureIgnore(r *rule, k resource.Kind, obj runtime.Object) []security.Finding {
	p, ok := Typed(k, obj).(*admissionv1.ValidatingAdmissionPolicy)
	if !ok || p.Spec.FailurePolicy == nil || *p.Spec.FailurePolicy != admissionv1.Ignore {
		return nil
	}
	ref := resource.Ref{Kind: k.ID(), Name: p.Name, UID: p.UID}
	detail := "ValidatingAdmissionPolicy " + p.Name + " sets failurePolicy: Ignore: evaluation errors will silently admit non-compliant objects."
	fix := "# Fail closed on policy evaluation errors.\nspec:\n  failurePolicy: Fail"
	return []security.Finding{r.finding(ref, r.sev, detail, fix)}
}
