package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// decoder walks a yaml.Node tree and the target value together, so that it
// can reject unknown keys and report every problem with its line and key
// path. yaml.v3's own KnownFields mode stops at the first error and names Go
// types in its messages; this walker aggregates and speaks in config keys.
type decoder struct {
	file string
	pos  map[string]position
	errs ErrorList
}

var durationType = reflect.TypeFor[time.Duration]()

// maxAliasDepth bounds alias resolution (an alias pointing to an alias…).
const maxAliasDepth = 32

func (d *decoder) errorf(n *yaml.Node, key, format string, args ...any) {
	e := &Error{File: d.file, Key: key, Msg: fmt.Sprintf(format, args...)}
	if n != nil {
		e.Line, e.Column = n.Line, n.Column
	}
	d.errs = append(d.errs, e)
}

var yamlLineRe = regexp.MustCompile(`line (\d+): `)

// syntaxError turns a yaml.v3 parse error into an Error with a line.
func (d *decoder) syntaxError(err error) {
	msg := strings.TrimPrefix(err.Error(), "yaml: ")
	e := &Error{File: d.file, Msg: "syntax error: " + msg}
	if m := yamlLineRe.FindStringSubmatchIndex(msg); m != nil {
		if line, convErr := strconv.Atoi(msg[m[2]:m[3]]); convErr == nil {
			e.Line = line
			e.Msg = "syntax error: " + msg[:m[0]] + msg[m[1]:]
		}
	}
	d.errs = append(d.errs, e)
}

func (d *decoder) decodeDocument(data []byte, cfg *Config) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return // empty file: defaults
		}
		d.syntaxError(err)
		return
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err == nil {
		d.errorf(&extra, "", "the file must contain a single YAML document")
		return
	}
	root := &doc
	if root.Kind == yaml.DocumentNode {
		if len(root.Content) == 0 {
			return
		}
		root = root.Content[0]
	}
	if isNull(root) {
		return
	}
	if resolveAlias(root).Kind != yaml.MappingNode {
		d.errorf(root, "", "the top level must be a mapping of settings")
		return
	}
	d.decode(root, reflect.ValueOf(cfg).Elem(), "")
}

func resolveAlias(n *yaml.Node) *yaml.Node {
	for i := 0; n != nil && n.Kind == yaml.AliasNode && i < maxAliasDepth; i++ {
		n = n.Alias
	}
	return n
}

func isNull(n *yaml.Node) bool {
	n = resolveAlias(n)
	return n == nil || (n.Kind == yaml.ScalarNode && n.Tag == "!!null")
}

// decode fills v from n. key is the path of v, used in messages.
func (d *decoder) decode(n *yaml.Node, v reflect.Value, key string) {
	n = resolveAlias(n)
	if n == nil || n.Kind == yaml.AliasNode {
		d.errorf(n, key, "alias chain too deep")
		return
	}
	if isNull(n) {
		return // unset: keep the default
	}
	if v.Type() == durationType {
		d.decodeDuration(n, v, key)
		return
	}
	switch v.Kind() {
	case reflect.Pointer:
		elem := reflect.New(v.Type().Elem())
		d.decode(n, elem.Elem(), key)
		v.Set(elem)
	case reflect.Struct:
		d.decodeStruct(n, v, key)
	case reflect.Map:
		d.decodeMap(n, v, key)
	case reflect.Slice:
		d.decodeSlice(n, v, key)
	case reflect.String:
		if n.Kind != yaml.ScalarNode {
			d.errorf(n, key, "expected a string, got %s", describe(n))
			return
		}
		v.SetString(n.Value)
	case reflect.Int:
		var i int
		if n.Kind != yaml.ScalarNode || n.Decode(&i) != nil {
			d.errorf(n, key, "expected an integer, got %s", describe(n))
			return
		}
		v.SetInt(int64(i))
	case reflect.Bool:
		var b bool
		if n.Kind != yaml.ScalarNode || n.Decode(&b) != nil {
			d.errorf(n, key, "expected true or false, got %s", describe(n))
			return
		}
		v.SetBool(b)
	case reflect.Interface: // free-form: the settings of a plugin
		var free any
		if err := n.Decode(&free); err != nil {
			d.errorf(n, key, "invalid value: %v", err)
			return
		}
		v.Set(reflect.ValueOf(free))
	default:
		d.errorf(n, key, "unsupported setting type %s", v.Type())
	}
}

func (d *decoder) decodeDuration(n *yaml.Node, v reflect.Value, key string) {
	if n.Kind != yaml.ScalarNode {
		d.errorf(n, key, "expected a duration such as 30s, 5m or 24h, got %s", describe(n))
		return
	}
	dur, err := time.ParseDuration(n.Value)
	if err != nil {
		d.errorf(n, key, "invalid duration %q (use a unit, e.g. 30s, 5m or 24h)", n.Value)
		return
	}
	v.SetInt(int64(dur))
}

func (d *decoder) decodeStruct(n *yaml.Node, v reflect.Value, key string) {
	if n.Kind != yaml.MappingNode {
		d.errorf(n, key, "expected a mapping, got %s", describe(n))
		return
	}
	t := v.Type()
	for i := 0; i+1 < len(n.Content); i += 2 {
		kn, vn := resolveAlias(n.Content[i]), n.Content[i+1]
		name, ok := d.mapKey(kn, key)
		if !ok {
			continue
		}
		idx, found := fieldIndex(t, name)
		if !found {
			d.errorf(kn, joinField(key, name), "unknown key%s", suggest(t, name))
			continue
		}
		child := joinField(key, name)
		d.pos[child] = position{kn.Line, kn.Column}
		d.decode(vn, v.Field(idx), child)
	}
}

func (d *decoder) decodeMap(n *yaml.Node, v reflect.Value, key string) {
	if n.Kind != yaml.MappingNode {
		d.errorf(n, key, "expected a mapping, got %s", describe(n))
		return
	}
	if v.IsNil() {
		v.Set(reflect.MakeMap(v.Type()))
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		kn, vn := resolveAlias(n.Content[i]), n.Content[i+1]
		name, ok := d.mapKey(kn, key)
		if !ok {
			continue
		}
		child := joinMapKey(key, name)
		d.pos[child] = position{kn.Line, kn.Column}
		elem := reflect.New(v.Type().Elem()).Elem()
		before := len(d.errs)
		d.decode(vn, elem, child)
		if len(d.errs) == before {
			v.SetMapIndex(reflect.ValueOf(name), elem)
		}
	}
}

func (d *decoder) decodeSlice(n *yaml.Node, v reflect.Value, key string) {
	if n.Kind != yaml.SequenceNode {
		d.errorf(n, key, "expected a list, got %s", describe(n))
		return
	}
	if len(n.Content) == 0 {
		v.SetZero()
		return
	}
	out := reflect.MakeSlice(v.Type(), len(n.Content), len(n.Content))
	for i, item := range n.Content {
		child := joinIndex(key, i)
		r := resolveAlias(item)
		if r != nil {
			d.pos[child] = position{r.Line, r.Column}
		}
		d.decode(item, out.Index(i), child)
	}
	v.Set(out)
}

// mapKey returns the string form of a mapping key.
func (d *decoder) mapKey(kn *yaml.Node, parent string) (string, bool) {
	if kn == nil || kn.Kind != yaml.ScalarNode {
		d.errorf(kn, parent, "mapping keys must be plain strings")
		return "", false
	}
	if kn.Value == "<<" && kn.Tag == "!!merge" {
		d.errorf(kn, parent, `merge keys ("<<") are not supported`)
		return "", false
	}
	return kn.Value, true
}

func fieldIndex(t reflect.Type, name string) (int, bool) {
	for i := range t.NumField() {
		if tagName(t.Field(i)) == name {
			return i, true
		}
	}
	return 0, false
}

func tagName(f reflect.StructField) string {
	name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
	return name
}

// suggest proposes the known key closest to a misspelled one.
func suggest(t reflect.Type, name string) string {
	known := make([]string, 0, t.NumField())
	for i := range t.NumField() {
		k := tagName(t.Field(i))
		if strings.EqualFold(k, name) || strings.EqualFold(strings.ReplaceAll(k, "-", ""), strings.ReplaceAll(name, "-", "")) {
			return fmt.Sprintf(" (did you mean %q?)", k)
		}
		known = append(known, k)
	}
	return " (known keys: " + strings.Join(known, ", ") + ")"
}

func describe(n *yaml.Node) string {
	switch n.Kind {
	case yaml.MappingNode:
		return "a mapping"
	case yaml.SequenceNode:
		return "a list"
	case yaml.ScalarNode:
		return strconv.Quote(n.Value)
	default:
		return "an unexpected value"
	}
}
