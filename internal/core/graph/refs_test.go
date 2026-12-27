package graph

import (
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestUsedBySecret(t *testing.T) {
	snap := Snapshot{
		Deployments: []*appsv1.Deployment{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "pay", Name: "api"},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				ImagePullSecrets: []corev1.LocalObjectReference{{Name: "db-creds"}},
				Containers: []corev1.Container{{
					Name: "app",
					EnvFrom: []corev1.EnvFromSource{{
						SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "db-creds"}},
					}},
					Env: []corev1.EnvVar{{
						Name: "DB_PASS",
						ValueFrom: &corev1.EnvVarSource{
							SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "db-creds"}, Key: "pass"},
						},
					}},
				}},
			}}},
		}},
		Pods: []*corev1.Pod{
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "pay", Name: "api-1"},
				Spec: corev1.PodSpec{
					Volumes: []corev1.Volume{{
						Name: "proj",
						VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
							Sources: []corev1.VolumeProjection{{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "db-creds"}}}},
						}},
					}},
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Namespace: "other", Name: "ignored"},
				Spec: corev1.PodSpec{
					Volumes: []corev1.Volume{{
						Name:         "s",
						VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "db-creds"}},
					}},
				},
			},
		},
		Ingresses: []*networkingv1.Ingress{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "pay", Name: "api-ing"},
			Spec:       networkingv1.IngressSpec{TLS: []networkingv1.IngressTLS{{Hosts: []string{"api.example.com"}, SecretName: "db-creds"}}},
		}},
	}
	refs := UsedBy(resource.Ref{Kind: resource.Secrets.ID(), Namespace: "pay", Name: "db-creds"}, snap)
	if len(refs) != 5 {
		t.Fatalf("got %d refs: %+v", len(refs), refs)
	}
	if refs[0].Ref.Name != "api" || refs[0].Ref.Kind != resource.Deployments.ID() {
		t.Fatalf("expected Deployment api first, got %+v", refs[0])
	}
	summary := SummarizeImpact(refs)
	for _, want := range []string{"1 Deployment (api)", "1 Pod (api-1)", "1 Ingress (api-ing)"} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary %q missing %q", summary, want)
		}
	}
}

func TestUsedByConfigMapAndPVC(t *testing.T) {
	snap := Snapshot{
		StatefulSets: []*appsv1.StatefulSet{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "pay", Name: "db"},
			Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Volumes: []corev1.Volume{
					{Name: "cfg", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "app-cfg"}}}},
					{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "pg-data"}}},
				},
			}}},
		}},
		Jobs: []*batchv1.Job{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "pay", Name: "migrate"},
			Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:    "m",
					EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "app-cfg"}}}},
				}},
			}}},
		}},
	}
	cmRefs := UsedBy(resource.Ref{Kind: resource.ConfigMaps.ID(), Namespace: "pay", Name: "app-cfg"}, snap)
	if len(cmRefs) != 2 {
		t.Fatalf("cmRefs = %+v", cmRefs)
	}
	pvcRefs := UsedBy(resource.Ref{Kind: resource.PersistentVolumeClaims.ID(), Namespace: "pay", Name: "pg-data"}, snap)
	if len(pvcRefs) != 1 || pvcRefs[0].Relation != "volume" || pvcRefs[0].Ref.Name != "db" {
		t.Fatalf("pvcRefs = %+v", pvcRefs)
	}
}

func TestUsedByServiceAccountRolesAndServices(t *testing.T) {
	snap := Snapshot{
		Pods: []*corev1.Pod{
			{ObjectMeta: metav1.ObjectMeta{Namespace: "pay", Name: "p1", Labels: map[string]string{"app": "api"}}},
			{ObjectMeta: metav1.ObjectMeta{Namespace: "pay", Name: "p2", Labels: map[string]string{"app": "worker"}}, Spec: corev1.PodSpec{ServiceAccountName: "worker-sa"}},
		},
		Services: []*corev1.Service{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "pay", Name: "api"},
			Spec:       corev1.ServiceSpec{Selector: map[string]string{"app": "api"}},
		}},
		Ingresses: []*networkingv1.Ingress{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "pay", Name: "api-ing"},
			Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{
				Host: "api.local",
				IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
					Paths: []networkingv1.HTTPIngressPath{{Path: "/", Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: "api"}}}},
				}},
			}}},
		}},
		RoleBindings: []*rbacv1.RoleBinding{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "pay", Name: "rb"},
			RoleRef:    rbacv1.RoleRef{Kind: "Role", Name: "reader"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "default", Namespace: "pay"}},
		}},
		ClusterRoleBindings: []*rbacv1.ClusterRoleBinding{{
			ObjectMeta: metav1.ObjectMeta{Name: "crb"},
			RoleRef:    rbacv1.RoleRef{Kind: "ClusterRole", Name: "view"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "worker-sa", Namespace: "pay"}},
		}},
	}
	// Empty SA name matches "default".
	saDefault := UsedBy(resource.Ref{Kind: resource.ServiceAccounts.ID(), Namespace: "pay", Name: "default"}, snap)
	if len(saDefault) != 2 {
		t.Fatalf("saDefault = %+v", saDefault)
	}
	saWorker := UsedBy(resource.Ref{Kind: resource.ServiceAccounts.ID(), Namespace: "pay", Name: "worker-sa"}, snap)
	if len(saWorker) != 2 {
		t.Fatalf("saWorker = %+v", saWorker)
	}
	svcRefs := UsedBy(resource.Ref{Kind: resource.Services.ID(), Namespace: "pay", Name: "api"}, snap)
	if len(svcRefs) != 2 {
		t.Fatalf("svcRefs = %+v", svcRefs)
	}
	roleRefs := UsedBy(resource.Ref{Kind: resource.Roles.ID(), Namespace: "pay", Name: "reader"}, snap)
	if len(roleRefs) != 1 || roleRefs[0].Ref.Name != "rb" {
		t.Fatalf("roleRefs = %+v", roleRefs)
	}
	crRefs := UsedBy(resource.Ref{Kind: resource.ClusterRoles.ID(), Name: "view"}, snap)
	if len(crRefs) != 1 || crRefs[0].Ref.Name != "crb" {
		t.Fatalf("crRefs = %+v", crRefs)
	}
}
