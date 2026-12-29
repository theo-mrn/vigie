package cache

import (
	"errors"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/theo-mrn/vigie/internal/core/cache/cachetest"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock { return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func pod(ns, name string, labels map[string]string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: ns, Name: name, UID: types.UID("uid-" + name), Labels: labels,
		ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubectl"}},
		Annotations:   map[string]string{LastAppliedAnnotation: `{"secret":"x"}`, "keep": "me"},
	}}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func newTestCache(t *testing.T, kube *fake.Clientset, opts Options) *Cache {
	t.Helper()
	if opts.SweepInterval == 0 {
		opts.SweepInterval = -1
	}
	c := New(kube, nil, opts)
	t.Cleanup(c.Stop)
	return c
}

func TestOnDemandStartAndTransform(t *testing.T) {
	kube := cachetest.CopyWatched(fake.NewClientset(pod("a", "p1", nil), pod("b", "p2", nil)))
	c := newTestCache(t, kube, Options{})
	if c.Running() != 0 {
		t.Fatalf("informers started before use: %d", c.Running())
	}
	waitFor(t, "sync", func() bool { return c.HasSynced(resource.Pods, "") })
	if !c.IsRunning(resource.Pods, "") {
		t.Fatal("pods informer not running cluster-wide")
	}
	objs, err := c.List(resource.Pods, "")
	if err != nil || len(objs) != 2 {
		t.Fatalf("List = %d, %v", len(objs), err)
	}
	objs, _ = c.List(resource.Pods, "a")
	if len(objs) != 1 {
		t.Fatalf("namespace index: got %d objects", len(objs))
	}
	p := objs[0].(*corev1.Pod)
	if p.ManagedFields != nil {
		t.Error("managedFields kept")
	}
	if _, ok := p.Annotations[LastAppliedAnnotation]; ok {
		t.Error("last-applied annotation kept")
	}
	if p.Annotations["keep"] != "me" {
		t.Error("other annotations dropped")
	}
	got, err := c.Get(resource.Pods, "b", "p2")
	if err != nil || got.(*corev1.Pod).Name != "p2" {
		t.Fatalf("Get = %v, %v", got, err)
	}
	if _, err := c.Get(resource.Pods, "b", "nope"); !apierrors.IsNotFound(err) {
		t.Fatalf("Get missing = %v, want NotFound", err)
	}
}

func TestSecretValuesNeverCached(t *testing.T) {
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "s", Annotations: map[string]string{
			LastAppliedAnnotation: `{"stringData":{"password":"hunter2"}}`,
		}},
		Data:       map[string][]byte{"password": []byte("hunter2"), "user": []byte("admin")},
		StringData: map[string]string{"token": "abc"},
	}
	kube := cachetest.CopyWatched(fake.NewClientset(sec))
	c := newTestCache(t, kube, Options{})
	waitFor(t, "sync", func() bool { return c.HasSynced(resource.Secrets, "a") })
	obj, err := c.Get(resource.Secrets, "a", "s")
	if err != nil {
		t.Fatal(err)
	}
	s := obj.(*corev1.Secret)
	if len(s.Data) != 2 {
		t.Fatalf("keys lost: %v", s.Data)
	}
	for k, v := range s.Data {
		if len(v) != 0 {
			t.Errorf("value of %q kept", k)
		}
	}
	if s.StringData != nil || len(s.Annotations) != 0 {
		t.Errorf("stringData/annotations kept: %v %v", s.StringData, s.Annotations)
	}
}

func TestTransformUnstructuredSecret(t *testing.T) {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]any{
			"name": "s", "managedFields": []any{map[string]any{"manager": "x"}},
			"annotations": map[string]any{LastAppliedAnnotation: "x"},
		},
		"data":       map[string]any{"password": "aHVudGVyMg=="},
		"stringData": map[string]any{"k": "v"},
	}}
	if _, err := Transform(u); err != nil {
		t.Fatal(err)
	}
	if u.Object["data"].(map[string]any)["password"] != "" {
		t.Error("value kept")
	}
	if _, ok := u.Object["stringData"]; ok {
		t.Error("stringData kept")
	}
	if u.GetManagedFields() != nil || u.GetAnnotations() != nil {
		t.Error("metadata not cleaned")
	}
}

func TestIdleTTLStopAndRestart(t *testing.T) {
	clock := newClock()
	kube := cachetest.CopyWatched(fake.NewClientset(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "cm"}}, pod("a", "p", nil)))
	c := newTestCache(t, kube, Options{Now: clock.Now, IdleTTL: time.Minute})
	waitFor(t, "sync", func() bool { return c.HasSynced(resource.ConfigMaps, "") && c.HasSynced(resource.Pods, "") })

	ch, unsub := c.Subscribe(resource.ConfigMaps, "")
	clock.Advance(2 * time.Minute)
	c.Sweep()
	if !c.IsRunning(resource.ConfigMaps, "") {
		t.Fatal("informer with a subscriber was stopped")
	}
	unsub()
	if _, ok := <-ch; ok {
		// a pending notification may be drained first
		if _, ok := <-ch; ok {
			t.Fatal("channel not closed on unsubscribe")
		}
	}
	clock.Advance(2 * time.Minute)
	c.Sweep()
	if c.IsRunning(resource.ConfigMaps, "") {
		t.Fatal("idle informer still running")
	}
	if !c.IsRunning(resource.Pods, "") {
		t.Fatal("hot pods informer stopped")
	}
	// Restart on demand.
	waitFor(t, "restart", func() bool { return c.HasSynced(resource.ConfigMaps, "a") })
	objs, _ := c.List(resource.ConfigMaps, "a")
	if len(objs) != 1 {
		t.Fatalf("after restart: %d objects", len(objs))
	}
}

func TestSubscriptionSurvivesRestartAndCoalesces(t *testing.T) {
	clock := newClock()
	kube := cachetest.CopyWatched(fake.NewClientset())
	c := newTestCache(t, kube, Options{Now: clock.Now, IdleTTL: time.Minute})
	ch, unsub := c.Subscribe(resource.ConfigMaps, "a")
	defer unsub()
	waitFor(t, "sync", func() bool { return c.HasSynced(resource.ConfigMaps, "a") })
	drain(ch)

	// Force a restart: drop the subscriber's protection by stopping manually.
	c.mu.Lock()
	for k, e := range c.entries {
		e.close()
		delete(c.entries, k)
	}
	c.mu.Unlock()
	waitFor(t, "restart", func() bool { return c.HasSynced(resource.ConfigMaps, "a") })
	drain(ch)

	for i := range 50 {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "cm" + string(rune('a'+i%26)) + string(rune('a'+i/26))}}
		if _, err := kube.CoreV1().ConfigMaps("a").Create(t.Context(), cm, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("no notification after restart")
	}
	waitFor(t, "all objects", func() bool { objs, _ := c.List(resource.ConfigMaps, "a"); return len(objs) == 50 })
	if len(ch) > 1 {
		t.Fatal("channel holds more than one notification")
	}
	// Other namespaces do not wake this subscriber.
	// client-go polls HasSynced every 100ms, so the sync notification of the
	// restarted informer may still be on its way: let it through first.
	for quiet := false; !quiet; {
		select {
		case <-ch:
		case <-time.After(250 * time.Millisecond):
			quiet = true
		}
	}
	if _, err := kube.CoreV1().ConfigMaps("b").Create(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "b", Name: "x"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ch:
		t.Fatal("notified for another namespace")
	case <-time.After(100 * time.Millisecond):
	}
}

func drain(ch <-chan struct{}) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func TestForbiddenFallbackToNamespace(t *testing.T) {
	kube := cachetest.CopyWatched(fake.NewClientset(pod("a", "p1", nil), pod("b", "p2", nil)))
	kube.PrependReactor("list", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() == "" {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("no"))
		}
		return false, nil, nil
	})
	c := newTestCache(t, kube, Options{})
	ch, unsub := c.Subscribe(resource.Pods, "")
	defer unsub()
	waitFor(t, "forbidden", func() bool { return c.Forbidden(resource.Pods, "") })
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("no notification on forbidden")
	}
	if _, err := c.List(resource.Pods, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("List all = %v, want ErrForbidden", err)
	}
	waitFor(t, "namespace sync", func() bool { return c.HasSynced(resource.Pods, "a") })
	if !c.IsRunning(resource.Pods, "a") || c.IsRunning(resource.Pods, "") {
		t.Fatal("expected a per-namespace informer only")
	}
	objs, err := c.List(resource.Pods, "a")
	if err != nil || len(objs) != 1 {
		t.Fatalf("List a = %d, %v", len(objs), err)
	}
	c.ResetForbidden()
	if c.Forbidden(resource.Pods, "") {
		// retried immediately: still forbidden once the reflector answers
		t.Log("still forbidden right after reset (expected until the list fails again)")
	}
	waitFor(t, "forbidden again", func() bool { return c.Forbidden(resource.Pods, "") })
}

func TestDynamicInformerForCRD(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "vigie.test", Version: "v1", Resource: "widgets"}
	k := resource.Kind{GVR: gvr, GVK: gvr.GroupVersion().WithKind("Widget"), Namespaced: true, CRD: true}
	w := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "vigie.test/v1", "kind": "Widget",
		"metadata": map[string]any{"name": "w1", "namespace": "a", "managedFields": []any{map[string]any{"manager": "x"}}},
	}}
	dyn := cachetest.CopyWatched(dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "WidgetList"}, w))
	c := New(cachetest.CopyWatched(fake.NewClientset()), dyn, Options{SweepInterval: -1})
	defer c.Stop()
	waitFor(t, "sync", func() bool { return c.HasSynced(k, "a") })
	objs, err := c.List(k, "a")
	if err != nil || len(objs) != 1 {
		t.Fatalf("List = %d, %v", len(objs), err)
	}
	u := objs[0].(*unstructured.Unstructured)
	if u.GetManagedFields() != nil {
		t.Error("managedFields kept on unstructured")
	}
}

func TestStopClosesSubscriptions(t *testing.T) {
	c := New(cachetest.CopyWatched(fake.NewClientset()), nil, Options{})
	ch, unsub := c.Subscribe(resource.Pods, "")
	c.Stop()
	for range ch {
	}
	unsub()
	if _, err := c.List(resource.Pods, ""); !errors.Is(err, ErrStopped) {
		t.Fatalf("List after Stop = %v", err)
	}
	ch2, _ := c.Subscribe(resource.Pods, "")
	if _, ok := <-ch2; ok {
		t.Fatal("subscription after Stop not closed")
	}
}

func TestCountNeverStartsAnInformer(t *testing.T) {
	kube := cachetest.CopyWatched(fake.NewClientset(pod("a", "p1", nil), pod("a", "p2", nil), pod("b", "p3", nil)))
	c := newTestCache(t, kube, Options{})
	if _, ok := c.Count(resource.Pods, "a"); ok {
		t.Fatal("count without a running informer")
	}
	if c.Running() != 0 {
		t.Fatalf("Count started an informer: %d running", c.Running())
	}
	waitFor(t, "sync", func() bool { return c.HasSynced(resource.Pods, "") })
	for ns, want := range map[string]int{"": 3, "a": 2, "b": 1, "zz": 0} {
		if n, ok := c.Count(resource.Pods, ns); !ok || n != want {
			t.Errorf("Count(pods, %q) = %d, %v; want %d", ns, n, ok, want)
		}
	}
	if _, ok := c.Count(resource.Nodes, ""); ok || c.IsRunning(resource.Nodes, "") {
		t.Fatal("count of an unwatched kind")
	}
}

func TestPeekListAndCachedKinds(t *testing.T) {
	kube := cachetest.CopyWatched(fake.NewClientset(pod("a", "p1", nil), pod("a", "p2", nil), pod("b", "p3", nil)))
	c := newTestCache(t, kube, Options{})
	if objs, ok := c.PeekList(resource.Pods, "a"); ok || len(objs) != 0 {
		t.Fatal("PeekList before sync must return false")
	}
	if got := c.CachedKinds(); len(got) != 0 {
		t.Fatalf("CachedKinds before sync = %v", got)
	}
	if c.Running() != 0 {
		t.Fatalf("PeekList/CachedKinds started an informer: %d running", c.Running())
	}
	waitFor(t, "sync", func() bool { return c.HasSynced(resource.Pods, "") })
	for ns, want := range map[string]int{"": 3, "a": 2, "b": 1, "zz": 0} {
		objs, ok := c.PeekList(resource.Pods, ns)
		if !ok || len(objs) != want {
			t.Errorf("PeekList(pods, %q) = %d, %v; want %d", ns, len(objs), ok, want)
		}
	}
	kinds := c.CachedKinds()
	if len(kinds) != 1 || kinds[0].ID() != resource.Pods.ID() {
		t.Fatalf("CachedKinds = %v, want [pods]", kinds)
	}
}
