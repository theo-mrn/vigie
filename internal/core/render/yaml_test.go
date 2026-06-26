package render

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var secretGVK = schema.GroupVersionKind{Version: "v1", Kind: "Secret"}

// secretValues are the clear-text values of the db Secret fixture, in every
// encoding they could leak in.
var secretValues = []string{"hunter2", "aHVudGVyMg==", "admin", "YWRtaW4=", "s3cr3t-token", "czNjcjN0LXRva2Vu"}

func assertNoSecretValue(t *testing.T, out string) {
	t.Helper()
	for _, v := range secretValues {
		if strings.Contains(out, v) {
			t.Errorf("output leaks %q:\n%s", v, out)
		}
	}
}

func TestToYAMLMasksTypedSecret(t *testing.T) {
	fx := loadFixtures(t, "config.yaml")
	obj := findFixture(t, fx, "secrets", "db").Obj
	before := obj.DeepCopyObject()
	out, err := ToYAML(obj, secretGVK)
	if err != nil {
		t.Fatal(err)
	}
	assertNoSecretValue(t, out)
	for _, k := range []string{"password: " + MaskedValue, "username: " + MaskedValue, "token: " + MaskedValue} {
		if !strings.Contains(out, k) {
			t.Errorf("missing %q in:\n%s", k, out)
		}
	}
	if !strings.HasPrefix(out, "apiVersion: v1\n") || !strings.Contains(out, "\nkind: Secret\n") {
		t.Errorf("apiVersion/kind not set:\n%s", out)
	}
	if strings.Contains(out, lastApplied) {
		t.Errorf("last-applied annotation not removed:\n%s", out)
	}
	if !equality.Semantic.DeepEqual(before, obj) {
		t.Error("ToYAML mutated its input")
	}
}

func TestToYAMLMasksUnstructuredSecret(t *testing.T) {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name": "db", "namespace": "payments",
			"annotations":   map[string]any{lastApplied: `{"data":{"password":"aHVudGVyMg=="}}`},
			"managedFields": []any{map[string]any{"manager": "kubectl"}},
		},
		"data":       map[string]any{"password": "aHVudGVyMg==", "username": "YWRtaW4="},
		"stringData": map[string]any{"token": "s3cr3t-token"},
	}}
	before := u.DeepCopy()
	// Even with an empty gvk, the content's own kind triggers masking.
	for _, gvk := range []schema.GroupVersionKind{{}, secretGVK} {
		out, err := ToYAML(u, gvk)
		if err != nil {
			t.Fatal(err)
		}
		assertNoSecretValue(t, out)
		if strings.Contains(out, "managedFields") || strings.Contains(out, "annotations") {
			t.Errorf("metadata not cleaned:\n%s", out)
		}
		if strings.Count(out, MaskedValue) != 3 {
			t.Errorf("want 3 masked values:\n%s", out)
		}
	}
	if !equality.Semantic.DeepEqual(before.Object, u.Object) {
		t.Error("ToYAML mutated the unstructured input")
	}
}

func TestToYAMLMasksSecretWhateverTheGVK(t *testing.T) {
	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "x"},
		Data:       map[string][]byte{"password": []byte("hunter2")},
	}
	// A wrong gvk must not disable masking of a typed Secret.
	out, err := ToYAML(s, schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"})
	if err != nil {
		t.Fatal(err)
	}
	assertNoSecretValue(t, out)
	// Unexpected data shape is dropped, not shown.
	u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret", "data": "aHVudGVyMg=="}}
	out, err = ToYAML(u, schema.GroupVersionKind{})
	if err != nil {
		t.Fatal(err)
	}
	assertNoSecretValue(t, out)
}

func TestToYAMLTypedObject(t *testing.T) {
	fx := loadFixtures(t, "workloads.yaml")
	f := findFixture(t, fx, "deployments.apps", "api")
	obj := f.Obj
	obj.(metav1.Object).SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "kubectl"}})
	before := obj.DeepCopyObject()
	out, err := ToYAML(obj, f.Kind.GVK)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n") {
		t.Errorf("unexpected header:\n%s", out)
	}
	if strings.Contains(out, "managedFields") || strings.Contains(out, lastApplied) {
		t.Errorf("metadata not cleaned:\n%s", out)
	}
	if !strings.Contains(out, "deployment.kubernetes.io/revision: \"4\"") {
		t.Errorf("other annotations must be kept:\n%s", out)
	}
	if strings.Contains(out, MaskedValue) {
		t.Errorf("non-secret objects must not be masked")
	}
	again, err := ToYAML(obj, f.Kind.GVK)
	if err != nil || again != out {
		t.Errorf("output is not stable")
	}
	if !equality.Semantic.DeepEqual(before, obj) {
		t.Error("ToYAML mutated its input")
	}
	// ConfigMap data stays visible.
	cm := findFixture(t, loadFixtures(t, "config.yaml"), "configmaps", "api-config")
	out, err = ToYAML(cm.Obj, cm.Kind.GVK)
	if err != nil || !strings.Contains(out, "LOG_LEVEL: debug") {
		t.Errorf("configmap yaml: %v\n%s", err, out)
	}
}

func TestToYAMLErrors(t *testing.T) {
	if _, err := ToYAML(nil, secretGVK); err == nil {
		t.Error("nil object must fail")
	}
	var obj runtime.Object = &unstructured.Unstructured{}
	if out, err := ToYAML(obj, schema.GroupVersionKind{Group: "x.io", Version: "v1", Kind: "Thing"}); err != nil ||
		!strings.Contains(out, "apiVersion: x.io/v1") {
		t.Errorf("empty unstructured: %v %q", err, out)
	}
}
