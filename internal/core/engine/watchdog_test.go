package engine

import (
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"

	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/cluster/clustertest"
)

// twoContexts returns an engine on two clusters that differ: "alpha" is
// healthy, "beta" runs another version of the same app and a broken pod.
func twoContexts(t *testing.T) Engine {
	t.Helper()
	alphaObjs := []k8sruntime.Object{
		&corev1.Namespace{ObjectMeta: smeta("", "prod", "ns-prod-a", nil)},
		&appsv1.Deployment{
			ObjectMeta: smeta("prod", "api", "dep-api-a", nil),
			Spec: appsv1.DeploymentSpec{
				Replicas: ptr.To(int32(2)),
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "api", Image: "ghcr.io/acme/api:1.0"}},
					},
				},
			},
		},
		&corev1.ConfigMap{ObjectMeta: smeta("prod", "cfg", "cm-a", nil), Data: map[string]string{"mode": "staging"}},
	}
	betaObjs := []k8sruntime.Object{
		&corev1.Namespace{ObjectMeta: smeta("", "prod", "ns-prod-b", nil)},
		&appsv1.Deployment{
			ObjectMeta: smeta("prod", "api", "dep-api-b", nil),
			Spec: appsv1.DeploymentSpec{
				Replicas: ptr.To(int32(4)),
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{
							Name: "api", Image: "ghcr.io/acme/api:2.0",
							SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true)},
						}},
					},
				},
			},
		},
		&corev1.ConfigMap{ObjectMeta: smeta("prod", "extra", "cm-b", nil), Data: map[string]string{"k": "v"}},
		&corev1.Pod{
			ObjectMeta: smeta("prod", "broken", "pod-b", nil),
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:  "app",
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff", Message: "boom"}},
				}},
			},
		},
	}

	alpha := clustertest.NewCluster(alphaObjs, nil)
	beta := clustertest.NewCluster(betaObjs, nil)
	kc := clustertest.WriteKubeconfig(t, "alpha", "beta")

	eng, err := New(Options{
		Kubeconfig:         kc,
		KubeconfigDiscover: []string{},
		ClientFactory: func(cfg *rest.Config) (cluster.Clients, error) {
			if strings.Contains(cfg.Host, "beta") {
				return beta.Clients(), nil
			}
			return alpha.Clients(), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(eng.Close)
	return eng
}

func TestWatchdogSeesOtherContexts(t *testing.T) {
	eng := twoContexts(t)
	// Watchdog non-blocking background refresh picks up beta's CrashLoopBackOff pod.
	deadline := time.Now().Add(5 * time.Second)
	for {
		hs := eng.WatchdogStatus([]string{"alpha", "beta"})
		if len(hs) == 2 && hs[1].Connected && hs[1].Synced && hs[1].Critical >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("watchdog did not detect beta critical problem in time: %+v", hs)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
