package cache

import (
	"runtime"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func replica(name, owner, value string) *corev1.Pod {
	yes := true
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"app": "a"}, OwnerReferences: []metav1.OwnerReference{{UID: types.UID(owner), Controller: &yes}}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "app", Env: []corev1.EnvVar{{Name: "A", Value: value}},
			Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{"cpu": resource.MustParse("1")}},
		}}},
	}
}

func TestShare(t *testing.T) {
	var s sharer
	put := func(p *corev1.Pod) *corev1.Pod {
		want := p.DeepCopy()
		if _, err := s.transform(p); err != nil {
			t.Fatal(err)
		}
		if !equality.Semantic.DeepEqual(p, want) {
			t.Errorf("%s changed: %+v", want.Name, p)
		}
		return p
	}
	env := func(p *corev1.Pod) *corev1.EnvVar { return &p.Spec.Containers[0].Env[0] }
	a, b := put(replica("a", "1", "x")), put(replica("b", "1", "x"))
	if env(a) != env(b) {
		t.Error("two replicas do not share")
	}
	if other := put(replica("c", "1", "y")); env(other) == env(a) {
		t.Error("shared although different")
	}
	if other := put(replica("d", "2", "x")); env(other) == env(a) {
		t.Error("shared between controllers")
	}
	put(replica("e", "", "x"))
	if len(s.pods) != 2 {
		t.Errorf("%d models, want one per controller", len(s.pods))
	}

	// A controller without pods left is forgotten.
	runtime.KeepAlive(a)
	runtime.KeepAlive(b)
	runtime.GC()
	s.sweep = 1
	put(replica("f", "3", "x"))
	if len(s.pods) != 1 {
		t.Errorf("%d models, want the last one only", len(s.pods))
	}
}

// Subscribers to the data are not woken up by Notify.
func TestSubscribeData(t *testing.T) {
	c := &Cache{subs: map[string]map[uint64]*subscriber{}}
	ch := map[bool]chan struct{}{false: make(chan struct{}, 1), true: make(chan struct{}, 1)}
	c.subs["pods"] = map[uint64]*subscriber{1: {ch: ch[false]}, 2: {ch: ch[true], data: true}}
	c.wake("pods", "", false)
	if len(ch[false]) != 1 || len(ch[true]) != 0 {
		t.Error("Notify")
	}
	c.notify("pods", "x")
	if len(ch[true]) != 1 {
		t.Error("a change")
	}
}
