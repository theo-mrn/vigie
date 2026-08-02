package builtin

import (
	"context"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

const testSecret = "hunter2-do-not-leak"

func copyFixture(t *testing.T) *fixture {
	return newFixture(t, []runtime.Object{
		&corev1.Secret{ObjectMeta: meta("payments", "db", nil), Data: map[string][]byte{"password": []byte(testSecret), "user": []byte("admin")}},
		&corev1.Secret{ObjectMeta: meta("payments", "single", nil), Data: map[string][]byte{"token": []byte(testSecret)}},
		&corev1.Secret{ObjectMeta: meta("payments", "bin", nil), Data: map[string][]byte{"blob": {0xff, 0xfe, 0x00}}},
		deployment("payments", "api", 3),
	}, nil)
}

func TestCopyName(t *testing.T) {
	f := copyFixture(t)
	res, err := f.run(IDCopyName, target(f.kind(resource.Deployments), nil, ref("payments", "api"), ref("payments", "web")))
	if err != nil || res.Copy != "api\nweb" {
		t.Fatalf("copy = %q, %v", res.Copy, err)
	}
	row := resource.ContainerRef(resource.Ref{Kind: resource.Pods.ID(), Namespace: "payments", Name: "api-1"}, "app")
	res, err = f.run(IDCopyName, target(resource.Containers, nil, row))
	if err != nil || res.Copy != "app" {
		t.Fatalf("container copy = %q, %v", res.Copy, err)
	}
	if len(f.audit.all()) != 0 {
		t.Fatal("copy-name must not be audited")
	}
}

func TestCopyYAMLMasksSecrets(t *testing.T) {
	f := copyFixture(t)
	res, err := f.run(IDCopyYAML, target(f.kind(resource.Secrets), nil, ref("payments", "db"), ref("payments", "single")))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Copy, testSecret) || strings.Contains(res.Copy, "aHVudGVy") {
		t.Fatalf("secret value leaked:\n%s", res.Copy)
	}
	wantContains(t, res.Copy, "kind: Secret", "name: db", "---\n", "name: single")
	res, err = f.run(IDCopyYAML, target(f.kind(resource.Deployments), nil, ref("payments", "api")))
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, res.Copy, "apiVersion: apps/v1", "kind: Deployment", "replicas: 3")
	if (&copyYAMLAction{}).Applies(resource.Containers) {
		t.Fatal("copy-yaml: containers are not API objects")
	}
}

func TestCopySecretValue(t *testing.T) {
	f := copyFixture(t)
	secrets := f.kind(resource.Secrets)
	p := f.plan(IDCopySecret, target(secrets, map[string]string{"key": "password"}, ref("payments", "db")))
	if strings.Contains(p.Preview.Summary, testSecret) || !p.Action.Audit || p.Confirm != action.ConfirmNone {
		t.Fatalf("plan = %+v", p)
	}
	res, err := f.exec.Execute(context.Background(), p)
	if err != nil || res.Copy != testSecret {
		t.Fatalf("copy = %q, %v", res.Copy, err)
	}
	if strings.Contains(res.Message, testSecret) {
		t.Fatal("value in message")
	}
	e := f.audit.all()
	if len(e) != 1 || e[0].ActionID != IDCopySecret || e[0].Result != "ok" {
		t.Fatalf("audit = %+v", e)
	}
	for _, v := range e[0].Params {
		if strings.Contains(v, testSecret) {
			t.Fatal("value in audit")
		}
	}

	res, err = f.run(IDCopySecret, target(secrets, nil, ref("payments", "single")))
	if err != nil || res.Copy != testSecret {
		t.Fatalf("auto key: %q, %v", res.Copy, err)
	}
	_, err = f.run(IDCopySecret, target(secrets, nil, ref("payments", "db")))
	wantErrContains(t, err, "several keys (password, user)")
	_, err = f.run(IDCopySecret, target(secrets, map[string]string{"key": "nope"}, ref("payments", "db")))
	wantErrContains(t, err, `no key "nope"`)
	_, err = f.run(IDCopySecret, target(secrets, nil, ref("payments", "bin")))
	wantErrContains(t, err, "binary")
	forbid(f.c.Kube, "get", "secrets", "")
	_, err = f.run(IDCopySecret, target(secrets, map[string]string{"key": "password"}, ref("payments", "db")))
	wantErrContains(t, err, "forbidden: you cannot get secrets in payments")
}

func TestTriggerCronJob(t *testing.T) {
	cj := &batchv1.CronJob{
		ObjectMeta: meta("tooling", "report", nil),
		Spec: batchv1.CronJobSpec{
			Schedule: "0 * * * *",
			Suspend:  ptr.To(true),
			JobTemplate: batchv1.JobTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"team": "data"}, Annotations: map[string]string{"x": "y"}},
				Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers:    []corev1.Container{{Name: "r", Image: "busybox"}},
				}}},
			},
		},
	}
	long := cj.DeepCopy()
	long.Name = strings.Repeat("a", 60)
	f := newFixture(t, []runtime.Object{cj, long}, nil)
	cjs := f.kind(resource.CronJobs)
	p := f.plan(IDTriggerCron, target(cjs, nil, ref("tooling", "report")))
	wantContains(t, p.Preview.Summary, "Create job tooling/report-manual-<random>", "suspended")
	res, err := f.run(IDTriggerCron, target(cjs, nil, ref("tooling", "report")))
	if err != nil {
		t.Fatal(err)
	}
	jobs, _ := f.c.Kube.BatchV1().Jobs("tooling").List(context.Background(), metav1.ListOptions{})
	if len(jobs.Items) != 1 {
		t.Fatalf("jobs = %d", len(jobs.Items))
	}
	j := jobs.Items[0]
	wantContains(t, res.Message, "Created job tooling/"+j.Name)
	if !strings.HasPrefix(j.Name, "report-manual-") || len(j.Name) != len("report-manual-")+5 {
		t.Fatalf("name = %q", j.Name)
	}
	if j.Annotations[InstantiateAnnotation] != "manual" || j.Annotations["x"] != "y" || j.Labels["team"] != "data" {
		t.Fatalf("meta = %+v", j.ObjectMeta)
	}
	if len(j.OwnerReferences) != 1 || j.OwnerReferences[0].Kind != "CronJob" || j.OwnerReferences[0].Name != "report" || !*j.OwnerReferences[0].Controller {
		t.Fatalf("owner = %+v", j.OwnerReferences)
	}
	if j.Spec.Template.Spec.Containers[0].Image != "busybox" {
		t.Fatal("spec not copied")
	}
	if _, err := f.run(IDTriggerCron, target(cjs, nil, ref("tooling", long.Name))); err != nil {
		t.Fatal(err)
	}
	jobs, _ = f.c.Kube.BatchV1().Jobs("tooling").List(context.Background(), metav1.ListOptions{})
	for _, j := range jobs.Items {
		if len(j.Name) > 63 {
			t.Fatalf("job name too long: %q", j.Name)
		}
	}
	forbid(f.c.Kube, "create", "jobs", "")
	_, err = f.run(IDTriggerCron, target(cjs, nil, ref("tooling", "report")))
	wantErrContains(t, err, "forbidden: you cannot create jobs in tooling")
}
