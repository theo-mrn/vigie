package builtin

import (
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func newRollbackFixture(t *testing.T, objs []runtime.Object) *fixture {
	t.Helper()
	return newFixture(t, objs, nil)
}

func makeRSRev(ns, name, owner, rev, image, hash, cause string, ready int32) *appsv1.ReplicaSet {
	rs := replicaSet(ns, name, owner)
	rs.CreationTimestamp = metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	rs.Annotations = map[string]string{
		render.DeploymentRevisionAnnotation: rev,
		render.ChangeCauseAnnotation:        cause,
	}
	rs.Spec.Replicas = ptr.To(ready)
	rs.Status.ReadyReplicas = ready
	rs.Spec.Template = corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": owner, render.PodTemplateHashLabel: hash}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: image}}},
	}
	return rs
}

func TestRollbackDeployment(t *testing.T) {
	d := deployment("payments", "api", 3)
	d.Annotations = map[string]string{render.DeploymentRevisionAnnotation: "3", render.ChangeCauseAnnotation: "bad upgrade"}
	d.Spec.Template.Spec.Containers[0].Image = "nginx:1.27"

	rs1 := makeRSRev("payments", "api-v1", "api", "1", "nginx:1.25", "hash1", "initial", 0)
	rs2 := makeRSRev("payments", "api-v2", "api", "2", "nginx:1.26", "hash2", "fix timeout", 0)
	rs3 := makeRSRev("payments", "api-v3", "api", "3", "nginx:1.27", "hash3", "bad upgrade", 3)

	f := newRollbackFixture(t, []runtime.Object{d, rs1, rs2, rs3})
	deployKind := f.kind(resource.Deployments)

	// ResolveParams lists non-current revisions, newest first, defaulting to rev 2.
	rb := &rollbackAction{env: newEnv(f.deps)}
	params, err := rb.ResolveParams(t.Context(), target(deployKind, nil, ref("payments", "api")))
	if err != nil {
		t.Fatal(err)
	}
	if len(params[0].Choices) != 2 {
		t.Fatalf("choices = %v, want 2", params[0].Choices)
	}
	wantContains(t, params[0].Choices[0], "2", "nginx:1.26", "fix timeout")
	wantContains(t, params[0].Choices[1], "1", "nginx:1.25", "initial")
	if params[0].Default != params[0].Choices[0] {
		t.Fatalf("default = %q, want %q", params[0].Default, params[0].Choices[0])
	}

	// Preview with Auto selects previous revision (2) and includes YAML diff.
	p := f.plan(IDRollback, target(deployKind, map[string]string{"revision": Auto}, ref("payments", "api")))
	wantContains(t, p.Preview.Summary, "from revision 3 to revision 2", "fix timeout")
	wantContains(t, p.Preview.Diff, "-  - image: nginx:1.27", "+  - image: nginx:1.26")

	// Run with choice string from picker rolls back to rev 1 and strips pod-template-hash.
	res, err := f.run(IDRollback, target(deployKind, map[string]string{"revision": params[0].Choices[1]}, ref("payments", "api")))
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, res.Message, "Rolled back deployment payments/api to revision 1")

	got, err := f.c.Kube.AppsV1().Deployments("payments").Get(t.Context(), "api", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if img := got.Spec.Template.Spec.Containers[0].Image; img != "nginx:1.25" {
		t.Fatalf("image = %q, want nginx:1.25", img)
	}
	if _, hasHash := got.Spec.Template.Labels[render.PodTemplateHashLabel]; hasHash {
		t.Fatalf("pod-template-hash leaked onto deployment template labels: %v", got.Spec.Template.Labels)
	}
	if got.Annotations[render.ChangeCauseAnnotation] != "initial" {
		t.Fatalf("change-cause = %q, want initial", got.Annotations[render.ChangeCauseAnnotation])
	}

	// Run with bare numeric string also works.
	if _, err := f.run(IDRollback, target(deployKind, map[string]string{"revision": "2"}, ref("payments", "api"))); err != nil {
		t.Fatal(err)
	}
	got, _ = f.c.Kube.AppsV1().Deployments("payments").Get(t.Context(), "api", metav1.GetOptions{})
	if img := got.Spec.Template.Spec.Containers[0].Image; img != "nginx:1.26" {
		t.Fatalf("image after bare revision rollback = %q, want nginx:1.26", img)
	}

	// Current revision is refused.
	_, err = f.exec.Plan(t.Context(), IDRollback, target(deployKind, map[string]string{"revision": "3"}, ref("payments", "api")))
	wantErrContains(t, err, "already at revision 3")
}

func TestRollbackPausedDeployment(t *testing.T) {
	d := deployment("payments", "api", 3)
	d.Spec.Paused = true
	d.Annotations = map[string]string{render.DeploymentRevisionAnnotation: "2"}
	rs1 := makeRSRev("payments", "api-v1", "api", "1", "nginx:1.25", "hash1", "initial", 0)
	rs2 := makeRSRev("payments", "api-v2", "api", "2", "nginx:1.26", "hash2", "update", 3)

	f := newRollbackFixture(t, []runtime.Object{d, rs1, rs2})
	_, err := f.exec.Plan(t.Context(), IDRollback, target(f.kind(resource.Deployments), map[string]string{"revision": "1"}, ref("payments", "api")))
	wantErrContains(t, err, "paused")
}

func TestRollbackStatefulSetAndDaemonSet(t *testing.T) {
	sts := &appsv1.StatefulSet{
		ObjectMeta: meta("db", "pg", map[string]string{"app": "pg"}),
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptr.To(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "pg"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "pg"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "pg", Image: "postgres:16"}}},
			},
		},
		Status: appsv1.StatefulSetStatus{CurrentRevision: "pg-rev2"},
	}
	crSTS1 := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "db",
			Name:            "pg-rev1",
			UID:             types.UID("cr-sts-1"),
			OwnerReferences: controller("StatefulSet", "pg"),
			Annotations:     map[string]string{render.ChangeCauseAnnotation: "init pg"},
		},
		Revision: 1,
		Data:     runtime.RawExtension{Raw: []byte(`{"spec":{"template":{"spec":{"containers":[{"name":"pg","image":"postgres:15"}]}}}}`)},
	}
	crSTS2 := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "db",
			Name:            "pg-rev2",
			UID:             types.UID("cr-sts-2"),
			OwnerReferences: controller("StatefulSet", "pg"),
		},
		Revision: 2,
		Data:     runtime.RawExtension{Raw: []byte(`{"spec":{"template":{"spec":{"containers":[{"name":"pg","image":"postgres:16"}]}}}}`)},
	}

	ds := &appsv1.DaemonSet{
		ObjectMeta: meta("ops", "agent", map[string]string{"app": "agent"}),
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "agent"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "agent"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "agent", Image: "agent:v2"}}},
			},
		},
	}
	crDS1 := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "ops",
			Name:            "agent-rev1",
			UID:             types.UID("cr-ds-1"),
			OwnerReferences: controller("DaemonSet", "agent"),
		},
		Revision: 1,
		Data:     runtime.RawExtension{Raw: []byte(`{"spec":{"template":{"spec":{"containers":[{"name":"agent","image":"agent:v1"}]}}}}`)},
	}
	crDS2 := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "ops",
			Name:            "agent-rev2",
			UID:             types.UID("cr-ds-2"),
			OwnerReferences: controller("DaemonSet", "agent"),
		},
		Revision: 2,
		Data:     runtime.RawExtension{Raw: []byte(`{"spec":{"template":{"spec":{"containers":[{"name":"agent","image":"agent:v2"}]}}}}`)},
	}

	f := newRollbackFixture(t, []runtime.Object{sts, crSTS1, crSTS2, ds, crDS1, crDS2})

	// StatefulSet rollback.
	stsKind := f.kind(resource.StatefulSets)
	p := f.plan(IDRollback, target(stsKind, map[string]string{"revision": "1"}, ref("db", "pg")))
	wantContains(t, p.Preview.Diff, "-      - image: postgres:16", "+      - image: postgres:15")
	if _, err := f.run(IDRollback, target(stsKind, map[string]string{"revision": "1"}, ref("db", "pg"))); err != nil {
		t.Fatal(err)
	}
	gotSTS, _ := f.c.Kube.AppsV1().StatefulSets("db").Get(t.Context(), "pg", metav1.GetOptions{})
	if img := gotSTS.Spec.Template.Spec.Containers[0].Image; img != "postgres:15" {
		t.Fatalf("sts image = %q, want postgres:15", img)
	}

	// DaemonSet rollback.
	dsKind := f.kind(resource.DaemonSets)
	if _, err := f.run(IDRollback, target(dsKind, map[string]string{"revision": Auto}, ref("ops", "agent"))); err != nil {
		t.Fatal(err)
	}
	gotDS, _ := f.c.Kube.AppsV1().DaemonSets("ops").Get(t.Context(), "agent", metav1.GetOptions{})
	if img := gotDS.Spec.Template.Spec.Containers[0].Image; img != "agent:v1" {
		t.Fatalf("ds image = %q, want agent:v1", img)
	}
}

func TestPauseAndResume(t *testing.T) {
	d1 := deployment("payments", "api", 3)
	d2 := deployment("payments", "worker", 2)
	d2.Spec.Paused = true

	f := newRollbackFixture(t, []runtime.Object{d1, d2})
	deployKind := f.kind(resource.Deployments)

	// Applies only to Deployments.
	pa := &pauseAction{env: newEnv(f.deps), pause: true}
	if !pa.Applies(deployKind) {
		t.Fatal("pause must apply to deployments")
	}
	if pa.Applies(f.kind(resource.StatefulSets)) || pa.Applies(f.kind(resource.DaemonSets)) {
		t.Fatal("pause must apply only to deployments")
	}

	// Single preview shows diff.
	p := f.plan(IDPause, target(deployKind, nil, ref("payments", "api")))
	wantContains(t, p.Preview.Summary, "Pause rollout", "payments/api")
	wantContains(t, p.Preview.Diff, "-  paused: false", "+  paused: true")

	// Single no-op preview notes already paused.
	p = f.plan(IDPause, target(deployKind, nil, ref("payments", "worker")))
	wantContains(t, p.Preview.Summary, "already paused (no change)")
	if p.Preview.Diff != "" {
		t.Fatalf("expected empty diff for no-op pause, got %q", p.Preview.Diff)
	}

	// Multi pause.
	res, err := f.run(IDPause, target(deployKind, nil, ref("payments", "api"), ref("payments", "worker")))
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, res.Message, "Paused 2 deployments")
	got1, _ := f.c.Kube.AppsV1().Deployments("payments").Get(t.Context(), "api", metav1.GetOptions{})
	if !got1.Spec.Paused {
		t.Fatal("api should be paused")
	}

	// Resume single.
	p = f.plan(IDResume, target(deployKind, nil, ref("payments", "api")))
	wantContains(t, p.Preview.Summary, "Resume rollout")
	wantContains(t, p.Preview.Diff, "-  paused: true", "+  paused: false")
	res, err = f.run(IDResume, target(deployKind, nil, ref("payments", "api")))
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, res.Message, "Resumed deployment payments/api")
	got1, _ = f.c.Kube.AppsV1().Deployments("payments").Get(t.Context(), "api", metav1.GetOptions{})
	if got1.Spec.Paused {
		t.Fatal("api should be resumed")
	}

	// Already running no-op.
	p = f.plan(IDResume, target(deployKind, nil, ref("payments", "api")))
	wantContains(t, p.Preview.Summary, "already running (no change)")

	if !slices.Contains([]string{"p"}, pa.Descriptor().Key) {
		t.Fatalf("unexpected pause key %q", pa.Descriptor().Key)
	}
	if !strings.EqualFold((&pauseAction{pause: false}).Descriptor().ID, IDResume) {
		t.Fatal("resume ID mismatch")
	}
}
