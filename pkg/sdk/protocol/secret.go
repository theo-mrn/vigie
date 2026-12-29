package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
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
// plugin receives: metadata.managedFields is removed and, unless reveal
// returns true for the type of the Secret (nil: never), a Secret's data and
// stringData values are replaced by [MaskedValue] and its last-applied
// annotation is removed. [PermissionSet.RevealSecret] is the usual reveal. kind is the
// kind ID the object was read as; an object whose content says it is a
// v1 Secret is masked whatever kind says. Numbers are preserved exactly.
func PrepareObject(raw json.RawMessage, kind string, reveal func(secretType string) bool) (json.RawMessage, error) {
	if len(raw) == 0 {
		return raw, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var content map[string]any
	if err := dec.Decode(&content); err != nil {
		return nil, fmt.Errorf("protocol: object is not a JSON object: %w", err)
	}
	out, err := json.Marshal(PrepareContent(content, kind, reveal))
	if err != nil {
		return nil, fmt.Errorf("protocol: encode object: %w", err)
	}
	return out, nil
}

// PrepareContent is [PrepareObject] for a decoded object. content is not
// modified; the result shares what did not change with it.
func PrepareContent(content map[string]any, kind string, reveal func(secretType string) bool) map[string]any {
	out := maps.Clone(content)
	md, _ := out["metadata"].(map[string]any)
	if _, ok := md["managedFields"]; ok {
		md = maps.Clone(md)
		delete(md, "managedFields")
		out["metadata"] = md
	}
	if !isSecret(kind, out) {
		return out
	}
	// The API server defaults an absent type to Opaque.
	secretType, _ := out["type"].(string)
	if secretType == "" {
		secretType = "Opaque"
	}
	if reveal == nil || !reveal(secretType) {
		maskSecret(out)
	}
	return out
}

// MetadataOnly returns the object reduced to apiVersion, kind and metadata,
// without managedFields nor the last-applied annotation (which holds the
// whole object), for k8s/list with metadataOnly.
func MetadataOnly(raw json.RawMessage) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var o struct {
		APIVersion string         `json:"apiVersion,omitempty"`
		Kind       string         `json:"kind,omitempty"`
		Metadata   map[string]any `json:"metadata,omitempty"`
	}
	if err := dec.Decode(&o); err != nil {
		return nil, fmt.Errorf("protocol: object is not a JSON object: %w", err)
	}
	delete(o.Metadata, "managedFields")
	if ann, ok := o.Metadata["annotations"].(map[string]any); ok {
		delete(ann, LastAppliedAnnotation)
	}
	out, err := json.Marshal(o)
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

// maskSecret changes the fields of content, not what they hold.
func maskSecret(content map[string]any) {
	for _, field := range [...]string{"data", "stringData"} {
		switch m := content[field].(type) {
		case map[string]any:
			masked := make(map[string]any, len(m))
			for k := range m {
				masked[k] = MaskedValue
			}
			content[field] = masked
		case nil:
		default:
			// Unexpected shape: replace it rather than risk leaking a value.
			content[field] = MaskedValue
		}
	}
	if md, ok := content["metadata"].(map[string]any); ok {
		if ann, ok := md["annotations"].(map[string]any); ok {
			ann, md = maps.Clone(ann), maps.Clone(md)
			delete(ann, LastAppliedAnnotation)
			md["annotations"] = ann
			content["metadata"] = md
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
