package engine

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/cluster/clustertest"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestEngineSearch(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   "pay",
			Name:        "api-pod",
			UID:         "pod-1",
			Labels:      map[string]string{"app": "api"},
			Annotations: map[string]string{"auth-token": "super-secret-value", "team": "billing"},
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "nginx:1.25"}}},
		Status: corev1.PodStatus{PodIP: "10.2.3.4"},
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "pay", Name: "db-creds", UID: "sec-1"},
		Data:       map[string][]byte{"PASSWORD": []byte("never-return-this")},
	}
	cl := clustertest.NewCluster([]runtime.Object{pod, sec}, nil)
	env := newEnv(t, nil, map[string]*clustertest.Cluster{"alpha": cl})
	eng := env.e

	// Warm caches via List.
	for _, q := range []Query{
		{Kind: resource.Pods, Namespace: "pay"},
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

	// Search by image, ip, secret key (never value!), and annotation redaction.
	if res := eng.Search("img:nginx:1.25", "pay", 10); len(res.Hits) != 1 || res.Hits[0].MatchIn != "image" {
		t.Fatalf("img search = %+v", res)
	}
	if res := eng.Search("ip:10.2.3.4", "pay", 10); len(res.Hits) != 1 || res.Hits[0].MatchIn != "ip" {
		t.Fatalf("ip search = %+v", res)
	}
	if res := eng.Search("key:PASSWORD", "pay", 10); len(res.Hits) != 1 || res.Hits[0].MatchIn != "key" {
		t.Fatalf("key search = %+v", res)
	}
	if res := eng.Search("never-return-this", "pay", 10); len(res.Hits) != 0 {
		t.Fatalf("secret value leaked in search: %+v", res)
	}
	if res := eng.Search("ann:auth-token", "pay", 10); len(res.Hits) != 1 || !strings.Contains(res.Hits[0].Snippet, "[REDACTED]") {
		t.Fatalf("annotation redaction = %+v", res)
	}
}
