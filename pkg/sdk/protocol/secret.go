package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// MaskedValue replaces every Secret value a plugin is not allowed to see.
// It is not valid base64, so it can never be mistaken for real data, and
// hosts refuse writes that contain it (a plugin must not write back a
// masked value). Vigie's own UI uses the same string.
const MaskedValue = "••••••"

// LastAppliedAnnotation is removed from masked Secrets: it may contain the
// Secret's data in clear.
const LastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

// SecretsKind is the kind ID of core/v1 Secrets.
const SecretsKind = "secrets"

// PrepareObject turns an object as read from the API server into what a
// plugin receives: metadata.managedFields is removed and, unless reveal is
// true, a Secret's data and stringData values are replaced by
// [MaskedValue] and its last-applied annotation is removed. kind is the
// kind ID the object was read as; an object whose content says it is a
// v1 Secret is masked whatever kind says. Numbers are preserved exactly.
func PrepareObject(raw json.RawMessage, kind string, reveal bool) (json.RawMessage, error) {
	if len(raw) == 0 {
		return raw, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var content map[string]any
	if err := dec.Decode(&content); err != nil {
		return nil, fmt.Errorf("protocol: object is not a JSON object: %w", err)
	}
	if md, ok := content["metadata"].(map[string]any); ok {
		delete(md, "managedFields")
	}
	if !reveal && isSecret(kind, content) {
		maskSecret(content)
	}
	out, err := json.Marshal(content)
	if err != nil {
		return nil, fmt.Errorf("protocol: encode object: %w", err)
	}
	return out, nil
}

func isSecret(kind string, content map[string]any) bool {
	if kind == SecretsKind {
		return true
	}
	k, _ := content["kind"].(string)
	apiVersion, _ := content["apiVersion"].(string)
	return k == "Secret" && (apiVersion == "v1" || apiVersion == "")
}

func maskSecret(content map[string]any) {
	for _, field := range [...]string{"data", "stringData"} {
		switch m := content[field].(type) {
		case map[string]any:
			for k := range m {
				m[k] = MaskedValue
			}
		case nil:
		default:
			// Unexpected shape: replace it rather than risk leaking a value.
			content[field] = MaskedValue
		}
	}
	if md, ok := content["metadata"].(map[string]any); ok {
		if ann, ok := md["annotations"].(map[string]any); ok {
			delete(ann, LastAppliedAnnotation)
		}
	}
}

// HasMaskedValue reports whether any string in the JSON document equals
// [MaskedValue] (whatever its escaping). Hosts refuse such writes with
// [CodeBlocked]. Invalid JSON reports false.
func HasMaskedValue(raw json.RawMessage) bool {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return false
	}
	return containsMasked(v)
}

func containsMasked(v any) bool {
	switch t := v.(type) {
	case string:
		return t == MaskedValue
	case map[string]any:
		for k, e := range t {
			if k == MaskedValue || containsMasked(e) {
				return true
			}
		}
	case []any:
		for _, e := range t {
			if containsMasked(e) {
				return true
			}
		}
	}
	return false
}
