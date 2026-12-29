package protocol

import (
	"regexp"
	"strings"
)

var fieldPathRE = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)

// ValidFieldPath reports whether s is a path of [K8sListParams.Fields]:
// names separated by dots.
func ValidFieldPath(s string) bool { return len(s) <= 256 && fieldPathRE.MatchString(s) }

// SelectFields returns the object reduced to the given paths, apiVersion,
// kind, metadata.name and metadata.namespace. A path goes through lists:
// "spec.containers.name" is the name of every container. Paths that do not
// exist are left out. The result shares its values with content.
func SelectFields(content map[string]any, paths []string) map[string]any {
	tree := fieldTree{}
	for _, p := range append([]string{"apiVersion", "kind", "metadata.name", "metadata.namespace"}, paths...) {
		tree.add(strings.Split(p, "."))
	}
	out, _ := tree.apply(content).(map[string]any)
	return out
}

// fieldTree holds the wanted names of a level; nil means all of the value.
type fieldTree map[string]fieldTree

func (t fieldTree) add(path []string) {
	sub, seen := t[path[0]]
	switch {
	case len(path) == 1:
		t[path[0]] = nil
	case seen && sub == nil: // already wanted whole
	default:
		if sub == nil {
			sub = fieldTree{}
			t[path[0]] = sub
		}
		sub.add(path[1:])
	}
}

func (t fieldTree) apply(v any) any {
	if t == nil {
		return v
	}
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for name, sub := range t {
			if e, ok := v[name]; ok {
				if e = sub.apply(e); e != nil {
					out[name] = e
				}
			}
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = t.apply(e)
		}
		return out
	}
	return nil
}
