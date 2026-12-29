package cachetest

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestCopyWatched(t *testing.T) {
	c := CopyWatched(fake.NewClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "a", Name: "p", Labels: map[string]string{"app": "web"},
	}}))
	// No resource version: what exists is delivered first.
	w, err := c.CoreV1().Pods("a").Watch(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	e := <-w.ResultChan()
	pod, ok := e.Object.(*corev1.Pod)
	if !ok {
		t.Fatalf("event = %+v", e)
	}
	pod.Labels["app"] = "changed by the watcher"
	got, err := c.CoreV1().Pods("a").Get(t.Context(), "p", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Labels["app"] != "web" {
		t.Errorf("the watcher changed the stored object: %v", got.Labels)
	}
}
