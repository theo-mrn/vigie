// Package fixture loads Kubernetes YAML fixtures for the security tests.
// It is imported by tests only.
package fixture

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/scheme"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Object is a decoded fixture object with its kind.
type Object struct {
	Kind resource.Kind
	Obj  k8sruntime.Object
}

// RepoRoot returns the repository root (where go.mod lives).
func RepoRoot(t testing.TB) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("fixture: cannot locate source file")
	}
	// internal/core/security/internal/fixture/fixture.go → 5 levels up.
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "..", "..")
}

// Load decodes every document of a multi-document YAML file, relative to
// the repository root, with the client-go scheme.
func Load(t testing.TB, rel string) []Object {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(RepoRoot(t), rel))
	if err != nil {
		t.Fatalf("fixture: read %s: %v", rel, err)
	}
	r := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	dec := scheme.Codecs.UniversalDeserializer()
	var out []Object
	for {
		doc, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("fixture: split %s: %v", rel, err)
		}
		if len(bytes.TrimSpace(doc)) == 0 || isComment(doc) {
			continue
		}
		obj, gvk, err := dec.Decode(doc, nil, nil)
		if err != nil {
			t.Fatalf("fixture: decode %s: %v", rel, err)
		}
		out = append(out, Object{Kind: KindFor(*gvk), Obj: obj})
	}
	return out
}

func isComment(doc []byte) bool {
	for _, line := range bytes.Split(doc, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) > 0 && line[0] != '#' {
			return false
		}
	}
	return true
}

// ReplicationControllers is not among resource.Builtins.
var replicationControllers = resource.Kind{
	GVR:        schema.GroupVersionResource{Version: "v1", Resource: "replicationcontrollers"},
	GVK:        schema.GroupVersionKind{Version: "v1", Kind: "ReplicationController"},
	Namespaced: true,
}

// KindFor maps a GVK to its resource.Kind (well-known kinds only).
func KindFor(gvk schema.GroupVersionKind) resource.Kind {
	if gvk.Kind == "ReplicationController" {
		return replicationControllers
	}
	for _, k := range resource.Builtins() {
		if k.GVK.Group == gvk.Group && k.GVK.Kind == gvk.Kind {
			return k
		}
	}
	return resource.Kind{GVK: gvk, GVR: gvk.GroupVersion().WithResource(gvk.Kind)}
}

// LoadUnstructured decodes every document of a multi-document YAML file,
// relative to the repository root, as unstructured objects (custom
// resources the client-go scheme does not know).
func LoadUnstructured(t testing.TB, rel string) []*unstructured.Unstructured {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(RepoRoot(t), rel))
	if err != nil {
		t.Fatalf("fixture: read %s: %v", rel, err)
	}
	r := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	var out []*unstructured.Unstructured
	for {
		doc, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("fixture: split %s: %v", rel, err)
		}
		if len(bytes.TrimSpace(doc)) == 0 || isComment(doc) {
			continue
		}
		u := &unstructured.Unstructured{}
		if err := utilyaml.Unmarshal(doc, &u.Object); err != nil {
			t.Fatalf("fixture: decode %s: %v", rel, err)
		}
		out = append(out, u)
	}
	return out
}
