package builtin

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func deleteFixture(t *testing.T) *fixture {
	managed := runningPod("payments", "api-7f9c-abcde", map[string]string{"app": "api"})
	managed.OwnerReferences = controller("ReplicaSet", "api-7f9c")
	sts := runningPod("payments", "db-0", nil)
	sts.OwnerReferences = controller("StatefulSet", "db")
	return newFixture(t, []runtime.Object{
		deployment("payments", "api", 3),
		replicaSet("payments", "api-7f9c", "api"),
		managed,
		sts,
		runningPod("payments", "debug", nil),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "payments"}},
	}, nil)
}

func TestDeletePreviewConsequences(t *testing.T) {
	f := deleteFixture(t)
	pods := f.kind(resource.Pods)
	p := f.plan(IDDelete, target(pods, nil, ref("payments", "api-7f9c-abcde"), ref("payments", "db-0"), ref("payments", "debug")))
	if p.Confirm != action.ConfirmYesNo || !p.Action.Destructive {
		t.Fatalf("plan = %+v", p)
	}
	wantContains(t, p.Preview.Summary,
		"Delete 3 pods (context test)",
		"managed by ReplicaSet api-7f9c (Deployment api): a replacement pod will be created",
		"db-0: managed by StatefulSet db: it will be recreated with the same name",
		"debug: not managed by a controller: it will NOT be recreated",
		"cannot be undone")

	p = f.plan(IDDelete, target(f.kind(resource.Deployments), nil, ref("payments", "api")))
	wantContains(t, p.Preview.Summary, "its ReplicaSets and 1 pod will be deleted")

	p = f.plan(IDDelete, target(f.kind(resource.Namespaces), nil, resource.Ref{Name: "payments"}))
	wantContains(t, p.Preview.Summary, "EVERY object in the namespace is deleted", "3 pods", "1 deployment")
}

func TestDeleteRunBackgroundPropagation(t *testing.T) {
	f := deleteFixture(t)
	var policies []metav1.DeletionPropagation
	var graces []*int64
	f.dyn.PrependReactor("delete", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		opts := a.(k8stesting.DeleteActionImpl).DeleteOptions
		if opts.PropagationPolicy != nil {
			policies = append(policies, *opts.PropagationPolicy)
		}
		graces = append(graces, opts.GracePeriodSeconds)
		return false, nil, nil
	})
	res, err := f.run(IDDelete, target(f.kind(resource.Pods), nil, ref("payments", "debug")))
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, res.Message, "Deleted pod payments/debug")
	if len(policies) != 1 || policies[0] != metav1.DeletePropagationBackground || graces[0] != nil {
		t.Fatalf("delete options: %v %v", policies, graces)
	}
	_, err = f.dyn.Resource(resource.Pods.GVR).Namespace("payments").Get(context.Background(), "debug", metav1.GetOptions{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("pod still there: %v", err)
	}
	if e := f.audit.all(); len(e) != 1 || e[0].ActionID != IDDelete || e[0].Result != "ok" {
		t.Fatalf("audit = %+v", e)
	}

	// Force delete: grace period 0.
	res, err = f.run(IDDeleteForce, target(f.kind(resource.Pods), nil, ref("payments", "db-0")))
	if err != nil {
		t.Fatal(err)
	}
	if len(graces) != 2 || graces[1] == nil || *graces[1] != 0 {
		t.Fatalf("force delete grace = %v", graces)
	}
	wantContains(t, res.Message, "Deleted pod payments/db-0")
}

func TestDeleteMultiPartialForbidden(t *testing.T) {
	f := deleteFixture(t)
	forbid(f.dyn, "delete", "pods", "db-0")
	res, err := f.run(IDDelete, target(f.kind(resource.Pods), nil, ref("payments", "debug"), ref("payments", "db-0")))
	wantErrContains(t, err, "deleted 1 of 2 pods", "forbidden: you cannot delete pods in payments")
	wantContains(t, res.Message, "Deleted 1 pods")
}

func TestDeleteSingleForbidden(t *testing.T) {
	f := deleteFixture(t)
	forbid(f.dyn, "delete", "pods", "")
	_, err := f.run(IDDelete, target(f.kind(resource.Pods), nil, ref("payments", "debug")))
	wantErrContains(t, err, "forbidden: you cannot delete pods in payments")
}

func TestDeleteForcePreview(t *testing.T) {
	f := deleteFixture(t)
	p := f.plan(IDDeleteForce, target(f.kind(resource.Pods), nil, ref("payments", "db-0")))
	wantContains(t, p.Preview.Summary, "FORCE delete", "WARNING", "same identity")
}

func TestDeleteApplies(t *testing.T) {
	a := &deleteAction{}
	noDelete := resource.Pods
	noDelete.Verbs = []string{"get", "list"}
	if a.Applies(noDelete) || a.Applies(resource.Containers) || !a.Applies(resource.Deployments) {
		t.Fatal("Applies mismatch")
	}
	if (&deleteForceAction{}).Applies(resource.Deployments) {
		t.Fatal("force delete is for pods only")
	}
}

func TestDeleteWrongContext(t *testing.T) {
	f := deleteFixture(t)
	tg := target(f.kind(resource.Pods), nil, ref("payments", "debug"))
	tg.Context = "other"
	_, err := f.exec.Plan(context.Background(), IDDelete, tg)
	wantErrContains(t, err, `unknown context "other"`)
}

func TestDeletePreviewReverseRefImpact(t *testing.T) {
	d := deployment("payments", "api", 2)
	d.Spec.Template.Spec.ServiceAccountName = "api-sa"
	d.Spec.Template.Spec.Volumes = []corev1.Volume{
		{Name: "cfg", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "api-cfg"}}}},
		{Name: "sec", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "api-sec"}}},
		{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "api-pvc"}}},
	}
	pod := runningPod("payments", "api-1", map[string]string{"app": "api"})
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "api-svc"},
		Spec:       corev1.ServiceSpec{Selector: map[string]string{"app": "api"}},
	}
	ing := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "api-ing"},
		Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{
			Host: "api.local",
			IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
				Paths: []networkingv1.HTTPIngressPath{{Path: "/", Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: "api-svc"}}}},
			}},
		}}},
	}
	f := newFixture(t, []runtime.Object{d, pod, svc, ing}, nil)
	for _, tc := range []struct {
		k    resource.Kind
		name string
		want []string
	}{
		{resource.Secrets, "api-sec", []string{"referenced by 1 Deployment (api)", "may fail to start"}},
		{resource.ConfigMaps, "api-cfg", []string{"referenced by 1 Deployment (api)", "may fail to start"}},
		{resource.ServiceAccounts, "api-sa", []string{"referenced by 1 Deployment (api)"}},
		{resource.PersistentVolumeClaims, "api-pvc", []string{"referenced by 1 Deployment (api)"}},
		{resource.Services, "api-svc", []string{"referenced by 1 Pod (api-1)", "1 Ingress (api-ing)"}},
	} {
		p := f.plan(IDDelete, target(f.kind(tc.k), nil, ref("payments", tc.name)))
		wantContains(t, p.Preview.Summary, tc.want...)
	}
}
