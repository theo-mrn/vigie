package render

import (
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestDeploymentRevisions(t *testing.T) {
	created := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   "payments",
			Name:        "api",
			UID:         "uid-deploy",
			Annotations: map[string]string{DeploymentRevisionAnnotation: "3"},
		},
	}

	makeRS := func(name, rev, ownerUID string, controller bool, image, hash, cause string, desired, ready int32, ageMin int) *appsv1.ReplicaSet {
		return &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:         "payments",
				Name:              name,
				UID:               types.UID("uid-" + name),
				CreationTimestamp: metav1.NewTime(created.Add(time.Duration(ageMin) * time.Minute)),
				Annotations: map[string]string{
					DeploymentRevisionAnnotation: rev,
					ChangeCauseAnnotation:        cause,
				},
				OwnerReferences: []metav1.OwnerReference{{
					UID:        types.UID(ownerUID),
					Kind:       "Deployment",
					Name:       "api",
					Controller: ptr.To(controller),
				}},
			},
			Spec: appsv1.ReplicaSetSpec{
				Replicas: ptr.To(desired),
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{"app": "api", PodTemplateHashLabel: hash},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "app", Image: image}},
					},
				},
			},
			Status: appsv1.ReplicaSetStatus{ReadyReplicas: ready},
		}
	}

	rss := []*appsv1.ReplicaSet{
		makeRS("api-v1", "1", "uid-deploy", true, "nginx:1.25", "hash1", "initial", 0, 0, 1),
		makeRS("api-v3", "3", "uid-deploy", true, "nginx:1.27", "hash3", "upgrade", 3, 3, 3),
		makeRS("api-v2", "2", "uid-deploy", false, "nginx:1.26", "hash2", "fix timeout", 0, 0, 2),
		makeRS("other-v1", "10", "uid-other", true, "busybox:1", "hashX", "unrelated", 1, 1, 4),
		nil,
	}

	revs := DeploymentRevisions(deploy, rss)
	if len(revs) != 3 {
		t.Fatalf("got %d revisions, want 3", len(revs))
	}
	if revs[0].Number != 3 || !revs[0].Current || revs[0].Replicas != "3/3" {
		t.Fatalf("rev[0] = %+v", revs[0])
	}
	if revs[1].Number != 2 || revs[1].Current || revs[1].ChangeCause != "fix timeout" {
		t.Fatalf("rev[1] = %+v", revs[1])
	}
	if revs[2].Number != 1 || revs[2].Current || !slices.Equal(revs[2].Images, []string{"nginx:1.25"}) {
		t.Fatalf("rev[2] = %+v", revs[2])
	}
	for _, r := range revs {
		if r.Ref.Kind != resource.ReplicaSets.ID() {
			t.Errorf("unexpected ref kind %q", r.Ref.Kind)
		}
		if strings.Contains(r.TemplateYAML, PodTemplateHashLabel) {
			t.Errorf("revision %d YAML still contains %s:\n%s", r.Number, PodTemplateHashLabel, r.TemplateYAML)
		}
	}

	// Fallback when Deployment has no revision annotation: highest revision is current.
	deployNoAnn := deploy.DeepCopy()
	deployNoAnn.Annotations = nil
	fallback := DeploymentRevisions(deployNoAnn, rss)
	if len(fallback) != 3 || !fallback[0].Current || fallback[1].Current || fallback[2].Current {
		t.Fatalf("fallback current flags = [%v, %v, %v]", fallback[0].Current, fallback[1].Current, fallback[2].Current)
	}
	if got := DeploymentRevisions(nil, rss); got != nil {
		t.Fatalf("nil deployment returned %v", got)
	}
}

func TestControllerRevisions(t *testing.T) {
	created := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	crs := []*appsv1.ControllerRevision{
		{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:         "db",
				Name:              "pg-rev1",
				UID:               "cr-1",
				CreationTimestamp: metav1.NewTime(created),
				Annotations:       map[string]string{ChangeCauseAnnotation: "init"},
				OwnerReferences:   []metav1.OwnerReference{{UID: "uid-sts", Kind: "StatefulSet", Name: "pg"}},
			},
			Revision: 1,
			Data: runtime.RawExtension{Raw: []byte(
				`{"spec":{"template":{"$patch":"replace","spec":{"containers":[{"name":"pg","image":"postgres:15"}]}}}}`,
			)},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:         "db",
				Name:              "pg-rev2",
				UID:               "cr-2",
				CreationTimestamp: metav1.NewTime(created.Add(time.Minute)),
				Annotations:       map[string]string{ChangeCauseAnnotation: "bump pg"},
				OwnerReferences:   []metav1.OwnerReference{{UID: "uid-sts", Kind: "StatefulSet", Name: "pg"}},
			},
			Revision: 2,
			Data: runtime.RawExtension{Raw: []byte(
				`{"spec":{"template":{"$patch":"replace","spec":{"containers":[{"name":"pg","image":"postgres:16"}]}}}}`,
			)},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       "db",
				Name:            "other-rev9",
				UID:             "cr-other",
				OwnerReferences: []metav1.OwnerReference{{UID: "uid-other", Kind: "StatefulSet", Name: "other"}},
			},
			Revision: 9,
		},
		nil,
	}

	revs := ControllerRevisions("uid-sts", "pg-rev1", crs)
	if len(revs) != 2 {
		t.Fatalf("got %d revisions, want 2", len(revs))
	}
	if revs[0].Number != 2 || revs[0].Current || !slices.Equal(revs[0].Images, []string{"postgres:16"}) {
		t.Fatalf("rev[0] = %+v", revs[0])
	}
	if revs[1].Number != 1 || !revs[1].Current || revs[1].ChangeCause != "init" {
		t.Fatalf("rev[1] = %+v", revs[1])
	}
	for _, r := range revs {
		if r.Ref.Kind != resource.ControllerRevisions.ID() {
			t.Errorf("unexpected ref kind %q", r.Ref.Kind)
		}
		if strings.Contains(r.TemplateYAML, "$patch") {
			t.Errorf("revision %d YAML still contains $patch:\n%s", r.Number, r.TemplateYAML)
		}
	}

	// Fallback when currentRevName is empty: highest revision is current.
	fallback := ControllerRevisions("uid-sts", "", crs)
	if !fallback[0].Current || fallback[1].Current {
		t.Fatalf("fallback current flags = [%v, %v]", fallback[0].Current, fallback[1].Current)
	}
	if got := ControllerRevisions("", "", crs); got != nil {
		t.Fatalf("empty owner UID returned %v", got)
	}
}

func TestRevisionDiff(t *testing.T) {
	tests := []struct {
		name     string
		from, to string
		wantNone bool
		contains []string
	}{
		{
			name:     "identical",
			from:     "image: nginx:1.27\n",
			to:       "image: nginx:1.27\n",
			wantNone: true,
		},
		{
			name:     "image changed",
			from:     "spec:\n  containers:\n  - image: nginx:1.27\n    name: app\n",
			to:       "spec:\n  containers:\n  - image: nginx:1.26\n    name: app\n",
			contains: []string{"--- rev 3", "+++ rev 2", "-  - image: nginx:1.27", "+  - image: nginx:1.26"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := RevisionDiff("rev 3", "rev 2", tc.from, tc.to)
			if tc.wantNone {
				if got != "" {
					t.Fatalf("want empty diff, got %q", got)
				}
				return
			}
			for _, sub := range tc.contains {
				if !strings.Contains(got, sub) {
					t.Fatalf("diff %q does not contain %q", got, sub)
				}
			}
		})
	}
}
