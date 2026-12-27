package render

import (
	"strconv"
	"strings"
	"time"

	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	k8sresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// --- HorizontalPodAutoscalers ------------------------------------------------

type hpaRenderer struct{}

// Columns implements Renderer.
func (hpaRenderer) Columns() []Column { return hpaColumns() }

func hpaColumns() []Column {
	return []Column{
		nameColumn(),
		column("reference", "REFERENCE", 15, 2),
		column("targets", "TARGETS", 15, 2),
		numColumn("minpods", "MINPODS", 7),
		numColumn("maxpods", "MAXPODS", 7),
		numColumn("replicas", "REPLICAS", 8),
		ageColumn(),
	}
}

func hpaHealth(h *autoscalingv2.HorizontalPodAutoscaler) Health {
	limited := false
	for i := range h.Status.Conditions {
		c := &h.Status.Conditions[i]
		switch {
		case c.Type == autoscalingv2.ScalingActive && c.Status == corev1.ConditionFalse && c.Reason != "ScalingDisabled":
			return HealthBad
		case c.Type == autoscalingv2.ScalingLimited && c.Status == corev1.ConditionTrue:
			limited = true
		}
	}
	if limited {
		return HealthWarn
	}
	if h.Spec.MaxReplicas > 0 && h.Status.CurrentReplicas >= h.Spec.MaxReplicas && h.Status.DesiredReplicas >= h.Spec.MaxReplicas {
		return HealthWarn
	}
	return HealthOK
}

// Row implements Renderer.
func (hpaRenderer) Row(obj runtime.Object, now time.Time) Row {
	h, ok := asTyped[autoscalingv2.HorizontalPodAutoscaler](obj)
	if !ok {
		return fallbackRow(obj, hpaColumns(), now)
	}
	refText := h.Spec.ScaleTargetRef.Kind + "/" + h.Spec.ScaleTargetRef.Name
	targets := formatHPAMetrics(h.Spec.Metrics, h.Status.CurrentMetrics)
	row := baseRow(&h.ObjectMeta, 7)
	row.Cells = append(row.Cells,
		Text(h.Name),
		textOrNone(refText),
		textOrNone(targets),
		int32Cell(int32PtrValue(h.Spec.MinReplicas, 1)),
		int32Cell(h.Spec.MaxReplicas),
		int32Cell(h.Status.CurrentReplicas),
		ageCell(row.Created, now),
	)
	row.Health = hpaHealth(h)
	return row
}

// Details implements Renderer.
func (hpaRenderer) Details(obj runtime.Object) Details {
	h, ok := asTyped[autoscalingv2.HorizontalPodAutoscaler](obj)
	if !ok {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(&h.ObjectMeta)...)

	var spec fields
	tref := h.Spec.ScaleTargetRef
	spec.addLink("Target", tref.Kind+"/"+tref.Name, ref(kindIDFor(tref.APIVersion, tref.Kind), h.Namespace, tref.Name))
	spec.add("Min replicas", strconv.FormatInt(int64(int32PtrValue(h.Spec.MinReplicas, 1)), 10))
	spec.add("Max replicas", strconv.FormatInt(int64(h.Spec.MaxReplicas), 10))
	b.section("Spec", spec)

	var status fields
	status.add("Current replicas", strconv.FormatInt(int64(h.Status.CurrentReplicas), 10))
	status.add("Desired replicas", strconv.FormatInt(int64(h.Status.DesiredReplicas), 10))
	status.add("Last scale time", formatMetaTime(h.Status.LastScaleTime))
	if h.Status.ObservedGeneration != nil {
		status.addAttr("Observed generation", strconv.FormatInt(*h.Status.ObservedGeneration, 10), AttrMuted)
	}
	b.section("Replicas", status)

	var metrics fields
	for i := range h.Spec.Metrics {
		label, val := formatHPAMetric(&h.Spec.Metrics[i], matchHPACurrentMetric(&h.Spec.Metrics[i], h.Status.CurrentMetrics, i))
		metrics.add(label, val)
	}
	b.section("Metrics", metrics)

	conds := make([]cond, 0, len(h.Status.Conditions))
	for _, c := range h.Status.Conditions {
		conds = append(conds, cond{string(c.Type), string(c.Status), c.Reason, c.Message})
	}
	b.add(conditionsSection(conds))
	return b.details()
}

func formatHPAMetrics(specs []autoscalingv2.MetricSpec, currents []autoscalingv2.MetricStatus) string {
	if len(specs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(specs))
	for i := range specs {
		label, val := formatHPAMetric(&specs[i], matchHPACurrentMetric(&specs[i], currents, i))
		if label != "" {
			parts = append(parts, label+": "+val)
		} else {
			parts = append(parts, val)
		}
	}
	return strings.Join(parts, ", ")
}

func matchHPACurrentMetric(spec *autoscalingv2.MetricSpec, currents []autoscalingv2.MetricStatus, idx int) *autoscalingv2.MetricStatus {
	if idx < len(currents) && currents[idx].Type == spec.Type {
		return &currents[idx]
	}
	for i := range currents {
		cur := &currents[i]
		if cur.Type != spec.Type {
			continue
		}
		switch spec.Type {
		case autoscalingv2.ResourceMetricSourceType:
			if spec.Resource != nil && cur.Resource != nil && spec.Resource.Name == cur.Resource.Name {
				return cur
			}
		case autoscalingv2.ContainerResourceMetricSourceType:
			if spec.ContainerResource != nil && cur.ContainerResource != nil &&
				spec.ContainerResource.Name == cur.ContainerResource.Name &&
				spec.ContainerResource.Container == cur.ContainerResource.Container {
				return cur
			}
		case autoscalingv2.PodsMetricSourceType:
			if spec.Pods != nil && cur.Pods != nil && spec.Pods.Metric.Name == cur.Pods.Metric.Name {
				return cur
			}
		case autoscalingv2.ObjectMetricSourceType:
			if spec.Object != nil && cur.Object != nil && spec.Object.Metric.Name == cur.Object.Metric.Name {
				return cur
			}
		case autoscalingv2.ExternalMetricSourceType:
			if spec.External != nil && cur.External != nil && spec.External.Metric.Name == cur.External.Metric.Name {
				return cur
			}
		}
	}
	return nil
}

func formatHPAMetric(spec *autoscalingv2.MetricSpec, cur *autoscalingv2.MetricStatus) (label, value string) {
	switch spec.Type {
	case autoscalingv2.ResourceMetricSourceType:
		if spec.Resource == nil {
			return "resource", "<unknown>"
		}
		var cv *autoscalingv2.MetricValueStatus
		if cur != nil && cur.Resource != nil {
			cv = &cur.Resource.Current
		}
		return string(spec.Resource.Name), formatHPATarget(cv, &spec.Resource.Target)
	case autoscalingv2.ContainerResourceMetricSourceType:
		if spec.ContainerResource == nil {
			return "container", "<unknown>"
		}
		var cv *autoscalingv2.MetricValueStatus
		if cur != nil && cur.ContainerResource != nil {
			cv = &cur.ContainerResource.Current
		}
		return string(spec.ContainerResource.Name) + "(" + spec.ContainerResource.Container + ")",
			formatHPATarget(cv, &spec.ContainerResource.Target)
	case autoscalingv2.PodsMetricSourceType:
		if spec.Pods == nil {
			return "pods", "<unknown>"
		}
		var cv *autoscalingv2.MetricValueStatus
		if cur != nil && cur.Pods != nil {
			cv = &cur.Pods.Current
		}
		return spec.Pods.Metric.Name, formatHPATarget(cv, &spec.Pods.Target)
	case autoscalingv2.ObjectMetricSourceType:
		if spec.Object == nil {
			return "object", "<unknown>"
		}
		var cv *autoscalingv2.MetricValueStatus
		if cur != nil && cur.Object != nil {
			cv = &cur.Object.Current
		}
		return spec.Object.Metric.Name, formatHPATarget(cv, &spec.Object.Target)
	case autoscalingv2.ExternalMetricSourceType:
		if spec.External == nil {
			return "external", "<unknown>"
		}
		var cv *autoscalingv2.MetricValueStatus
		if cur != nil && cur.External != nil {
			cv = &cur.External.Current
		}
		return spec.External.Metric.Name, formatHPATarget(cv, &spec.External.Target)
	default:
		return string(spec.Type), "<unknown>"
	}
}

func formatHPATarget(cur *autoscalingv2.MetricValueStatus, target *autoscalingv2.MetricTarget) string {
	if target == nil {
		return "<unknown>"
	}
	switch target.Type {
	case autoscalingv2.UtilizationMetricType:
		tgt := "<unknown>"
		if target.AverageUtilization != nil {
			tgt = strconv.FormatInt(int64(*target.AverageUtilization), 10) + "%"
		}
		val := "<unknown>"
		if cur != nil && cur.AverageUtilization != nil {
			val = strconv.FormatInt(int64(*cur.AverageUtilization), 10) + "%"
		}
		return val + "/" + tgt
	case autoscalingv2.AverageValueMetricType:
		tgt := "<unknown>"
		if target.AverageValue != nil {
			tgt = target.AverageValue.String()
		}
		val := "<unknown>"
		if cur != nil && cur.AverageValue != nil {
			val = cur.AverageValue.String()
		}
		return val + "/" + tgt
	case autoscalingv2.ValueMetricType:
		tgt := "<unknown>"
		if target.Value != nil {
			tgt = target.Value.String()
		}
		val := "<unknown>"
		if cur != nil && cur.Value != nil {
			val = cur.Value.String()
		}
		return val + "/" + tgt
	default:
		return "<unknown>"
	}
}

// --- PodDisruptionBudgets ----------------------------------------------------

type pdbRenderer struct{}

// Columns implements Renderer.
func (pdbRenderer) Columns() []Column { return pdbColumns() }

func pdbColumns() []Column {
	return []Column{
		nameColumn(),
		numColumn("min-available", "MIN AVAILABLE", 13),
		numColumn("max-unavailable", "MAX UNAVAILABLE", 15),
		numColumn("allowed", "ALLOWED", 7),
		numColumn("healthy", "HEALTHY", 7),
		ageColumn(),
	}
}

func pdbHealth(p *policyv1.PodDisruptionBudget) Health {
	for i := range p.Status.Conditions {
		c := &p.Status.Conditions[i]
		if (c.Type == policyv1.DisruptionAllowedCondition && c.Reason == policyv1.SyncFailedReason) ||
			(c.Type == "SyncFailed" && c.Status == metav1.ConditionTrue) {
			return HealthBad
		}
	}
	if p.Status.ExpectedPods > 0 && p.Status.DisruptionsAllowed == 0 {
		return HealthWarn
	}
	return HealthOK
}

// Row implements Renderer.
func (pdbRenderer) Row(obj runtime.Object, now time.Time) Row {
	p, ok := asTyped[policyv1.PodDisruptionBudget](obj)
	if !ok {
		return fallbackRow(obj, pdbColumns(), now)
	}
	allowed := int32Cell(p.Status.DisruptionsAllowed)
	if p.Status.ExpectedPods > 0 && p.Status.DisruptionsAllowed == 0 {
		allowed.Health = HealthWarn
	}
	row := baseRow(&p.ObjectMeta, 6)
	row.Cells = append(row.Cells,
		Text(p.Name),
		intOrStringCell(p.Spec.MinAvailable),
		intOrStringCell(p.Spec.MaxUnavailable),
		allowed,
		Text(ratio32(p.Status.CurrentHealthy, p.Status.DesiredHealthy)),
		ageCell(row.Created, now),
	)
	row.Health = pdbHealth(p)
	return row
}

// Details implements Renderer.
func (pdbRenderer) Details(obj runtime.Object) Details {
	p, ok := asTyped[policyv1.PodDisruptionBudget](obj)
	if !ok {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(&p.ObjectMeta)...)

	var spec fields
	if p.Spec.Selector != nil {
		spec.addAttr("Selector", metav1.FormatLabelSelector(p.Spec.Selector), AttrCode)
	}
	if p.Spec.MinAvailable != nil {
		spec.add("Min available", p.Spec.MinAvailable.String())
	}
	if p.Spec.MaxUnavailable != nil {
		spec.add("Max unavailable", p.Spec.MaxUnavailable.String())
	}
	if p.Spec.UnhealthyPodEvictionPolicy != nil {
		spec.add("Unhealthy pod eviction", string(*p.Spec.UnhealthyPodEvictionPolicy))
	}
	b.section("Budget", spec)

	var status fields
	allowedHealth := HealthOK
	if p.Status.ExpectedPods > 0 && p.Status.DisruptionsAllowed == 0 {
		allowedHealth = HealthWarn
	}
	status.addHealth("Disruptions allowed", strconv.FormatInt(int64(p.Status.DisruptionsAllowed), 10), allowedHealth)
	status.add("Current healthy", strconv.FormatInt(int64(p.Status.CurrentHealthy), 10))
	status.add("Desired healthy", strconv.FormatInt(int64(p.Status.DesiredHealthy), 10))
	status.add("Expected pods", strconv.FormatInt(int64(p.Status.ExpectedPods), 10))
	if p.Status.ObservedGeneration > 0 {
		status.addAttr("Observed generation", strconv.FormatInt(p.Status.ObservedGeneration, 10), AttrMuted)
	}
	b.section("Status", status)

	conds := make([]cond, 0, len(p.Status.Conditions))
	for _, c := range p.Status.Conditions {
		conds = append(conds, cond{c.Type, string(c.Status), c.Reason, c.Message})
	}
	b.add(conditionsSection(conds))
	return b.details()
}

func intOrStringCell(v *intstr.IntOrString) Cell {
	if v == nil {
		return noneCell()
	}
	return Text(v.String())
}

// --- VerticalPodAutoscalers (unstructured CRD) -------------------------------

type vpaRenderer struct{}

// Columns implements Renderer.
func (vpaRenderer) Columns() []Column { return vpaColumns() }

func vpaColumns() []Column {
	return []Column{
		nameColumn(),
		column("target", "TARGET", 15, 2),
		column("mode", "MODE", 8, 0),
		column("cpu", "CPU", 8, 0),
		column("mem", "MEM", 8, 0),
		column("provided", "PROVIDED", 8, 0),
		ageColumn(),
	}
}

func vpaHealth(conds []cond) Health {
	provided := false
	for _, c := range conds {
		switch c.Type {
		case "NoPodsMatched", "ConfigUnsupported", "ConfigDeprecated", "LowConfidence":
			if c.Status == "True" {
				return HealthWarn
			}
		case "RecommendationProvided":
			if c.Status == "True" {
				provided = true
			}
		}
	}
	if provided {
		return HealthOK
	}
	return HealthUnknown
}

func readConds(obj map[string]any) []cond {
	raw, _, _ := unstructured.NestedSlice(obj, "status", "conditions")
	out := make([]cond, 0, len(raw))
	for _, x := range raw {
		cm, ok := x.(map[string]any)
		if !ok {
			continue
		}
		t, _ := cm["type"].(string)
		s, _ := cm["status"].(string)
		r, _ := cm["reason"].(string)
		m, _ := cm["message"].(string)
		out = append(out, cond{Type: t, Status: s, Reason: r, Message: m})
	}
	return out
}

// Row implements Renderer.
func (vpaRenderer) Row(obj runtime.Object, now time.Time) Row {
	content, ok := unstructuredContent(obj)
	m, okm := accessor(obj)
	if !ok || !okm {
		return fallbackRow(obj, vpaColumns(), now)
	}
	tKind, _, _ := unstructured.NestedString(content, "spec", "targetRef", "kind")
	tName, _, _ := unstructured.NestedString(content, "spec", "targetRef", "name")
	target := ""
	if tKind != "" || tName != "" {
		target = tKind + "/" + tName
	}
	mode, _, _ := unstructured.NestedString(content, "spec", "updatePolicy", "updateMode")
	recs, _, _ := unstructured.NestedSlice(content, "status", "recommendation", "containerRecommendations")
	cpu := vpaTargetResource(recs, "cpu")
	mem := vpaTargetResource(recs, "memory")

	conds := readConds(content)
	provided := ""
	for _, c := range conds {
		if c.Type == "RecommendationProvided" {
			provided = c.Status
			break
		}
	}
	row := baseRow(m, 7)
	row.Cells = append(row.Cells,
		Text(m.GetName()),
		textOrNone(target),
		textOrNone(mode),
		textOrNone(cpu),
		textOrNone(mem),
		textOrNone(provided),
		ageCell(row.Created, now),
	)
	row.Health = vpaHealth(conds)
	return row
}

// Details implements Renderer.
func (vpaRenderer) Details(obj runtime.Object) Details {
	content, ok := unstructuredContent(obj)
	m, okm := accessor(obj)
	if !ok || !okm {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(m)...)

	var spec fields
	tAPIVersion, _, _ := unstructured.NestedString(content, "spec", "targetRef", "apiVersion")
	tKind, _, _ := unstructured.NestedString(content, "spec", "targetRef", "kind")
	tName, _, _ := unstructured.NestedString(content, "spec", "targetRef", "name")
	if tKind != "" || tName != "" {
		spec.addLink("Target", tKind+"/"+tName, ref(kindIDFor(tAPIVersion, tKind), m.GetNamespace(), tName))
	}
	b.section("Target", spec)

	var policy fields
	if mode, _, _ := unstructured.NestedString(content, "spec", "updatePolicy", "updateMode"); mode != "" {
		policy.add("Update mode", mode)
	}
	if minRep, found, _ := unstructured.NestedInt64(content, "spec", "updatePolicy", "minReplicas"); found {
		policy.add("Min replicas", strconv.FormatInt(minRep, 10))
	}
	b.section("Update policy", policy)

	var recFields fields
	recs, _, _ := unstructured.NestedSlice(content, "status", "recommendation", "containerRecommendations")
	for _, r := range recs {
		rm, ok := r.(map[string]any)
		if !ok {
			continue
		}
		cname, _ := rm["containerName"].(string)
		if cname == "" {
			cname = "container"
		}
		var parts []string
		for _, pair := range [][2]string{
			{"lowerBound", "lower"},
			{"target", "target"},
			{"uncappedTarget", "uncapped"},
			{"upperBound", "upper"},
		} {
			if s := formatResourceMap(rm[pair[0]]); s != "" {
				parts = append(parts, pair[1]+"="+s)
			}
		}
		if len(parts) > 0 {
			recFields.add(cname, strings.Join(parts, "  "))
		}
	}
	b.section("Recommendations", recFields)

	b.add(conditionsSection(readConds(content)))
	return b.details()
}

func vpaTargetResource(recs []any, resName string) string {
	if len(recs) == 0 {
		return ""
	}
	var first string
	var total k8sresource.Quantity
	sumOK := true
	count := 0
	for _, r := range recs {
		rm, ok := r.(map[string]any)
		if !ok {
			continue
		}
		tm, ok := rm["target"].(map[string]any)
		if !ok {
			continue
		}
		val, _ := tm[resName].(string)
		if val == "" {
			continue
		}
		count++
		if first == "" {
			first = val
		}
		q, err := k8sresource.ParseQuantity(val)
		if err != nil {
			sumOK = false
			continue
		}
		total.Add(q)
	}
	if count == 0 {
		return ""
	}
	if count == 1 || !sumOK {
		return first
	}
	return total.String()
}

func formatResourceMap(v any) string {
	m, ok := v.(map[string]any)
	if !ok || len(m) == 0 {
		return ""
	}
	var parts []string
	if cpu, _ := m["cpu"].(string); cpu != "" {
		parts = append(parts, "cpu:"+cpu)
	}
	if mem, _ := m["memory"].(string); mem != "" {
		parts = append(parts, "mem:"+mem)
	}
	for _, k := range sortedKeys(m) {
		if k == "cpu" || k == "memory" {
			continue
		}
		if s, _ := m[k].(string); s != "" {
			parts = append(parts, k+":"+s)
		}
	}
	return strings.Join(parts, ",")
}
