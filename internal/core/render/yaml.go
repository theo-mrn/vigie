package render

import (
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

// MaskedValue replaces every Secret value in YAML and details.
const MaskedValue = "••••••"

// errNilObject is returned by ToYAML for a nil object.
var errNilObject = errors.New("render: nil object")

// ToYAML renders an object as YAML for display: apiVersion/kind set from gvk
// (informer objects have an empty TypeMeta), metadata.managedFields and the
// last-applied-configuration annotation removed, and every Secret value
// (data, stringData) replaced by MaskedValue whatever the cache holds.
// Works for typed and unstructured objects. The input object is never
// modified (it comes from the shared cache): the work is done on a copy.
// Keys are sorted, so the output is stable.
func ToYAML(obj runtime.Object, gvk schema.GroupVersionKind) (string, error) {
	if obj == nil {
		return "", errNilObject
	}
	content, err := copyContent(obj)
	if err != nil {
		return "", err
	}
	if !gvk.Empty() {
		content["apiVersion"] = gvk.GroupVersion().String()
		content["kind"] = gvk.Kind
	}
	cleanMetadata(content)
	if isSecret(obj, gvk, content) {
		maskSecretValues(content)
	}
	out, err := yaml.Marshal(content)
	if err != nil {
		return "", fmt.Errorf("render: marshal %s to YAML: %w", gvk.Kind, err)
	}
	return string(out), nil
}

// copyContent returns a JSON-like deep copy of obj.
func copyContent(obj runtime.Object) (map[string]any, error) {
	if u, ok := obj.(runtime.Unstructured); ok {
		c := u.UnstructuredContent()
		if c == nil {
			return map[string]any{}, nil
		}
		return runtime.DeepCopyJSON(c), nil
	}
	// The converter builds a new map tree, but deep-copy first anyway: it
	// must never be able to touch the cached object.
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj.DeepCopyObject())
	if err != nil {
		return nil, fmt.Errorf("render: convert %T to unstructured: %w", obj, err)
	}
	return m, nil
}

// cleanMetadata drops managedFields and the last-applied annotation.
func cleanMetadata(content map[string]any) {
	md, ok := content["metadata"].(map[string]any)
	if !ok {
		return
	}
	delete(md, "managedFields")
	if ann, ok := md["annotations"].(map[string]any); ok {
		delete(ann, lastApplied)
		if len(ann) == 0 {
			delete(md, "annotations")
		}
	}
}

// isSecret reports whether the object is a core/v1 Secret, by Go type, by
// the gvk given by the caller or by the content's own apiVersion/kind.
func isSecret(obj runtime.Object, gvk schema.GroupVersionKind, content map[string]any) bool {
	if _, ok := obj.(*corev1.Secret); ok {
		return true
	}
	if gvk.Group == "" && gvk.Kind == "Secret" {
		return true
	}
	kind, _ := content["kind"].(string)
	apiVersion, _ := content["apiVersion"].(string)
	return kind == "Secret" && (apiVersion == "v1" || apiVersion == "")
}

// maskSecretValues replaces every value of data and stringData.
func maskSecretValues(content map[string]any) {
	for _, field := range [...]string{"data", "stringData"} {
		switch m := content[field].(type) {
		case map[string]any:
			for k := range m {
				m[k] = MaskedValue
			}
		case nil:
		default:
			// Unexpected shape: drop it rather than risk showing a value.
			content[field] = MaskedValue
		}
	}
}
