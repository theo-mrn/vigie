package posture

import (
	"regexp"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	vres "github.com/theo-mrn/vigie/internal/core/resource"
)

func owner(kind, name string) []metav1.OwnerReference {
	return []metav1.OwnerReference{{Kind: kind, Name: name, Controller: ptr.To(true)}}
}

func TestWorkloadAppName(t *testing.T) {
	pod := func(name string, labels map[string]string, owners []metav1.OwnerReference) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Labels: labels, OwnerReferences: owners}}
	}
	tests := []struct {
		name string
		kind vres.Kind
		obj  runtime.Object
		want string
	}{
		{"deployment pod", vres.Pods, pod("risky-54b768fcc8-ngrf5", map[string]string{"pod-template-hash": "54b768fcc8"},
			owner("ReplicaSet", "risky-54b768fcc8")), "risky"},
		{"replicaset pod without hash label", vres.Pods, pod("rs-x-abcde", nil, owner("ReplicaSet", "rs-x")), "rs-x"},
		{"statefulset pod", vres.Pods, pod("db-0", nil, owner("StatefulSet", "db")), "db"},
		{"daemonset pod", vres.Pods, pod("agent-x7k2p", nil, owner("DaemonSet", "agent")), "agent"},
		{"cronjob pod", vres.Pods, pod("backup-29012345-q2x7v", nil, owner("Job", "backup-29012345")), "backup"},
		{"job pod", vres.Pods, pod("migrate-v2-q2x7v", nil, owner("Job", "migrate-v2")), "migrate-v2"},
		{"short numeric job suffix kept", vres.Pods, pod("job-42-abc", nil, owner("Job", "job-42")), "job-42"},
		{"bare pod", vres.Pods, pod("debug", nil, nil), "debug"},
		{"unnamed pod", vres.Pods, pod("", nil, nil), "app"},
		{"replicaset of deployment", vres.ReplicaSets, &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
			Name: "api-7f9c", OwnerReferences: owner("Deployment", "api")}}, "api"},
		{"orphan replicaset with hash", vres.ReplicaSets, &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
			Name: "api-7f9c", Labels: map[string]string{"pod-template-hash": "7f9c"}}}, "api"},
		{"job of cronjob", vres.Jobs, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
			Name: "nightly-29012345", OwnerReferences: owner("CronJob", "nightly")}}, "nightly"},
		{"deployment", vres.Deployments, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "api"}}, "api"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, ok := WorkloadOf(tt.kind, tt.obj)
			if !ok {
				t.Fatal("not a workload")
			}
			if got := w.AppName(); got != tt.want {
				t.Errorf("AppName = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDefaultSAFixUsesWorkloadName(t *testing.T) {
	r := ruleByID(t, testOptions(), RuleDefaultSA)
	p := hardenedPod()
	p.Name = "risky-54b768fcc8-ngrf5"
	p.Labels = map[string]string{"pod-template-hash": "54b768fcc8"}
	p.OwnerReferences = owner("ReplicaSet", "risky-54b768fcc8")
	p.Spec.ServiceAccountName = "default"
	fs := r.Check(vres.Pods, p)
	if len(fs) != 1 {
		t.Fatalf("findings = %+v", fs)
	}
	if !regexp.MustCompile(`(?m)serviceAccountName: risky$`).MatchString(fs[0].Fix) {
		t.Errorf("fix must name the workload:\n%s", fs[0].Fix)
	}
	if strings.Contains(fs[0].Fix, "ngrf5") {
		t.Errorf("fix must not use the pod name:\n%s", fs[0].Fix)
	}
}
