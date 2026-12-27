package engine

import (
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/cluster/clustertest"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestEngineUsedBy(t *testing.T) {
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "pay", Name: "api", UID: "dep-1"},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:  "app",
					Image: "ghcr.io/myorg/api:1.2.3",
					EnvFrom: []corev1.EnvFromSource{{
						SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "db-creds"}},
					}},
				}},
			}},
		},
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "pay", Name: "db-creds", UID: "sec-1"},
		Data:       map[string][]byte{"PASSWORD": []byte("never-return-this")},
	}
	cl := clustertest.NewCluster([]runtime.Object{deploy, sec}, nil)
	env := newEnv(t, nil, map[string]*clustertest.Cluster{"alpha": cl})
	eng := env.e

	// Warm caches via List.
	for _, q := range []Query{
		{Kind: resource.Deployments, Namespace: "pay"},
		{Kind: resource.Secrets, Namespace: "pay"},
	} {
		deadline := time.Now().Add(3 * time.Second)
		for !eng.List(q).Synced {
			if time.Now().After(deadline) {
				t.Fatalf("timed out syncing %s", q.Kind.ID())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	// UsedBy finds Deployment referencing Secret.
	secRef := resource.Ref{Kind: resource.Secrets.ID(), Namespace: "pay", Name: "db-creds"}
	var ub UsedByResult
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ub = eng.UsedBy(secRef)
		if ub.Synced {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !ub.Synced || len(ub.References) != 1 || ub.References[0].Ref.Name != "api" {
		t.Fatalf("UsedBy = %+v", ub)
	}
}
