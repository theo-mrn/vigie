package host

import (
	"encoding/json"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

func TestWireObject(t *testing.T) {
	perms, err := protocol.ParsePermissions([]string{"k8s:read:pods", "k8s:read:secrets"})
	if err != nil {
		t.Fatal(err)
	}
	m := metav1.ObjectMeta{Name: "a", Namespace: "n", UID: "u", Labels: map[string]string{"app": "x"}, ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubectl"}}}
	pod := &corev1.Pod{ObjectMeta: m, Spec: corev1.PodSpec{NodeName: "node-1"}}
	secret := &corev1.Secret{ObjectMeta: m, Data: map[string][]byte{"password": []byte("hunter2")}}
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(secret)
	if err != nil {
		t.Fatal(err)
	}
	dynamic := &unstructured.Unstructured{Object: content}
	for _, c := range []struct {
		name          string
		kind          resource.Kind
		obj           runtime.Object
		fields        []string
		want, without []string
	}{
		{"whole", resource.Pods, pod, nil, []string{`"Pod"`, "node-1", `"x"`}, []string{"kubectl"}},
		{"one field", resource.Pods, pod, []string{"spec.nodeName"}, []string{`"Pod"`, "node-1"}, []string{`"x"`}},
		{"metadata", resource.Pods, pod, []string{"metadata.labels"}, []string{`"Pod"`, `"v1"`, `"x"`}, []string{"node-1", "PartialObjectMetadata"}},
		{"secret", resource.Secrets, secret, nil, []string{"password", protocol.MaskedValue}, []string{"aHVudGVyMg", "kubectl"}},
		{"secret by field", resource.Secrets, secret, []string{"data"}, []string{"password", protocol.MaskedValue}, []string{"aHVudGVyMg"}},
		{"unstructured secret", resource.Secrets, dynamic, nil, []string{"password", protocol.MaskedValue}, []string{"aHVudGVyMg", "kubectl"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := c.obj.DeepCopyObject()
			o, err := WireObject(c.kind, c.obj, perms, c.fields)
			if err != nil || o.Name != "a" || o.Namespace != "n" || o.UID != "u" {
				t.Fatalf("%+v, %v", o, err)
			}
			for _, s := range c.want {
				if !strings.Contains(string(o.Raw), s) {
					t.Errorf("%s is not in %s", s, o.Raw)
				}
			}
			for _, s := range c.without {
				if strings.Contains(string(o.Raw), s) {
					t.Errorf("%s is in %s", s, o.Raw)
				}
			}
			a, _ := json.Marshal(before)
			if b, _ := json.Marshal(c.obj); string(a) != string(b) {
				t.Errorf("the object was modified: %s", b)
			}
		})
	}
}

// Converting only the fields asked for gives what converting everything
// gives.
func TestWireObjectPartial(t *testing.T) {
	perms, err := protocol.ParsePermissions([]string{"k8s:read:pods", "k8s:read:nodes"})
	if err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "n", UID: "u", Labels: map[string]string{"app": "x"},
			OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "rs"}}, ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubectl"}}},
		Spec: corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: "app", Image: "nginx:1",
			Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resourceQuantity("100m")}}}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "app", RestartCount: 3,
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, FinishedAt: metav1.Now()}}}}},
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1", Labels: map[string]string{"zone": "a"}},
		Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{corev1.ResourceCPU: resourceQuantity("4")}}}
	for _, c := range []struct {
		kind   resource.Kind
		obj    runtime.Object
		fields []string
	}{
		{resource.Pods, pod, []string{"status.containerStatuses"}},
		{resource.Pods, pod, []string{"spec.containers.resources", "spec.containers.name", "metadata.labels"}},
		{resource.Pods, pod, []string{"metadata.ownerReferences", "spec.nodeName", "status.phase"}},
		{resource.Pods, pod, []string{"spec.nothing", "status"}},
		{resource.Pods, pod, []string{"nothing"}}, // not a field: the converter decides
		{resource.Nodes, node, []string{"status.allocatable", "metadata.labels"}},
	} {
		got, err := WireObject(c.kind, c.obj, perms, c.fields)
		if err != nil {
			t.Fatal(err)
		}
		full, err := ToUnstructured(c.kind, c.obj)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := json.Marshal(protocol.SelectFields(protocol.PrepareContent(full, c.kind.ID(), nil), c.fields))
		if string(got.Raw) != string(want) {
			t.Errorf("%s %v:\n got %s\nwant %s", c.kind.ID(), c.fields, got.Raw, want)
		}
	}
}

func resourceQuantity(s string) resourceapi.Quantity { return resourceapi.MustParse(s) }
