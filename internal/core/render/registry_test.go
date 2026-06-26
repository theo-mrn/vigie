package render

import (
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/duration"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestRegistryFallbackAndRegister(t *testing.T) {
	reg := NewRegistry()
	widget := resource.Kind{
		GVR: schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "widgets"},
		GVK: schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Widget"},
		CRD: true,
	}
	if _, ok := reg.For(widget).(genericRenderer); !ok {
		t.Fatalf("unknown kind must get the generic renderer, got %T", reg.For(widget))
	}
	crd := NewCRDRenderer([]PrinterColumn{{Name: "Phase", Type: "string", JSONPath: ".status.phase"}})
	reg.Register(widget.ID(), crd)
	if got := reg.For(widget); got != crd {
		t.Fatalf("registered CRD renderer not returned: %T", got)
	}
	reg.Register(widget.ID(), nil)
	if _, ok := reg.For(widget).(genericRenderer); !ok {
		t.Fatal("Register(nil) must remove the renderer")
	}
	if _, ok := reg.For(resource.Pods).(podRenderer); !ok {
		t.Fatal("pods must use the pod renderer")
	}
}

func TestRegistryConcurrent(t *testing.T) {
	reg := NewRegistry()
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for j := range 100 {
				reg.Register("x"+string(rune('a'+i)), NewCRDRenderer(nil))
				_ = reg.For(resource.Pods)
				_ = j
			}
		})
	}
	wg.Wait()
}

func TestGenericRenderer(t *testing.T) {
	g := genericRenderer{}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns", UID: "u1", CreationTimestamp: mt("2026-12-06T11:00:00Z")}}
	row := g.Row(cm, testNow)
	if row.Name != "c" || row.UID != "u1" || row.Cells[0].Text != "c" || row.Cells[1].Text != "60m" || row.Health != HealthUnknown {
		t.Errorf("typed row: %+v", row)
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "example.com/v1", "kind": "Widget",
		"metadata": map[string]any{"name": "w", "namespace": "ns", "creationTimestamp": "2026-12-06T10:00:00Z"},
		"status":   map[string]any{"phase": "Failed"},
	}}
	row = g.Row(u, testNow)
	if row.Name != "w" || row.Cells[1].Text != "120m" || row.Health != HealthBad {
		t.Errorf("unstructured row: %+v", row)
	}
	if d := g.Details(cm); len(d.Sections) == 0 || d.Sections[0].Title != "Metadata" {
		t.Errorf("typed details: %+v", d)
	}
	d := g.Details(u)
	if section(d, "Status") == nil {
		t.Errorf("unstructured details: %+v", d)
	}
	if row := g.Row(nil, testNow); len(row.Cells) != 2 {
		t.Errorf("nil row: %+v", row)
	}
}

// TestFormatAgeMatchesHumanDuration checks the allocation-light port
// against apimachinery's implementation.
func TestFormatAgeMatchesHumanDuration(t *testing.T) {
	var ds []time.Duration
	for s := -5; s < 200; s++ {
		ds = append(ds, time.Duration(s)*time.Second, time.Duration(s)*time.Second+500*time.Millisecond)
	}
	for m := 0; m < 600; m++ {
		ds = append(ds, time.Duration(m)*time.Minute, time.Duration(m)*time.Minute+17*time.Second)
	}
	for h := 0; h < 24*365*10; h += 7 {
		ds = append(ds, time.Duration(h)*time.Hour, time.Duration(h)*time.Hour+31*time.Minute)
	}
	for _, d := range ds {
		if got, want := FormatAge(testNow.Add(-d), testNow), duration.HumanDuration(d); got != want {
			t.Fatalf("FormatAge(%v) = %q, want %q", d, got, want)
		}
	}
	if FormatAge(time.Time{}, testNow) != "<unknown>" {
		t.Error("zero time must give <unknown>")
	}
}

func TestHealthString(t *testing.T) {
	for _, h := range []Health{HealthUnknown, HealthOK, HealthWarn, HealthBad, HealthDone} {
		if ParseHealth(h.String()) != h {
			t.Errorf("round trip %v", h)
		}
	}
}
