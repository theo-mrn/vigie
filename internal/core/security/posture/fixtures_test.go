package posture_test

import (
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	vres "github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/core/security/internal/fixture"
	"github.com/theo-mrn/vigie/internal/core/security/posture"
)

func fixtureOptions() posture.Options {
	return posture.Options{
		AllowedRegistries: []string{"registry.example.com/"},
		NetworkPolicies: posture.NetworkPolicyListerFunc(func(ns string) ([]*networkingv1.NetworkPolicy, error) {
			if ns == "secured" {
				return []*networkingv1.NetworkPolicy{{}}, nil
			}
			return nil, nil
		}),
	}
}

func newEvaluator(t testing.TB, opts posture.Options) *security.Evaluator {
	t.Helper()
	reg := security.NewRuleRegistry()
	if err := reg.Register(posture.DefaultRules(opts)...); err != nil {
		t.Fatalf("register: %v", err)
	}
	return security.NewEvaluator(reg, security.WithNormalizer(posture.Typed))
}

// TestFixtures checks the expectations declared in testdata/security/posture.
func TestFixtures(t *testing.T) {
	ev := newEvaluator(t, fixtureOptions())
	for _, o := range fixture.Load(t, "testdata/security/posture/workloads.yaml") {
		m, err := meta.Accessor(o.Obj)
		if err != nil {
			t.Fatal(err)
		}
		t.Run(o.Kind.ID()+"/"+m.GetName(), func(t *testing.T) {
			ann := m.GetAnnotations()
			fs := ev.Evaluate(o.Kind, o.Obj)
			got := map[string]security.Severity{}
			for _, f := range fs {
				got[f.RuleID] = f.Severity
				if f.Fix == "" || f.Detail == "" {
					t.Errorf("%s: missing detail or fix", f.RuleID)
				}
			}
			want := map[string]bool{}
			for _, item := range splitList(ann["test.vigie.dev/expect"]) {
				id, sev, hasSev := strings.Cut(item, "=")
				want[id] = true
				s, ok := got[id]
				switch {
				case !ok:
					t.Errorf("missing %s", id)
				case hasSev && s.String() != sev:
					t.Errorf("%s severity = %v, want %s", id, s, sev)
				}
			}
			for _, id := range splitList(ann["test.vigie.dev/forbid"]) {
				if _, ok := got[id]; ok {
					t.Errorf("unexpected %s", id)
				}
			}
			if ann["test.vigie.dev/exact"] == "true" {
				for id := range got {
					if !want[id] {
						t.Errorf("unexpected %s", id)
					}
				}
			}
		})
	}
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// benchPod is a typical, moderately hardened pod.
func benchPod(i int) *corev1.Pod {
	q := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi")}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("pod-%d", i), Namespace: fmt.Sprintf("ns-%d", i%50),
			UID: types.UID(fmt.Sprintf("uid-%d", i)), ResourceVersion: "1",
			Annotations: map[string]string{"prometheus.io/scrape": "true"},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "app", Image: "registry.example.com/team/app:1.0",
					Ports:          []corev1.ContainerPort{{ContainerPort: 8080}},
					Resources:      corev1.ResourceRequirements{Requests: q, Limits: q},
					ReadinessProbe: &corev1.Probe{},
					Env: []corev1.EnvVar{{Name: "PW", ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "db"}, Key: "pw"},
					}}},
				},
				{Name: "sidecar", Image: "envoyproxy/envoy:v1.31"},
			},
			Volumes: []corev1.Volume{{Name: "logs", VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{Path: "/var/log"}}}},
		},
	}
}

// BenchmarkEvaluate5000Pods evaluates every rule on 5,000 pods: "cold"
// computes everything, "warm" serves the (UID, resourceVersion) cache.
func BenchmarkEvaluate5000Pods(b *testing.B) {
	pods := make([]*corev1.Pod, 5000)
	for i := range pods {
		pods[i] = benchPod(i)
	}
	ev := newEvaluator(b, fixtureOptions())
	b.Run("cold", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			ev.Reset()
			for _, p := range pods {
				ev.Evaluate(vres.Pods, p)
			}
		}
	})
	b.Run("warm", func(b *testing.B) {
		for _, p := range pods {
			ev.Evaluate(vres.Pods, p)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			for _, p := range pods {
				ev.Evaluate(vres.Pods, p)
			}
		}
	})
}
