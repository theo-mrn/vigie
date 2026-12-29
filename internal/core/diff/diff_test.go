package diff

import (
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

func TestCompareObjectsAndFindingsDelta(t *testing.T) {
	mkDep := func(rep int32, img string) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: "api", ResourceVersion: "1"},
			Spec: appsv1.DeploymentSpec{
				Replicas: ptr.To(rep),
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "api", Image: img}},
					},
				},
			},
		}
	}
	left := mkDep(2, "ghcr.io/acme/api:1.0")
	right := mkDep(4, "ghcr.io/acme/api:2.0")
	right.ResourceVersion = "99"

	lf := []security.Finding{{RuleID: "VIG-IMG-001", Severity: security.SeverityMedium, Title: "Latest"}}
	rf := []security.Finding{{RuleID: "VIG-POD-001", Severity: security.SeverityCritical, Title: "Privileged"}}

	res := CompareObjects(left, right, resource.Deployments, lf, rf)
	if len(res.Changes) != 2 {
		t.Fatalf("expected 2 structured changes (replicas + image), got %+v", res.Changes)
	}
	if len(res.Findings) != 2 || res.Findings[0].Side != "+" || res.Findings[1].Side != "-" {
		t.Fatalf("unexpected findings delta: %+v", res.Findings)
	}
	if !strings.Contains(res.UnifiedYAML, "-   replicas: 2") && !strings.Contains(res.UnifiedYAML, "replicas: 2") {
		t.Fatalf("expected replicas in unified diff:\n%s", res.UnifiedYAML)
	}
	if strings.Contains(res.UnifiedYAML, "resourceVersion") {
		t.Fatalf("resourceVersion must be stripped from diff:\n%s", res.UnifiedYAML)
	}

	// Secret payloads must always be redacted.
	s1 := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "s"}, Data: map[string][]byte{"k": []byte("secret-a")}}
	s2 := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "s"}, Data: map[string][]byte{"k": []byte("secret-b")}}
	sr := CompareObjects(s1, s2, resource.Secrets, nil, nil)
	if strings.Contains(sr.UnifiedYAML, "secret-a") || strings.Contains(sr.UnifiedYAML, "secret-b") {
		t.Fatalf("secret leaked in diff:\n%s", sr.UnifiedYAML)
	}
}

func TestCompareNamespaces(t *testing.T) {
	l := map[string]runtime.Object{
		"configmaps/a": &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Data: map[string]string{"k": "1"}},
		"configmaps/b": &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "b"}, Data: map[string]string{"k": "1"}},
	}
	r := map[string]runtime.Object{
		"configmaps/a": &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Data: map[string]string{"k": "2"}},
		"configmaps/c": &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "c"}, Data: map[string]string{"k": "1"}},
	}
	res := CompareNamespaces(l, r, nil, nil)
	if !strings.Contains(res.Summary, "1 modified, 1 only-left, 1 only-right") {
		t.Fatalf("unexpected namespace summary: %q", res.Summary)
	}
}

func TestClusterGeneratedFieldsAreNotDrift(t *testing.T) {
	svc := func(ip string, nodePort int32) *corev1.Service {
		return &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "s", Annotations: map[string]string{
				"kubectl.kubernetes.io/last-applied-configuration": ip,
			}},
			Spec: corev1.ServiceSpec{
				Type: corev1.ServiceTypeNodePort, ClusterIP: ip, ClusterIPs: []string{ip},
				Ports: []corev1.ServicePort{{Port: 80, NodePort: nodePort}},
			},
		}
	}
	res := CompareObjects(svc("10.0.0.1", 30001), svc("10.9.9.9", 31234), resource.Services, nil, nil)
	if res.UnifiedYAML != "" || res.Summary != "No drift detected" {
		t.Fatalf("cluster-assigned fields reported as drift: %s\n%s", res.Summary, res.UnifiedYAML)
	}
	res = CompareObjects(svc("None", 0), svc("10.9.9.9", 0), resource.Services, nil, nil)
	if !strings.Contains(res.UnifiedYAML, "clusterIP: None") {
		t.Fatalf("headless vs ClusterIP must show:\n%s", res.UnifiedYAML)
	}
}

func TestInitContainersAndServiceAccount(t *testing.T) {
	dep := func(img, sa string) *appsv1.Deployment {
		return &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			ServiceAccountName: sa,
			InitContainers:     []corev1.Container{{Name: "migrate", Image: img}},
		}}}}
	}
	res := CompareObjects(dep("m:1", "a"), dep("m:2", "b"), resource.Deployments, nil, nil)
	var got []string
	for _, c := range res.Changes {
		got = append(got, c.Field)
	}
	if strings.Join(got, ",") != "spec.serviceAccountName,init:migrate.image" {
		t.Fatalf("changes = %v", got)
	}
}
