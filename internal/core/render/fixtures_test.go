package render

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/yaml"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// testNow is the fixed clock of every render test.
var testNow = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

const fixturesDir = "../../../testdata/render"

// fixture is one decoded object with the kind it belongs to.
type fixture struct {
	Obj  runtime.Object
	GVK  schema.GroupVersionKind
	Kind resource.Kind
	Name string
}

// loadFixtures decodes every document of testdata/render/<file>. Types known
// to client-go's scheme are decoded as typed objects (like informers give
// them, with TypeMeta cleared); others become unstructured objects.
func loadFixtures(t testing.TB, file string) []fixture {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(fixturesDir, file))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	reader := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	decoder := scheme.Codecs.UniversalDeserializer()
	var out []fixture
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("split %s: %v", file, err)
		}
		if len(bytes.TrimSpace(doc)) == 0 || isCommentOnly(doc) {
			continue
		}
		obj, gvk, err := decoder.Decode(doc, nil, nil)
		if err != nil {
			j, jerr := yaml.YAMLToJSON(doc)
			if jerr != nil {
				t.Fatalf("yaml to json (%s): %v", file, jerr)
			}
			u := &unstructured.Unstructured{}
			if uerr := u.UnmarshalJSON(j); uerr != nil {
				t.Fatalf("decode %s: %v / %v", file, err, uerr)
			}
			obj = u
			g := u.GroupVersionKind()
			gvk = &g
		} else {
			// Informers hand out objects with an empty TypeMeta.
			obj.GetObjectKind().SetGroupVersionKind(schema.GroupVersionKind{})
		}
		m, ok := accessor(obj)
		if !ok {
			t.Fatalf("no metadata in %s", file)
		}
		out = append(out, fixture{Obj: obj, GVK: *gvk, Kind: kindForGVK(*gvk), Name: m.GetName()})
	}
	return out
}

func isCommentOnly(doc []byte) bool {
	for _, line := range bytes.Split(doc, []byte("\n")) {
		l := bytes.TrimSpace(line)
		if len(l) > 0 && l[0] != '#' {
			return false
		}
	}
	return true
}

// kindForGVK finds the well-known kind for a GVK, or builds a CRD kind.
func kindForGVK(gvk schema.GroupVersionKind) resource.Kind {
	for _, k := range resource.Builtins() {
		if k.GVK.Group == gvk.Group && k.GVK.Kind == gvk.Kind {
			return k
		}
	}
	if gvk.Group == "events.k8s.io" && gvk.Kind == "Event" {
		return resource.Kind{
			GVR: schema.GroupVersionResource{Group: "events.k8s.io", Version: "v1", Resource: "events"},
			GVK: gvk, Namespaced: true,
		}
	}
	return resource.Kind{
		GVR: gvk.GroupVersion().WithResource(lowerASCII(resource.Pluralize(gvk.Kind))),
		GVK: gvk, Namespaced: true, CRD: true,
	}
}

func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// findFixture returns the named object of the given kind ID.
func findFixture(t testing.TB, fx []fixture, kindID, name string) fixture {
	t.Helper()
	for _, f := range fx {
		if f.Kind.ID() == kindID && f.Name == name {
			return f
		}
	}
	t.Fatalf("fixture %s/%s not found", kindID, name)
	return fixture{}
}

func allFixtures(t testing.TB) []fixture {
	t.Helper()
	var all []fixture
	for _, f := range []string{"pods.yaml", "workloads.yaml", "network.yaml", "config.yaml", "cluster.yaml", "crds.yaml"} {
		all = append(all, loadFixtures(t, f)...)
	}
	return all
}

// cellsByID indexes a row's cells by column ID.
func cellsByID(cols []Column, row Row) map[string]Cell {
	m := make(map[string]Cell, len(cols))
	for i, c := range cols {
		if i < len(row.Cells) {
			m[c.ID] = row.Cells[i]
		}
	}
	return m
}

func mt(s string) metav1.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return metav1.NewTime(t)
}
