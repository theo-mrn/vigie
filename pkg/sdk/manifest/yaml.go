package manifest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"

	"gopkg.in/yaml.v3"
)

const maxDepth = 32

// toDocument converts a YAML (or JSON) manifest into the generic JSON value
// both the Go validator and JSON Schema validators see: map[string]any,
// []any, string, bool, json.Number and nil. Aliases, merge keys, non-string
// keys, multiple documents and non-finite numbers are rejected.
func toDocument(data []byte) (any, error) {
	var root yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&root); err != nil {
		return nil, fmt.Errorf("manifest: invalid YAML: %w", err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err == nil {
		return nil, fmt.Errorf("manifest: more than one YAML document")
	}
	v, err := convert(&root, 0)
	if err != nil {
		return nil, err
	}
	// Normalize through JSON so numbers are json.Number, exactly what a
	// JSON Schema validator decodes from the equivalent JSON document.
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var doc any
	if err := d.Decode(&doc); err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	return doc, nil
}

func convert(n *yaml.Node, depth int) (any, error) {
	if depth > maxDepth {
		return nil, fmt.Errorf("manifest: line %d: nesting deeper than %d", n.Line, maxDepth)
	}
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) == 0 {
			return nil, nil
		}
		return convert(n.Content[0], depth+1)
	case yaml.MappingNode:
		m := make(map[string]any, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if k.Kind != yaml.ScalarNode || k.Tag != "!!str" {
				if k.Tag == "!!merge" {
					return nil, fmt.Errorf("manifest: line %d: merge keys are not supported", k.Line)
				}
				return nil, fmt.Errorf("manifest: line %d: mapping keys must be strings", k.Line)
			}
			if _, dup := m[k.Value]; dup {
				return nil, fmt.Errorf("manifest: line %d: duplicate key %q", k.Line, k.Value)
			}
			cv, err := convert(v, depth+1)
			if err != nil {
				return nil, err
			}
			m[k.Value] = cv
		}
		return m, nil
	case yaml.SequenceNode:
		s := make([]any, 0, len(n.Content))
		for _, c := range n.Content {
			cv, err := convert(c, depth+1)
			if err != nil {
				return nil, err
			}
			s = append(s, cv)
		}
		return s, nil
	case yaml.AliasNode:
		return nil, fmt.Errorf("manifest: line %d: YAML aliases are not supported", n.Line)
	case yaml.ScalarNode:
		return scalar(n)
	default:
		return nil, fmt.Errorf("manifest: line %d: unsupported YAML node", n.Line)
	}
}

func scalar(n *yaml.Node) (any, error) {
	switch n.Tag {
	case "!!null":
		return nil, nil
	case "!!bool":
		var b bool
		if err := n.Decode(&b); err != nil {
			return nil, fmt.Errorf("manifest: line %d: %w", n.Line, err)
		}
		return b, nil
	case "!!int":
		var i int64
		if err := n.Decode(&i); err != nil {
			// Out of int64 range: keep the magnitude, validation rejects it.
			var f float64
			if ferr := n.Decode(&f); ferr != nil {
				return nil, fmt.Errorf("manifest: line %d: %w", n.Line, err)
			}
			return json.Number(strconv.FormatFloat(f, 'g', -1, 64)), nil
		}
		return json.Number(strconv.FormatInt(i, 10)), nil
	case "!!float":
		var f float64
		if err := n.Decode(&f); err != nil {
			return nil, fmt.Errorf("manifest: line %d: %w", n.Line, err)
		}
		if math.IsInf(f, 0) || math.IsNaN(f) {
			return nil, fmt.Errorf("manifest: line %d: non-finite number", n.Line)
		}
		return json.Number(strconv.FormatFloat(f, 'g', -1, 64)), nil
	default: // !!str, !!timestamp, !!binary and custom tags: the text as written
		return n.Value, nil
	}
}
