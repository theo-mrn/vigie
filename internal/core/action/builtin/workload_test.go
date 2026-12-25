package builtin

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// scaleReactors serves the scale subresource of deployments from a counter.
func scaleReactors(f *fixture, replicas *int32, updates *[]int32) {
	f.c.Kube.PrependReactor("get", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "scale" {
			return false, nil, nil
		}
		return true, &autoscalingv1.Scale{
			ObjectMeta: metav1.ObjectMeta{Name: a.(k8stesting.GetAction).GetName(), Namespace: a.GetNamespace(), ResourceVersion: "7"},
			Spec:       autoscalingv1.ScaleSpec{Replicas: *replicas},
		}, nil
	})
	f.c.Kube.PrependReactor("update", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "scale" {
			return false, nil, nil
		}
		sc := a.(k8stesting.UpdateAction).GetObject().(*autoscalingv1.Scale)
		if sc.ResourceVersion != "7" {
			panic("scale update without the read resourceVersion")
		}
		*updates = append(*updates, sc.Spec.Replicas)
		*replicas = sc.Spec.Replicas
		return true, sc, nil
	})
}

func TestScale(t *testing.T) {
	f := newFixture(t, []runtime.Object{deployment("payments", "api", 3)}, nil)
	replicas, updates := int32(3), []int32{}
	scaleReactors(f, &replicas, &updates)
	deploy := f.kind(resource.Deployments)

	p := f.plan(IDScale, target(deploy, map[string]string{"replicas": "5"}, ref("payments", "api")))
	wantContains(t, p.Preview.Summary, "Scale deployment payments/api from 3 to 5 replicas")
	wantContains(t, p.Preview.Diff, "-  replicas: 3", "+  replicas: 5", "deployments.apps/payments/api (live)")

	// Default: the current count, a no-op.
	p = f.plan(IDScale, target(deploy, nil, ref("payments", "api")))
	wantContains(t, p.Preview.Summary, "No change", "3 replicas")
	if p.Preview.Diff != "" {
		t.Fatalf("no-op diff = %q", p.Preview.Diff)
	}

	res, err := f.run(IDScale, target(deploy, map[string]string{"replicas": "+2"}, ref("payments", "api")))
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, res.Message, "3 → 5 replicas")
	res, err = f.run(IDScale, target(deploy, map[string]string{"replicas": "0"}, ref("payments", "api")))
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, res.Message, "5 → 0")
	if len(updates) != 2 || updates[0] != 5 || updates[1] != 0 {
		t.Fatalf("updates = %v", updates)
	}
	p = f.plan(IDScale, target(deploy, map[string]string{"replicas": "2"}, ref("payments", "api")))
	wantContains(t, p.Preview.Summary, "from 0 to 2")

	_, err = f.exec.Plan(t.Context(), IDScale, target(deploy, map[string]string{"replicas": "lots"}, ref("payments", "api")))
	wantErrContains(t, err, `replicas: "lots" is not a number`)
	_, err = f.exec.Plan(t.Context(), IDScale, target(deploy, map[string]string{"replicas": "-9"}, ref("payments", "api")))
	wantErrContains(t, err, "negative")
}

func TestScaleWarnings(t *testing.T) {
	hpa := &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Name: "api-hpa", Namespace: "payments"},
		Spec:       autoscalingv2.HorizontalPodAutoscalerSpec{ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: "api"}},
	}
	f := newFixture(t, []runtime.Object{deployment("payments", "api", 3), hpa}, nil)
	replicas, updates := int32(3), []int32{}
	scaleReactors(f, &replicas, &updates)
	p := f.plan(IDScale, target(f.kind(resource.Deployments), map[string]string{"replicas": "0"}, ref("payments", "api")))
	wantContains(t, p.Preview.Summary, "scaling to 0 stops every pod", "HorizontalPodAutoscaler api-hpa")
}

func TestScaleForbidden(t *testing.T) {
	f := newFixture(t, []runtime.Object{deployment("payments", "api", 3)}, nil)
	replicas, updates := int32(3), []int32{}
	scaleReactors(f, &replicas, &updates)
	forbid(f.c.Kube, "update", "deployments", "")
	_, err := f.run(IDScale, target(f.kind(resource.Deployments), map[string]string{"replicas": "4"}, ref("payments", "api")))
	wantErrContains(t, err, "forbidden: you cannot scale deployments in payments")
}

// A status update between the read and the write is not a reason to give up;
// someone else changing the count is.
func TestScaleConflict(t *testing.T) {
	for name, tt := range map[string]struct {
		other   int32 // count found after the conflict
		updates int
		err     string
	}{
		"status only":   {other: 3, updates: 1},
		"count changed": {other: 7, err: "was modified meanwhile"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, []runtime.Object{deployment("payments", "api", 3)}, nil)
			replicas, updates := int32(3), []int32{}
			scaleReactors(f, &replicas, &updates)
			conflicts := 0
			f.c.Kube.PrependReactor("update", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
				if a.GetSubresource() != "scale" || conflicts > 0 {
					return false, nil, nil
				}
				conflicts++
				replicas = tt.other
				return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "apps", Resource: "deployments"}, "api", errors.New("modified"))
			})
			_, err := f.run(IDScale, target(f.kind(resource.Deployments), map[string]string{"replicas": "5"}, ref("payments", "api")))
			if tt.err != "" {
				wantErrContains(t, err, tt.err)
			} else if err != nil {
				t.Fatal(err)
			}
			if conflicts != 1 || len(updates) != tt.updates {
				t.Fatalf("conflicts = %d, updates = %v", conflicts, updates)
			}
		})
	}
}

func TestScaleApplies(t *testing.T) {
	a := &scaleAction{}
	if !a.Applies(resource.StatefulSets) || !a.Applies(resource.ReplicaSets) || a.Applies(resource.DaemonSets) || a.Applies(resource.Pods) {
		t.Fatal("Applies mismatch")
	}
}

func TestParseReplicas(t *testing.T) {
	for in, want := range map[string]int32{"": 3, "current": 3, "7": 7, "+1": 4, "-3": 0, " 2 ": 2} {
		got, err := parseReplicas(in, 3)
		if err != nil || got != want {
			t.Errorf("parseReplicas(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"-4", "x", "1.5", "20000"} {
		if _, err := parseReplicas(in, 3); err == nil {
			t.Errorf("parseReplicas(%q): want an error", in)
		}
	}
}

func TestRestart(t *testing.T) {
	paused := deployment("payments", "frozen", 1)
	paused.Spec.Paused = true
	sts := &appsv1.StatefulSet{ObjectMeta: meta("payments", "db", nil)}
	f := newFixture(t, []runtime.Object{deployment("payments", "api", 3), deployment("payments", "web", 2), paused, sts}, nil)
	var patches []string
	f.c.Kube.PrependReactor("patch", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		pa := a.(k8stesting.PatchAction)
		if pa.GetPatchType() != types.StrategicMergePatchType {
			t.Errorf("patch type = %s", pa.GetPatchType())
		}
		patches = append(patches, a.GetResource().Resource+"/"+pa.GetName()+" "+string(pa.GetPatch()))
		return false, nil, nil
	})
	deploy := f.kind(resource.Deployments)
	p := f.plan(IDRestart, target(deploy, nil, ref("payments", "api"), ref("payments", "web")))
	wantContains(t, p.Preview.Summary, "Rollout restart 2 deployments", "api: 3 replicas, strategy RollingUpdate")

	res, err := f.run(IDRestart, target(deploy, nil, ref("payments", "api"), ref("payments", "web")))
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, res.Message, "Restarted 2 deployments")
	if len(patches) != 2 {
		t.Fatalf("patches = %v", patches)
	}
	var body map[string]map[string]map[string]map[string]map[string]string
	_, raw, _ := strings.Cut(patches[0], " ")
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatal(err)
	}
	got := body["spec"]["template"]["metadata"]["annotations"][RestartedAtAnnotation]
	if got != f.now.Format(time.RFC3339) {
		t.Fatalf("restartedAt = %q", got)
	}

	// A paused deployment is refused, like kubectl.
	_, err = f.run(IDRestart, target(deploy, nil, ref("payments", "frozen")))
	wantErrContains(t, err, "paused", "rollout resume")
	p = f.plan(IDRestart, target(deploy, nil, ref("payments", "frozen")))
	wantContains(t, p.Preview.Summary, "paused")

	res, err = f.run(IDRestart, target(f.kind(resource.StatefulSets), nil, ref("payments", "db")))
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, res.Message, "Restarted statefulset payments/db")
	if (&restartAction{}).Applies(resource.ReplicaSets) {
		t.Fatal("replicasets cannot be restarted")
	}
}
