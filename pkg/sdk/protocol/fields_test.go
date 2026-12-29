package protocol

import (
	"encoding/json"
	"testing"
)

func TestSelectFields(t *testing.T) {
	const pod = `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"a","namespace":"n","labels":{"x":"y"},"uid":"u"},
		"spec":{"nodeName":"n1","containers":[{"name":"c1","image":"i","resources":{"requests":{"cpu":"1"}}},{"name":"c2","image":"j"}]}}`
	var content map[string]any
	if err := json.Unmarshal([]byte(pod), &content); err != nil {
		t.Fatal(err)
	}
	const base = `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"a","namespace":"n"}`
	for _, c := range []struct {
		paths []string
		want  string
	}{
		{nil, base + `}`},
		{[]string{"spec.missing", "status.phase", "spec.nodeName.x"}, base + `,"spec":{}}`},
		{[]string{"spec.containers.name", "spec.containers.resources.requests"},
			base + `,"spec":{"containers":[{"name":"c1","resources":{"requests":{"cpu":"1"}}},{"name":"c2"}]}}`},
		{[]string{"spec.nodeName", "spec", "spec.containers.name"},
			base + `,"spec":{"containers":[{"image":"i","name":"c1","resources":{"requests":{"cpu":"1"}}},{"image":"j","name":"c2"}],"nodeName":"n1"}}`},
	} {
		got, err := json.Marshal(SelectFields(content, c.paths))
		if err != nil || string(got) != c.want {
			t.Errorf("%v:\n got %s\nwant %s (%v)", c.paths, got, c.want, err)
		}
	}
	for p, want := range map[string]bool{"a.b": true, "metadata.ownerReferences": true, "": false, "a..b": false, ".a": false, "a[0]": false, "a b": false} {
		if ValidFieldPath(p) != want {
			t.Errorf("ValidFieldPath(%q) = %v", p, !want)
		}
	}
}
