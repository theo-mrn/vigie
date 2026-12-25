package engine

import (
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/theo-mrn/vigie/internal/core/cluster/clustertest"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func waitRevisions(t *testing.T, eng Engine, ref resource.Ref) RevisionHistory {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		h := eng.Revisions(ref)
		if h.Synced || h.Forbidden || (h.Err != nil && len(h.Items) == 0) {
			return h
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for revisions of %s: %+v", ref, h)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestEngineRevisions(t *testing.T) {
	created := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   "payments",
			Name:        "api",
			UID:         "uid-deploy",
			Annotations: map[string]string{render.DeploymentRevisionAnnotation: "2"},
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
		},
	}
	rs1 := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "payments",
			Name:              "api-v1",
			UID:               "uid-rs-1",
			CreationTimestamp: metav1.NewTime(created),
			Annotations: map[string]string{
				render.DeploymentRevisionAnnotation: "1",
				render.ChangeCauseAnnotation:        "initial",
			},
			OwnerReferences: []metav1.OwnerReference{{UID: "uid-deploy", Kind: "Deployment", Name: "api", Controller: ptr.To(true)}},
		},
		Spec: appsv1.ReplicaSetSpec{
			Replicas: ptr.To(int32(0)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "api", render.PodTemplateHashLabel: "h1"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "nginx:1.25"}}},
			},
		},
	}
	rs2 := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "payments",
			Name:              "api-v2",
			UID:               "uid-rs-2",
			CreationTimestamp: metav1.NewTime(created.Add(time.Minute)),
			Annotations:       map[string]string{render.DeploymentRevisionAnnotation: "2"},
			OwnerReferences:   []metav1.OwnerReference{{UID: "uid-deploy", Kind: "Deployment", Name: "api", Controller: ptr.To(true)}},
		},
		Spec: appsv1.ReplicaSetSpec{
			Replicas: ptr.To(int32(2)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "api", render.PodTemplateHashLabel: "h2"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "nginx:1.26"}}},
			},
		},
		Status: appsv1.ReplicaSetStatus{ReadyReplicas: 2},
	}

	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "db", Name: "pg", UID: "uid-sts"},
		Status:     appsv1.StatefulSetStatus{CurrentRevision: "pg-rev2"},
	}
	cr1 := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "db",
			Name:            "pg-rev1",
			UID:             "uid-cr-1",
			OwnerReferences: []metav1.OwnerReference{{UID: "uid-sts", Kind: "StatefulSet", Name: "pg"}},
		},
		Revision: 1,
		Data:     runtime.RawExtension{Raw: []byte(`{"spec":{"template":{"spec":{"containers":[{"name":"pg","image":"postgres:15"}]}}}}`)},
	}
	cr2 := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "db",
			Name:            "pg-rev2",
			UID:             "uid-cr-2",
			OwnerReferences: []metav1.OwnerReference{{UID: "uid-sts", Kind: "StatefulSet", Name: "pg"}},
		},
		Revision: 2,
		Data:     runtime.RawExtension{Raw: []byte(`{"spec":{"template":{"spec":{"containers":[{"name":"pg","image":"postgres:16"}]}}}}`)},
	}

	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "agent", UID: "uid-ds"},
	}
	crDS := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "ops",
			Name:            "agent-rev1",
			UID:             "uid-cr-ds-1",
			OwnerReferences: []metav1.OwnerReference{{UID: "uid-ds", Kind: "DaemonSet", Name: "agent"}},
		},
		Revision: 1,
		Data:     runtime.RawExtension{Raw: []byte(`{"spec":{"template":{"spec":{"containers":[{"name":"agent","image":"agent:v1"}]}}}}`)},
	}

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "p1", UID: types.UID("uid-p1")}}

	cl := clustertest.NewCluster([]runtime.Object{deploy, rs1, rs2, sts, cr1, cr2, ds, crDS, pod}, nil)
	env := newEnv(t, func(o *Options) {
		o.Now = func() time.Time { return created.Add(5 * time.Minute) }
	}, map[string]*clustertest.Cluster{"alpha": cl})
	eng := env.e

	// Prime workload caches.
	for _, q := range []Query{
		{Kind: resource.Deployments, Namespace: "payments"},
		{Kind: resource.StatefulSets, Namespace: "db"},
		{Kind: resource.DaemonSets, Namespace: "ops"},
		{Kind: resource.Pods, Namespace: "payments"},
	} {
		deadline := time.Now().Add(3 * time.Second)
		for !eng.List(q).Synced {
			if time.Now().After(deadline) {
				t.Fatalf("timed out syncing %s", q.Kind.ID())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	// Deployment revisions.
	dh := waitRevisions(t, eng, resource.Ref{Kind: resource.Deployments.ID(), Namespace: "payments", Name: "api"})
	if dh.Err != nil || !dh.Synced || len(dh.Items) != 2 {
		t.Fatalf("deployment revisions = %+v", dh)
	}
	if dh.Items[0].Number != 2 || !dh.Items[0].Current || dh.Items[1].Number != 1 {
		t.Fatalf("unexpected deployment revisions order/current: %+v", dh.Items)
	}

	// StatefulSet revisions.
	sh := waitRevisions(t, eng, resource.Ref{Kind: resource.StatefulSets.ID(), Namespace: "db", Name: "pg"})
	if sh.Err != nil || !sh.Synced || len(sh.Items) != 2 {
		t.Fatalf("statefulset revisions = %+v", sh)
	}
	if sh.Items[0].Number != 2 || !sh.Items[0].Current || sh.Items[1].Number != 1 {
		t.Fatalf("unexpected statefulset revisions: %+v", sh.Items)
	}

	// DaemonSet revisions.
	dsh := waitRevisions(t, eng, resource.Ref{Kind: resource.DaemonSets.ID(), Namespace: "ops", Name: "agent"})
	if dsh.Err != nil || !dsh.Synced || len(dsh.Items) != 1 || dsh.Items[0].Number != 1 || !dsh.Items[0].Current {
		t.Fatalf("daemonset revisions = %+v", dsh)
	}

	// Unsupported kind.
	ph := eng.Revisions(resource.Ref{Kind: resource.Pods.ID(), Namespace: "payments", Name: "p1"})
	if ph.Err == nil {
		t.Fatalf("expected error for pod revisions, got %+v", ph)
	}
}
