package cache

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	toolscache "k8s.io/client-go/tools/cache"
)

// LastAppliedAnnotation is written by `kubectl apply`; it holds a full copy of
// the object (Secret values included) and is dropped from the cache.
const LastAppliedAnnotation = corev1.LastAppliedConfigAnnotation

// Transform is the mandatory transform applied to every object before it
// enters the cache (ARCHITECTURE.md §5.3, §7.4):
//   - metadata.managedFields is dropped;
//   - the kubectl last-applied-configuration annotation is dropped;
//   - Secrets keep their keys only: every value is emptied and stringData removed.
//
// It handles typed and unstructured objects and mutates them in place (the
// informer hands over freshly decoded objects).
func Transform(obj any) (any, error) {
	if _, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
		return obj, nil
	}
	if m, err := meta.Accessor(obj); err == nil {
		m.SetManagedFields(nil)
		if ann := m.GetAnnotations(); ann != nil {
			if _, ok := ann[LastAppliedAnnotation]; ok {
				delete(ann, LastAppliedAnnotation)
				if len(ann) == 0 {
					ann = nil
				}
				m.SetAnnotations(ann)
			}
		}
	}
	switch o := obj.(type) {
	case *corev1.Secret:
		StripSecret(o)
	case *unstructured.Unstructured:
		if isUnstructuredSecret(o) {
			StripUnstructuredSecret(o)
		}
	}
	return obj, nil
}

// StripSecret empties every value of a Secret, keeping the keys.
func StripSecret(s *corev1.Secret) {
	for k := range s.Data {
		s.Data[k] = nil
	}
	s.StringData = nil
}

// StripUnstructuredSecret empties every value of an unstructured Secret,
// keeping the keys.
func StripUnstructuredSecret(u *unstructured.Unstructured) {
	if data, ok := u.Object["data"].(map[string]any); ok {
		for k := range data {
			data[k] = ""
		}
	} else {
		delete(u.Object, "data")
	}
	delete(u.Object, "stringData")
}

func isUnstructuredSecret(u *unstructured.Unstructured) bool {
	if u.GetKind() != "Secret" {
		return false
	}
	av := u.GetAPIVersion()
	return av == "v1" || av == ""
}
