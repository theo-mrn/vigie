package sdk

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// Object is a Kubernetes object received from Vigie, as unstructured JSON.
//
// Its content is present only if the plugin holds a k8s:read permission for
// the kind; otherwise only the reference fields are set and every Field is
// empty. Secret values are masked unless the plugin holds k8s:secrets.
// Objects are immutable and safe for concurrent use.
type Object struct {
	Kind            string
	Namespace       string
	Name            string
	UID             string
	ResourceVersion string

	raw    json.RawMessage
	parsed *parsedContent
}

type parsedContent struct {
	once  sync.Once
	value map[string]any
	err   error
}

// FromWire converts a protocol object.
func FromWire(o protocol.Object) Object {
	return Object{
		Kind: o.Kind, Namespace: o.Namespace, Name: o.Name, UID: o.UID,
		ResourceVersion: o.ResourceVersion, raw: o.Raw, parsed: &parsedContent{},
	}
}

func fromWireList(in []protocol.Object) []Object {
	out := make([]Object, len(in))
	for i, o := range in {
		out[i] = FromWire(o)
	}
	return out
}

// NewObject builds an Object from its JSON content (apiVersion, kind,
// metadata…), for tests and for objects a plugin builds itself. kind is the
// kind ID ("pods"); the reference fields are read from metadata.
func NewObject(kind string, content []byte) (Object, error) {
	var meta struct {
		Metadata struct {
			Name            string `json:"name"`
			Namespace       string `json:"namespace"`
			UID             string `json:"uid"`
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(content, &meta); err != nil {
		return Object{}, fmt.Errorf("sdk: object content: %w", err)
	}
	m := meta.Metadata
	return FromWire(protocol.Object{
		Ref:             protocol.Ref{Kind: kind, Namespace: m.Namespace, Name: m.Name, UID: m.UID},
		ResourceVersion: m.ResourceVersion,
		Raw:             append(json.RawMessage(nil), content...),
	}), nil
}

// Ref returns the object's reference.
func (o Object) Ref() Ref {
	return Ref{Kind: o.Kind, Namespace: o.Namespace, Name: o.Name, UID: o.UID}
}

// Wire returns the object in its protocol form.
func (o Object) Wire() protocol.Object {
	return protocol.Object{Ref: o.Ref(), ResourceVersion: o.ResourceVersion, Raw: o.raw}
}

// Raw returns the object's JSON content, nil when absent.
func (o Object) Raw() json.RawMessage { return o.raw }

// HasContent reports whether the object carries its content.
func (o Object) HasContent() bool { return len(o.raw) > 0 }

// Decode unmarshals the content into v, typically a typed Kubernetes
// object (k8s.io/api) or your own struct.
func (o Object) Decode(v any) error {
	if !o.HasContent() {
		return errors.New("sdk: object has no content (missing k8s:read permission?)")
	}
	if err := json.Unmarshal(o.raw, v); err != nil {
		return fmt.Errorf("sdk: decode %s: %w", o.Ref(), err)
	}
	return nil
}

// DecodeAs unmarshals the object's content into a new T.
func DecodeAs[T any](o Object) (T, error) {
	var v T
	err := o.Decode(&v)
	return v, err
}

func (o Object) content() map[string]any {
	if o.parsed == nil || !o.HasContent() {
		return nil
	}
	o.parsed.once.Do(func() {
		dec := json.NewDecoder(bytes.NewReader(o.raw))
		dec.UseNumber()
		o.parsed.err = dec.Decode(&o.parsed.value)
	})
	return o.parsed.value
}

// Lookup returns the value at a path in the object's content and whether
// it exists. Values are map[string]any, []any, string, bool, json.Number or
// nil.
//
// Paths are dot-separated keys with optional list indexes and quoted keys
// for keys containing dots:
//
//	status.sync.status
//	spec.containers[0].image
//	metadata.labels['app.kubernetes.io/name']
//	metadata.annotations["example.com/owner"]
func (o Object) Lookup(path string) (any, bool) {
	segs, err := parsePath(path)
	if err != nil {
		return nil, false
	}
	root := o.content()
	if root == nil {
		return nil, false
	}
	var cur any = root
	for _, s := range segs {
		switch c := cur.(type) {
		case map[string]any:
			if s.isIndex {
				return nil, false
			}
			v, ok := c[s.key]
			if !ok {
				return nil, false
			}
			cur = v
		case []any:
			if !s.isIndex || s.index < 0 || s.index >= len(c) {
				return nil, false
			}
			cur = c[s.index]
		default:
			return nil, false
		}
	}
	return cur, true
}

// Field returns the value at path as text: strings as is, numbers and
// booleans formatted, lists and maps as compact JSON, and "" for missing
// values or invalid paths. See [Object.Lookup] for the path syntax.
func (o Object) Field(path string) string {
	v, ok := o.Lookup(path)
	if !ok {
		return ""
	}
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case json.Number:
		return t.String()
	case bool:
		return strconv.FormatBool(t)
	default:
		b, _ := json.Marshal(t)
		return string(b)
	}
}

// Has reports whether path exists in the object's content.
func (o Object) Has(path string) bool {
	_, ok := o.Lookup(path)
	return ok
}

// Labels returns metadata.labels (nil when absent).
func (o Object) Labels() map[string]string { return o.stringMap("metadata.labels") }

// Annotations returns metadata.annotations (nil when absent).
func (o Object) Annotations() map[string]string { return o.stringMap("metadata.annotations") }

func (o Object) stringMap(path string) map[string]string {
	v, ok := o.Lookup(path)
	if !ok {
		return nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}

type pathSeg struct {
	key     string
	index   int
	isIndex bool
}

// parsePath parses `a.b[0]['c.d']["e"]`.
func parsePath(path string) ([]pathSeg, error) {
	var segs []pathSeg
	i := 0
	expectKey := true
	for i < len(path) {
		switch c := path[i]; c {
		case '.':
			if expectKey {
				return nil, fmt.Errorf("empty key at %d", i)
			}
			expectKey = true
			i++
		case '[':
			end := strings.IndexByte(path[i:], ']')
			if end < 0 {
				return nil, errors.New("unterminated [")
			}
			inner := path[i+1 : i+end]
			switch {
			case len(inner) >= 2 && (inner[0] == '\'' || inner[0] == '"') && inner[len(inner)-1] == inner[0]:
				segs = append(segs, pathSeg{key: inner[1 : len(inner)-1]})
			default:
				n, err := strconv.Atoi(inner)
				if err != nil {
					return nil, fmt.Errorf("invalid index %q", inner)
				}
				segs = append(segs, pathSeg{index: n, isIndex: true})
			}
			i += end + 1
			expectKey = false
		default:
			if !expectKey {
				return nil, fmt.Errorf("unexpected %q at %d", c, i)
			}
			j := i
			for j < len(path) && path[j] != '.' && path[j] != '[' {
				j++
			}
			segs = append(segs, pathSeg{key: path[i:j]})
			i = j
			expectKey = false
		}
	}
	if expectKey && len(segs) > 0 {
		return nil, errors.New("trailing dot")
	}
	if len(segs) == 0 {
		return nil, errors.New("empty path")
	}
	return segs, nil
}
