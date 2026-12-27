package render

import (
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// --- Webhook configurations ---------------------------------------------------

type validatingWebhookRenderer struct{}
type mutatingWebhookRenderer struct{}

// Columns implements Renderer.
func (validatingWebhookRenderer) Columns() []Column { return webhookColumns() }

// Columns implements Renderer.
func (mutatingWebhookRenderer) Columns() []Column { return webhookColumns() }

func webhookColumns() []Column {
	return []Column{
		nameColumn(),
		numColumn("webhooks", "WEBHOOKS", 8),
		column("failure-policy", "FAILURE POLICY", 14, 1),
		column("targets", "TARGETS", 20, 2),
		ageColumn(),
		wideColumn(numColumn("timeout", "TIMEOUT", 7)),
		wideColumn(column("side-effects", "SIDE EFFECTS", 12, 1)),
	}
}

type webhookSummary struct {
	name              string
	failurePolicy     admissionv1.FailurePolicyType
	timeoutSeconds    int32
	sideEffects       admissionv1.SideEffectClass
	matchPolicy       admissionv1.MatchPolicyType
	clientConfig      admissionv1.WebhookClientConfig
	namespaceSelector *metav1.LabelSelector
	objectSelector    *metav1.LabelSelector
	rules             []admissionv1.RuleWithOperations
}

func fromValidatingWebhooks(whs []admissionv1.ValidatingWebhook) []webhookSummary {
	out := make([]webhookSummary, len(whs))
	for i := range whs {
		w := &whs[i]
		fp := admissionv1.Fail
		if w.FailurePolicy != nil {
			fp = *w.FailurePolicy
		}
		to := int32(10)
		if w.TimeoutSeconds != nil {
			to = *w.TimeoutSeconds
		}
		se := admissionv1.SideEffectClassUnknown
		if w.SideEffects != nil {
			se = *w.SideEffects
		}
		mp := admissionv1.Equivalent
		if w.MatchPolicy != nil {
			mp = *w.MatchPolicy
		}
		out[i] = webhookSummary{
			name:              w.Name,
			failurePolicy:     fp,
			timeoutSeconds:    to,
			sideEffects:       se,
			matchPolicy:       mp,
			clientConfig:      w.ClientConfig,
			namespaceSelector: w.NamespaceSelector,
			objectSelector:    w.ObjectSelector,
			rules:             w.Rules,
		}
	}
	return out
}

func fromMutatingWebhooks(whs []admissionv1.MutatingWebhook) []webhookSummary {
	out := make([]webhookSummary, len(whs))
	for i := range whs {
		w := &whs[i]
		fp := admissionv1.Fail
		if w.FailurePolicy != nil {
			fp = *w.FailurePolicy
		}
		to := int32(10)
		if w.TimeoutSeconds != nil {
			to = *w.TimeoutSeconds
		}
		se := admissionv1.SideEffectClassUnknown
		if w.SideEffects != nil {
			se = *w.SideEffects
		}
		mp := admissionv1.Equivalent
		if w.MatchPolicy != nil {
			mp = *w.MatchPolicy
		}
		out[i] = webhookSummary{
			name:              w.Name,
			failurePolicy:     fp,
			timeoutSeconds:    to,
			sideEffects:       se,
			matchPolicy:       mp,
			clientConfig:      w.ClientConfig,
			namespaceSelector: w.NamespaceSelector,
			objectSelector:    w.ObjectSelector,
			rules:             w.Rules,
		}
	}
	return out
}

// Row implements Renderer.
func (validatingWebhookRenderer) Row(obj runtime.Object, now time.Time) Row {
	c, ok := asTyped[admissionv1.ValidatingWebhookConfiguration](obj)
	if !ok {
		return fallbackRow(obj, webhookColumns(), now)
	}
	return webhookRow(&c.ObjectMeta, fromValidatingWebhooks(c.Webhooks), now)
}

// Row implements Renderer.
func (mutatingWebhookRenderer) Row(obj runtime.Object, now time.Time) Row {
	c, ok := asTyped[admissionv1.MutatingWebhookConfiguration](obj)
	if !ok {
		return fallbackRow(obj, webhookColumns(), now)
	}
	return webhookRow(&c.ObjectMeta, fromMutatingWebhooks(c.Webhooks), now)
}

func webhookRow(meta *metav1.ObjectMeta, whs []webhookSummary, now time.Time) Row {
	policies := uniqueWebhookPolicies(whs)
	fpText := strings.Join(policies, ", ")
	fpCell := textOrNone(fpText)
	rowHealth := HealthOK
	hasIgnore := slices.Contains(policies, string(admissionv1.Ignore))
	hasFailNoExcl := false
	for _, w := range whs {
		if w.failurePolicy == admissionv1.Fail && len(w.rules) > 0 && !webhookExcludesKubeSystem(w.namespaceSelector) {
			hasFailNoExcl = true
			break
		}
	}
	if hasIgnore || hasFailNoExcl {
		fpCell.Health = HealthWarn
		rowHealth = HealthWarn
	}

	row := baseRow(meta, 7)
	row.Cells = append(row.Cells,
		Text(meta.Name),
		intCell(len(whs)),
		fpCell,
		textOrNone(formatWebhookTargets(whs)),
		ageCell(row.Created, now),
		textOrNone(formatWebhookTimeouts(whs)),
		textOrNone(formatWebhookSideEffects(whs)),
	)
	row.Health = rowHealth
	return row
}

// Details implements Renderer.
func (validatingWebhookRenderer) Details(obj runtime.Object) Details {
	c, ok := asTyped[admissionv1.ValidatingWebhookConfiguration](obj)
	if !ok {
		return genericDetails(obj)
	}
	return webhookDetails(&c.ObjectMeta, fromValidatingWebhooks(c.Webhooks))
}

// Details implements Renderer.
func (mutatingWebhookRenderer) Details(obj runtime.Object) Details {
	c, ok := asTyped[admissionv1.MutatingWebhookConfiguration](obj)
	if !ok {
		return genericDetails(obj)
	}
	return webhookDetails(&c.ObjectMeta, fromMutatingWebhooks(c.Webhooks))
}

func webhookDetails(meta *metav1.ObjectMeta, whs []webhookSummary) Details {
	var b detailsBuilder
	b.add(metadataSections(meta)...)
	var sum fields
	sum.add("Webhooks", strconv.Itoa(len(whs)))
	if p := uniqueWebhookPolicies(whs); len(p) > 0 {
		sum.add("Failure policies", strings.Join(p, ", "))
	}
	b.section("Summary", sum)

	for _, w := range whs {
		var f fields
		fpHealth := HealthOK
		if w.failurePolicy == admissionv1.Ignore || (w.failurePolicy == admissionv1.Fail && len(w.rules) > 0 && !webhookExcludesKubeSystem(w.namespaceSelector)) {
			fpHealth = HealthWarn
		}
		f.addHealth("Failure policy", string(w.failurePolicy), fpHealth)
		f.add("Timeout", strconv.FormatInt(int64(w.timeoutSeconds), 10)+"s")
		f.add("Side effects", string(w.sideEffects))
		f.add("Match policy", string(w.matchPolicy))
		if svc := w.clientConfig.Service; svc != nil {
			port := int32(443)
			if svc.Port != nil {
				port = *svc.Port
			}
			label := fmt.Sprintf("%s/%s:%d", svc.Namespace, svc.Name, port)
			if svc.Path != nil && *svc.Path != "" {
				label += *svc.Path
			}
			f.addLink("Service", label, ref("services", svc.Namespace, svc.Name))
		} else if w.clientConfig.URL != nil && *w.clientConfig.URL != "" {
			f.addAttr("URL", *w.clientConfig.URL, AttrCode)
		}
		if w.namespaceSelector != nil {
			f.addAttr("Namespace selector", metav1.FormatLabelSelector(w.namespaceSelector), AttrCode)
		}
		if w.objectSelector != nil {
			f.addAttr("Object selector", metav1.FormatLabelSelector(w.objectSelector), AttrCode)
		}
		if len(w.rules) > 0 {
			f.add("Rules", formatWebhookRules(w.rules))
		}
		b.section("Webhook "+w.name, f)
	}
	return b.details()
}

func uniqueWebhookPolicies(whs []webhookSummary) []string {
	var out []string
	for _, w := range whs {
		p := string(w.failurePolicy)
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

func formatWebhookTargets(whs []webhookSummary) string {
	const maxShown = 2
	var targets []string
	for _, w := range whs {
		var t string
		switch {
		case w.clientConfig.Service != nil:
			s := w.clientConfig.Service
			port := int32(443)
			if s.Port != nil {
				port = *s.Port
			}
			t = fmt.Sprintf("%s/%s:%d", s.Namespace, s.Name, port)
		case w.clientConfig.URL != nil && *w.clientConfig.URL != "":
			if u, err := url.Parse(*w.clientConfig.URL); err == nil && u.Host != "" {
				t = u.Host
			} else {
				t = *w.clientConfig.URL
			}
		}
		if t != "" && !slices.Contains(targets, t) {
			targets = append(targets, t)
		}
	}
	if len(targets) <= maxShown {
		return strings.Join(targets, ", ")
	}
	return strings.Join(targets[:maxShown], ", ") + fmt.Sprintf(" (+%d)", len(targets)-maxShown)
}

func formatWebhookTimeouts(whs []webhookSummary) string {
	if len(whs) == 0 {
		return ""
	}
	minT, maxT := whs[0].timeoutSeconds, whs[0].timeoutSeconds
	for _, w := range whs[1:] {
		if w.timeoutSeconds < minT {
			minT = w.timeoutSeconds
		}
		if w.timeoutSeconds > maxT {
			maxT = w.timeoutSeconds
		}
	}
	if minT == maxT {
		return fmt.Sprintf("%ds", minT)
	}
	return fmt.Sprintf("%d-%ds", minT, maxT)
}

func formatWebhookSideEffects(whs []webhookSummary) string {
	var out []string
	for _, w := range whs {
		s := string(w.sideEffects)
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return strings.Join(out, ", ")
}

func formatWebhookRules(rules []admissionv1.RuleWithOperations) string {
	parts := make([]string, 0, len(rules))
	for _, rl := range rules {
		ops := make([]string, len(rl.Operations))
		for i, op := range rl.Operations {
			ops[i] = string(op)
		}
		groups := strings.Join(rl.APIGroups, ",")
		if groups == "" {
			groups = "core"
		}
		parts = append(parts, fmt.Sprintf("%s %s/%s", strings.Join(ops, ","), groups, strings.Join(rl.Resources, ",")))
	}
	return strings.Join(parts, "; ")
}

func webhookExcludesKubeSystem(sel *metav1.LabelSelector) bool {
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

// --- ValidatingAdmissionPolicy ------------------------------------------------

type validatingAdmissionPolicyRenderer struct{}

// Columns implements Renderer.
func (validatingAdmissionPolicyRenderer) Columns() []Column { return vapColumns() }

func vapColumns() []Column {
	return []Column{
		nameColumn(),
		numColumn("validations", "VALIDATIONS", 11),
		column("failure-policy", "FAILURE POLICY", 14, 1),
		column("match", "MATCH", 20, 2),
		ageColumn(),
		wideColumn(column("param-kind", "PARAM KIND", 16, 1)),
		wideColumn(numColumn("generation", "GEN", 5)),
	}
}

// Row implements Renderer.
func (validatingAdmissionPolicyRenderer) Row(obj runtime.Object, now time.Time) Row {
	p, ok := asTyped[admissionv1.ValidatingAdmissionPolicy](obj)
	if !ok {
		return fallbackRow(obj, vapColumns(), now)
	}
	fp := admissionv1.Fail
	if p.Spec.FailurePolicy != nil {
		fp = *p.Spec.FailurePolicy
	}
	fpCell := Text(string(fp))
	rowHealth := HealthOK
	if fp == admissionv1.Ignore {
		fpCell.Health = HealthWarn
		rowHealth = HealthWarn
	}
	paramKind := ""
	if p.Spec.ParamKind != nil {
		paramKind = p.Spec.ParamKind.APIVersion + "/" + p.Spec.ParamKind.Kind
	}
	row := baseRow(&p.ObjectMeta, 7)
	row.Cells = append(row.Cells,
		Text(p.Name),
		intCell(len(p.Spec.Validations)),
		fpCell,
		textOrNone(formatMatchConstraints(p.Spec.MatchConstraints)),
		ageCell(row.Created, now),
		textOrNone(paramKind),
		Text(strconv.FormatInt(p.Generation, 10)),
	)
	row.Health = rowHealth
	return row
}

// Details implements Renderer.
func (validatingAdmissionPolicyRenderer) Details(obj runtime.Object) Details {
	p, ok := asTyped[admissionv1.ValidatingAdmissionPolicy](obj)
	if !ok {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(&p.ObjectMeta)...)
	var spec fields
	fp := admissionv1.Fail
	if p.Spec.FailurePolicy != nil {
		fp = *p.Spec.FailurePolicy
	}
	fpHealth := HealthOK
	if fp == admissionv1.Ignore {
		fpHealth = HealthWarn
	}
	spec.addHealth("Failure policy", string(fp), fpHealth)
	if p.Spec.ParamKind != nil {
		spec.add("Param kind", p.Spec.ParamKind.APIVersion+"/"+p.Spec.ParamKind.Kind)
	}
	if p.Spec.MatchConstraints != nil {
		if m := formatMatchConstraints(p.Spec.MatchConstraints); m != "" {
			spec.add("Match resources", m)
		}
		if p.Spec.MatchConstraints.NamespaceSelector != nil {
			spec.addAttr("Namespace selector", metav1.FormatLabelSelector(p.Spec.MatchConstraints.NamespaceSelector), AttrCode)
		}
	}
	b.section("Policy", spec)

	var vals fields
	for i, v := range p.Spec.Validations {
		msg := v.Message
		if msg == "" {
			msg = v.MessageExpression
		}
		text := v.Expression
		if msg != "" {
			text += " — " + msg
		}
		vals.addAttr("Rule "+strconv.Itoa(i+1), text, AttrCode)
	}
	b.section("Validations", vals)
	return b.details()
}

func formatMatchConstraints(mc *admissionv1.MatchResources) string {
	if mc == nil || len(mc.ResourceRules) == 0 {
		return ""
	}
	parts := make([]string, 0, len(mc.ResourceRules))
	for _, rr := range mc.ResourceRules {
		groups := strings.Join(rr.APIGroups, ",")
		if groups == "" {
			groups = "core"
		}
		res := strings.Join(rr.Resources, ",")
		parts = append(parts, groups+"/"+res)
	}
	return strings.Join(parts, ", ")
}

// --- ValidatingAdmissionPolicyBinding -----------------------------------------

type validatingAdmissionPolicyBindingRenderer struct{}

// Columns implements Renderer.
func (validatingAdmissionPolicyBindingRenderer) Columns() []Column { return vapbColumns() }

func vapbColumns() []Column {
	return []Column{
		nameColumn(),
		column("policy", "POLICY", 20, 2),
		column("actions", "ACTIONS", 14, 1),
		column("match", "MATCH", 18, 2),
		ageColumn(),
		wideColumn(column("param-ref", "PARAM REF", 16, 1)),
	}
}

// Row implements Renderer.
func (validatingAdmissionPolicyBindingRenderer) Row(obj runtime.Object, now time.Time) Row {
	pb, ok := asTyped[admissionv1.ValidatingAdmissionPolicyBinding](obj)
	if !ok {
		return fallbackRow(obj, vapbColumns(), now)
	}
	actions := make([]string, len(pb.Spec.ValidationActions))
	enforced := false
	for i, a := range pb.Spec.ValidationActions {
		actions[i] = string(a)
		if a == admissionv1.Deny {
			enforced = true
		}
	}
	actCell := textOrNone(strings.Join(actions, ", "))
	rowHealth := HealthOK
	if !enforced {
		actCell.Health = HealthWarn
		rowHealth = HealthWarn
	}
	matchText := formatBindingMatch(pb.Spec.MatchResources)
	paramRef := ""
	if pb.Spec.ParamRef != nil {
		if pb.Spec.ParamRef.Namespace != "" {
			paramRef = pb.Spec.ParamRef.Namespace + "/" + pb.Spec.ParamRef.Name
		} else {
			paramRef = pb.Spec.ParamRef.Name
		}
	}
	row := baseRow(&pb.ObjectMeta, 6)
	row.Cells = append(row.Cells,
		Text(pb.Name),
		textOrNone(pb.Spec.PolicyName),
		actCell,
		textOrNone(matchText),
		ageCell(row.Created, now),
		textOrNone(paramRef),
	)
	row.Health = rowHealth
	return row
}

// Details implements Renderer.
func (validatingAdmissionPolicyBindingRenderer) Details(obj runtime.Object) Details {
	pb, ok := asTyped[admissionv1.ValidatingAdmissionPolicyBinding](obj)
	if !ok {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(&pb.ObjectMeta)...)
	var spec fields
	spec.addLink("Policy", pb.Spec.PolicyName, ref("validatingadmissionpolicies.admissionregistration.k8s.io", "", pb.Spec.PolicyName))
	actions := make([]string, len(pb.Spec.ValidationActions))
	enforced := false
	for i, a := range pb.Spec.ValidationActions {
		actions[i] = string(a)
		if a == admissionv1.Deny {
			enforced = true
		}
	}
	actHealth := HealthOK
	if !enforced {
		actHealth = HealthWarn
	}
	spec.addHealth("Validation actions", strings.Join(actions, ", "), actHealth)
	if pb.Spec.ParamRef != nil {
		pr := pb.Spec.ParamRef.Name
		if pb.Spec.ParamRef.Namespace != "" {
			pr = pb.Spec.ParamRef.Namespace + "/" + pr
		}
		if pr != "" {
			spec.add("Param ref", pr)
		}
	}
	if pb.Spec.MatchResources != nil {
		if pb.Spec.MatchResources.NamespaceSelector != nil {
			spec.addAttr("Namespace selector", metav1.FormatLabelSelector(pb.Spec.MatchResources.NamespaceSelector), AttrCode)
		}
		if pb.Spec.MatchResources.ObjectSelector != nil {
			spec.addAttr("Object selector", metav1.FormatLabelSelector(pb.Spec.MatchResources.ObjectSelector), AttrCode)
		}
	}
	b.section("Binding", spec)
	return b.details()
}

func formatBindingMatch(mc *admissionv1.MatchResources) string {
	if mc == nil {
		return "all"
	}
	var parts []string
	if mc.NamespaceSelector != nil {
		parts = append(parts, "ns:"+metav1.FormatLabelSelector(mc.NamespaceSelector))
	}
	if mc.ObjectSelector != nil {
		parts = append(parts, "obj:"+metav1.FormatLabelSelector(mc.ObjectSelector))
	}
	if len(parts) == 0 {
		return "all"
	}
	return strings.Join(parts, " ")
}
