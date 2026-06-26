package render

import (
	"strconv"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// benchPod is a realistic running pod with a sidecar and a recent restart.
func benchPod(i int) *corev1.Pod {
	always := corev1.ContainerRestartPolicyAlways
	t := true
	p := newPod(corev1.PodRunning, corev1.PodSpec{
		NodeName:       "worker-" + strconv.Itoa(i%50),
		InitContainers: []corev1.Container{{Name: "proxy", Image: "envoy:1", RestartPolicy: &always}},
		Containers:     containers("app"),
	}, corev1.PodStatus{
		PodIPs:     []corev1.PodIP{{IP: "10.0.0." + strconv.Itoa(i%250)}},
		Conditions: []corev1.PodCondition{{Type: corev1.PodInitialized, Status: corev1.ConditionTrue}, {Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		InitContainerStatuses: []corev1.ContainerStatus{
			{Name: "proxy", Ready: true, Started: &t, State: running()},
		},
		ContainerStatuses: []corev1.ContainerStatus{
			withLastTermination(cs("app", true, int32(i%3), running()), "2026-12-06T11:00:00Z"),
		},
	})
	p.Name = "pod-" + strconv.Itoa(i)
	p.Labels = map[string]string{"app": "bench"}
	return &p
}

func BenchmarkPodRow(b *testing.B) {
	r := podRenderer{}
	pod := benchPod(1)
	b.ReportAllocs()
	for b.Loop() {
		_ = r.Row(pod, testNow)
	}
}

// BenchmarkPodRows10k renders 10 000 pods, the §10 large-cluster target.
func BenchmarkPodRows10k(b *testing.B) {
	r := podRenderer{}
	pods := make([]runtime.Object, 10000)
	for i := range pods {
		pods[i] = benchPod(i)
	}
	rows := make([]Row, len(pods))
	b.ReportAllocs()
	for b.Loop() {
		for i, p := range pods {
			rows[i] = r.Row(p, testNow)
		}
	}
}

func BenchmarkFormatAge(b *testing.B) {
	created := testNow.Add(-90 * 60 * 1e9)
	b.ReportAllocs()
	for b.Loop() {
		_ = FormatAge(created, testNow)
	}
}

func BenchmarkCRDRow(b *testing.B) {
	r, fx := certificateRendererB(b)
	obj := findFixture(b, fx, "certificates.cert-manager.io", "api-tls").Obj
	b.ReportAllocs()
	for b.Loop() {
		_ = r.Row(obj, testNow)
	}
}

func certificateRendererB(b *testing.B) (Renderer, []fixture) {
	b.Helper()
	fx := loadFixtures(b, "crds.yaml")
	return NewCRDRenderer([]PrinterColumn{
		{Name: "Ready", Type: "string", JSONPath: `.status.conditions[?(@.type=="Ready")].status`},
		{Name: "Secret", Type: "string", JSONPath: ".spec.secretName"},
		{Name: "Age", Type: "date", JSONPath: ".metadata.creationTimestamp"},
	}), fx
}
