package render

import (
	"testing"

	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	k8sresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestDedicatedCRDRendererGuard(t *testing.T) {
	reg := NewRegistry()
	if !reg.HasDedicated(resource.VPAKindID) {
		t.Fatalf("expected %s to be marked dedicated", resource.VPAKindID)
	}
	if !reg.HasDedicated(resource.HorizontalPodAutoscalers.ID()) {
		t.Fatalf("expected %s to be marked dedicated", resource.HorizontalPodAutoscalers.ID())
	}
	widget := resource.Kind{
		GVR: schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "widgets"},
		GVK: schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Widget"},
		CRD: true,
	}
	if reg.HasDedicated(widget.ID()) {
		t.Fatalf("unknown CRD must not be dedicated")
	}
	reg.Register(widget.ID(), NewCRDRenderer(nil))
	if reg.HasDedicated(widget.ID()) {
		t.Fatalf("dynamic Register must not mark kind as dedicated")
	}
	vpaKind := resource.Kind{
		GVR: schema.GroupVersionResource{Group: "autoscaling.k8s.io", Version: "v1", Resource: "verticalpodautoscalers"},
		GVK: schema.GroupVersionKind{Group: "autoscaling.k8s.io", Version: "v1", Kind: "VerticalPodAutoscaler"},
		CRD: true,
	}
	if _, ok := reg.For(vpaKind).(vpaRenderer); !ok {
		t.Fatalf("expected vpaRenderer for VPA, got %T", reg.For(vpaKind))
	}
}

func TestHPARenderer(t *testing.T) {
	minRep := int32(2)
	cpuTarget := int32(80)
	cpuCur := int32(45)
	memTarget := k8sresource.MustParse("512Mi")
	memCur := k8sresource.MustParse("256Mi")
	h := &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "payments", CreationTimestamp: mt("2026-12-03T12:00:00Z")},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "api"},
			MinReplicas:    &minRep,
			MaxReplicas:    10,
			Metrics: []autoscalingv2.MetricSpec{
				{
					Type: autoscalingv2.ResourceMetricSourceType,
					Resource: &autoscalingv2.ResourceMetricSource{
						Name:   corev1.ResourceCPU,
						Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: &cpuTarget},
					},
				},
				{
					Type: autoscalingv2.ResourceMetricSourceType,
					Resource: &autoscalingv2.ResourceMetricSource{
						Name:   corev1.ResourceMemory,
						Target: autoscalingv2.MetricTarget{Type: autoscalingv2.AverageValueMetricType, AverageValue: &memTarget},
					},
				},
				{
					Type: autoscalingv2.PodsMetricSourceType,
					Pods: &autoscalingv2.PodsMetricSource{
						Metric: autoscalingv2.MetricIdentifier{Name: "rps"},
						Target: autoscalingv2.MetricTarget{Type: autoscalingv2.AverageValueMetricType, AverageValue: &memTarget},
					},
				},
			},
		},
		Status: autoscalingv2.HorizontalPodAutoscalerStatus{
			CurrentReplicas: 3,
			DesiredReplicas: 3,
			CurrentMetrics: []autoscalingv2.MetricStatus{
				{
					Type: autoscalingv2.ResourceMetricSourceType,
					Resource: &autoscalingv2.ResourceMetricStatus{
						Name:    corev1.ResourceCPU,
						Current: autoscalingv2.MetricValueStatus{AverageUtilization: &cpuCur},
					},
				},
				{
					Type: autoscalingv2.ResourceMetricSourceType,
					Resource: &autoscalingv2.ResourceMetricStatus{
						Name:    corev1.ResourceMemory,
						Current: autoscalingv2.MetricValueStatus{AverageValue: &memCur},
					},
				},
			},
			Conditions: []autoscalingv2.HorizontalPodAutoscalerCondition{
				{Type: autoscalingv2.ScalingActive, Status: corev1.ConditionTrue, Reason: "ValidMetricFound"},
				{Type: autoscalingv2.ScalingLimited, Status: corev1.ConditionFalse, Reason: "DesiredWithinRange"},
			},
		},
	}

	rr := hpaRenderer{}
	cols := rr.Columns()
	row := rr.Row(h, testNow)
	cells := cellsByID(cols, row)
	if row.Health != HealthOK {
		t.Fatalf("health = %v, want ok", row.Health)
	}
	if cells["reference"].Text != "Deployment/api" {
		t.Errorf("reference = %q", cells["reference"].Text)
	}
	if cells["targets"].Text != "cpu: 45%/80%, memory: 256Mi/512Mi, rps: <unknown>/512Mi" {
		t.Errorf("targets = %q", cells["targets"].Text)
	}
	if cells["minpods"].Text != "2" || cells["maxpods"].Text != "10" || cells["replicas"].Text != "3" {
		t.Errorf("replicas cells = min:%q max:%q cur:%q", cells["minpods"].Text, cells["maxpods"].Text, cells["replicas"].Text)
	}

	d := rr.Details(h)
	spec := section(d, "Spec")
	if spec == nil || spec.Fields[0].Link == nil || spec.Fields[0].Link.Kind != resource.Deployments.ID() || spec.Fields[0].Link.Name != "api" {
		t.Errorf("expected clickable Deployment/api target link, got %+v", spec)
	}
	condSec := section(d, "Conditions")
	if condSec == nil || condSec.Fields[1].Health != HealthUnknown {
		t.Errorf("ScalingLimited=False should be HealthUnknown, got %+v", condSec)
	}

	// ScalingActive=False with ScalingDisabled stays OK.
	h.Status.Conditions[0] = autoscalingv2.HorizontalPodAutoscalerCondition{
		Type: autoscalingv2.ScalingActive, Status: corev1.ConditionFalse, Reason: "ScalingDisabled",
	}
	if got := rr.Row(h, testNow).Health; got != HealthOK {
		t.Errorf("ScalingDisabled health = %v, want ok", got)
	}

	// ScalingActive=False with another reason is HealthBad.
	h.Status.Conditions[0].Reason = "FailedGetResourceMetric"
	if got := rr.Row(h, testNow).Health; got != HealthBad {
		t.Errorf("FailedGetResourceMetric health = %v, want bad", got)
	}

	// ScalingLimited=True is HealthWarn.
	h.Status.Conditions[0] = autoscalingv2.HorizontalPodAutoscalerCondition{Type: autoscalingv2.ScalingActive, Status: corev1.ConditionTrue}
	h.Status.Conditions[1] = autoscalingv2.HorizontalPodAutoscalerCondition{Type: autoscalingv2.ScalingLimited, Status: corev1.ConditionTrue}
	if got := rr.Row(h, testNow).Health; got != HealthWarn {
		t.Errorf("ScalingLimited health = %v, want warn", got)
	}

	// Maxed at maxReplicas is HealthWarn even without ScalingLimited condition.
	h.Status.Conditions = nil
	h.Status.CurrentReplicas, h.Status.DesiredReplicas = 10, 10
	if got := rr.Row(h, testNow).Health; got != HealthWarn {
		t.Errorf("maxed health = %v, want warn", got)
	}
}

func TestPDBRenderer(t *testing.T) {
	minAvail := intstr.FromInt32(2)
	maxUnavail := intstr.FromString("25%")
	p := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: "api-pdb", Namespace: "payments", CreationTimestamp: mt("2026-12-03T12:00:00Z")},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable:   &minAvail,
			MaxUnavailable: &maxUnavail,
			Selector:       &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
		},
		Status: policyv1.PodDisruptionBudgetStatus{
			ExpectedPods:       3,
			CurrentHealthy:     3,
			DesiredHealthy:     2,
			DisruptionsAllowed: 1,
		},
	}

	rr := pdbRenderer{}
	cols := rr.Columns()
	row := rr.Row(p, testNow)
	cells := cellsByID(cols, row)
	if row.Health != HealthOK {
		t.Fatalf("health = %v, want ok", row.Health)
	}
	if cells["min-available"].Text != "2" || cells["max-unavailable"].Text != "25%" || cells["allowed"].Text != "1" || cells["healthy"].Text != "3/2" {
		t.Errorf("cells = %+v", cells)
	}

	// Zero disruptions allowed with expected pods -> warn.
	p.Status.DisruptionsAllowed = 0
	if got := rr.Row(p, testNow).Health; got != HealthWarn {
		t.Errorf("0 allowed health = %v, want warn", got)
	}

	// ExpectedPods == 0 -> ok.
	p.Status.ExpectedPods = 0
	if got := rr.Row(p, testNow).Health; got != HealthOK {
		t.Errorf("0 expected health = %v, want ok", got)
	}

	// SyncFailed reason on DisruptionAllowed -> bad.
	p.Status.ExpectedPods = 3
	p.Status.Conditions = []metav1.Condition{{
		Type: policyv1.DisruptionAllowedCondition, Status: metav1.ConditionFalse, Reason: policyv1.SyncFailedReason,
	}}
	if got := rr.Row(p, testNow).Health; got != HealthBad {
		t.Errorf("SyncFailed health = %v, want bad", got)
	}
	d := rr.Details(p)
	if section(d, "Budget") == nil || section(d, "Status") == nil || section(d, "Conditions") == nil {
		t.Errorf("missing details sections: %+v", d.Sections)
	}
}

func TestVPARenderer(t *testing.T) {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "autoscaling.k8s.io/v1",
		"kind":       "VerticalPodAutoscaler",
		"metadata": map[string]any{
			"name": "api-vpa", "namespace": "payments", "creationTimestamp": "2026-12-03T12:00:00Z",
		},
		"spec": map[string]any{
			"targetRef":    map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": "api"},
			"updatePolicy": map[string]any{"updateMode": "Off"},
		},
		"status": map[string]any{
			"recommendation": map[string]any{
				"containerRecommendations": []any{
					map[string]any{
						"containerName":  "api",
						"lowerBound":     map[string]any{"cpu": "50m", "memory": "128Mi"},
						"target":         map[string]any{"cpu": "100m", "memory": "256Mi"},
						"uncappedTarget": map[string]any{"cpu": "120m", "memory": "300Mi"},
						"upperBound":     map[string]any{"cpu": "500m", "memory": "512Mi"},
					},
				},
			},
			"conditions": []any{
				map[string]any{"type": "RecommendationProvided", "status": "True"},
			},
		},
	}}

	rr := vpaRenderer{}
	cols := rr.Columns()
	row := rr.Row(u, testNow)
	cells := cellsByID(cols, row)
	if row.Health != HealthOK {
		t.Fatalf("health = %v, want ok", row.Health)
	}
	if cells["target"].Text != "Deployment/api" || cells["mode"].Text != "Off" ||
		cells["cpu"].Text != "100m" || cells["mem"].Text != "256Mi" || cells["provided"].Text != "True" {
		t.Errorf("cells = %+v", cells)
	}
	d := rr.Details(u)
	targetSec := section(d, "Target")
	if targetSec == nil || targetSec.Fields[0].Link == nil || targetSec.Fields[0].Link.Kind != resource.Deployments.ID() {
		t.Errorf("expected clickable targetRef link, got %+v", targetSec)
	}
	if section(d, "Update policy") == nil || section(d, "Recommendations") == nil {
		t.Errorf("missing sections: %+v", d.Sections)
	}

	// Warning condition overrides RecommendationProvided.
	for _, condType := range []string{"NoPodsMatched", "ConfigUnsupported", "ConfigDeprecated", "LowConfidence"} {
		_ = unstructured.SetNestedSlice(u.Object, []any{
			map[string]any{"type": "RecommendationProvided", "status": "True"},
			map[string]any{"type": condType, "status": "True"},
		}, "status", "conditions")
		if got := rr.Row(u, testNow).Health; got != HealthWarn {
			t.Errorf("%s=True health = %v, want warn", condType, got)
		}
	}

	// No conditions -> unknown.
	_ = unstructured.SetNestedSlice(u.Object, nil, "status", "conditions")
	if got := rr.Row(u, testNow).Health; got != HealthUnknown {
		t.Errorf("no conditions health = %v, want unknown", got)
	}
}

func TestConditionHealthAutoscalingAndVPA(t *testing.T) {
	cases := []struct {
		typ, status string
		want        Health
	}{
		{"ScalingLimited", "True", HealthWarn},
		{"ScalingLimited", "False", HealthUnknown},
		{"FetchingHistory", "True", HealthWarn},
		{"FetchingHistory", "False", HealthUnknown},
		{"NoPodsMatched", "True", HealthBad},
		{"ConfigUnsupported", "True", HealthBad},
		{"ConfigDeprecated", "True", HealthBad},
		{"LowConfidence", "True", HealthBad},
		{"NoPodsMatched", "False", HealthOK},
	}
	for _, tc := range cases {
		if got := conditionHealth(tc.typ, tc.status); got != tc.want {
			t.Errorf("conditionHealth(%q, %q) = %v, want %v", tc.typ, tc.status, got, tc.want)
		}
	}
}
