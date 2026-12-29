package manifest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// The manifest's structural rules are written once, below, as a tree of
// nodes. Each node yields both a JSON Schema fragment (published as
// docs/plugin-manifest.schema.json, see [Schema]) and the Go check of the
// same rule, so the schema and Parse cannot drift apart.

// SchemaID is the $id of the published JSON Schema.
const SchemaID = "https://vigie.dev/schemas/plugin-manifest.schema.json"

// Patterns shared by the schema and the Go validation.
const (
	NamePattern     = `^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$`
	IDPattern       = `^[a-z0-9]+([._-][a-z0-9]+)*$`
	KeyPattern      = `^(((ctrl|alt)\+)?[A-Za-z0-9])?$`
	RelPathPattern  = `^(\./)?([A-Za-z0-9_][A-Za-z0-9._-]*/)*[A-Za-z0-9_][A-Za-z0-9._-]*$`
	PlatformPattern = `^[a-z0-9]+/[a-z0-9]+$`
	ParamPattern    = `^[A-Za-z][A-Za-z0-9_]*$`
	AliasPattern    = `^([a-z][a-z0-9-]{0,31})?$`
	linePattern     = `^[^\x00-\x1f\x7f]*$`
	textPattern     = `^[^\x00-\x08\x0b\x0c\x0e-\x1f\x7f]*$`
	homepagePattern = `^(https?://[^\s]+)?$`
	kindPattern     = `^` + protocol.KindIDPattern + `$`
	kindOrAny       = `^(\*|` + protocol.KindIDPattern + `)$`
)

type problems []Problem

func (p *problems) add(path, format string, args ...any) {
	*p = append(*p, Problem{Path: path, Message: fmt.Sprintf(format, args...)})
}

type node struct {
	schema map[string]any
	check  func(path string, v any, ps *problems)
}

type strOpts struct {
	pattern string
	minLen  int
	maxLen  int
	enum    []string
}

func str(desc string, o strOpts) node {
	s := map[string]any{"type": "string"}
	if desc != "" {
		s["description"] = desc
	}
	var re *regexp.Regexp
	if o.pattern != "" {
		s["pattern"] = o.pattern
		re = regexp.MustCompile(o.pattern)
	}
	if o.minLen > 0 {
		s["minLength"] = o.minLen
	}
	if o.maxLen > 0 {
		s["maxLength"] = o.maxLen
	}
	if len(o.enum) > 0 {
		s["enum"] = o.enum
	}
	return node{schema: s, check: func(path string, v any, ps *problems) {
		x, ok := v.(string)
		if !ok {
			ps.add(path, "must be a string, got %s", typeName(v))
			return
		}
		n := utf8.RuneCountInString(x)
		switch {
		case o.minLen > 0 && n < o.minLen:
			ps.add(path, "must not be empty")
		case o.maxLen > 0 && n > o.maxLen:
			ps.add(path, "must be at most %d characters", o.maxLen)
		case len(o.enum) > 0 && !slices.Contains(o.enum, x):
			ps.add(path, "must be one of %s, got %q", strings.Join(o.enum, ", "), x)
		case re != nil && !re.MatchString(x):
			ps.add(path, "invalid value %q (must match %s)", clip(x), o.pattern)
		}
	}}
}

func integer(desc string, minimum, maximum int64) node {
	return node{
		schema: map[string]any{"type": "integer", "description": desc, "minimum": minimum, "maximum": maximum},
		check: func(path string, v any, ps *problems) {
			f, ok := intValue(v)
			if !ok {
				ps.add(path, "must be an integer, got %s", typeName(v))
				return
			}
			if f < float64(minimum) || f > float64(maximum) {
				ps.add(path, "must be between %d and %d", minimum, maximum)
			}
		},
	}
}

// zeroOrRange is an integer that is 0 (the default) or within [lo, hi].
func zeroOrRange(desc string, lo, hi int64) node {
	return node{
		schema: map[string]any{
			"type": "integer", "description": desc,
			"anyOf": []any{map[string]any{"const": 0}, map[string]any{"minimum": lo, "maximum": hi}},
		},
		check: func(path string, v any, ps *problems) {
			f, ok := intValue(v)
			if !ok {
				ps.add(path, "must be an integer, got %s", typeName(v))
				return
			}
			if f != 0 && (f < float64(lo) || f > float64(hi)) {
				ps.add(path, "must be 0 or between %d and %d", lo, hi)
			}
		},
	}
}

func boolean(desc string) node {
	return node{
		schema: map[string]any{"type": "boolean", "description": desc},
		check: func(path string, v any, ps *problems) {
			if _, ok := v.(bool); !ok {
				ps.add(path, "must be a boolean, got %s", typeName(v))
			}
		},
	}
}

func constant(desc, value string) node {
	return node{
		schema: map[string]any{"const": value, "description": desc},
		check: func(path string, v any, ps *problems) {
			if v != value {
				ps.add(path, "must be %q", value)
			}
		},
	}
}

func array(desc string, item node, minItems, maxItems int, unique bool) node {
	s := map[string]any{"type": "array", "items": item.schema}
	if desc != "" {
		s["description"] = desc
	}
	if minItems > 0 {
		s["minItems"] = minItems
	}
	if maxItems > 0 {
		s["maxItems"] = maxItems
	}
	if unique {
		s["uniqueItems"] = true
	}
	return node{schema: s, check: func(path string, v any, ps *problems) {
		a, ok := v.([]any)
		if !ok {
			ps.add(path, "must be a list, got %s", typeName(v))
			return
		}
		switch {
		case len(a) < minItems:
			ps.add(path, "must have at least %d item(s)", minItems)
		case maxItems > 0 && len(a) > maxItems:
			ps.add(path, "must have at most %d items", maxItems)
		}
		seen := map[string]bool{}
		for i, e := range a {
			item.check(fmt.Sprintf("%s[%d]", path, i), e, ps)
			if unique {
				k := canonical(e)
				if seen[k] {
					ps.add(fmt.Sprintf("%s[%d]", path, i), "duplicate item")
				}
				seen[k] = true
			}
		}
	}}
}

type prop struct {
	name string
	node node
}

func object(desc string, required []string, props ...prop) node {
	properties := map[string]any{}
	known := map[string]node{}
	for _, p := range props {
		properties[p.name] = p.node.schema
		known[p.name] = p.node
	}
	s := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if desc != "" {
		s["description"] = desc
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return node{schema: s, check: func(path string, v any, ps *problems) {
		m, ok := v.(map[string]any)
		if !ok {
			ps.add(path, "must be a mapping, got %s", typeName(v))
			return
		}
		for _, r := range required {
			if _, ok := m[r]; !ok {
				ps.add(join(path, r), "is required")
			}
		}
		for _, p := range props {
			if val, ok := m[p.name]; ok {
				p.node.check(join(path, p.name), val, ps)
			}
		}
		var unknown []string
		for k := range m {
			if _, ok := known[k]; !ok {
				unknown = append(unknown, k)
			}
		}
		sort.Strings(unknown)
		for _, k := range unknown {
			ps.add(join(path, k), "unknown field")
		}
	}}
}

// requireOneOf adds "at least one of these fields" to an object node.
func requireOneOf(n node, fields ...string) node {
	alts := make([]any, len(fields))
	for i, f := range fields {
		alts[i] = map[string]any{"required": []string{f}}
	}
	n.schema["anyOf"] = alts
	inner := n.check
	n.check = func(path string, v any, ps *problems) {
		inner(path, v, ps)
		if m, ok := v.(map[string]any); ok {
			for _, f := range fields {
				if _, ok := m[f]; ok {
					return
				}
			}
			ps.add(path, "needs one of: %s", strings.Join(fields, ", "))
		}
	}
	return n
}

func mapOf(desc, keyPattern string, value node, minProps int) node {
	re := regexp.MustCompile(keyPattern)
	s := map[string]any{
		"type": "object", "description": desc,
		"propertyNames":        map[string]any{"pattern": keyPattern},
		"additionalProperties": value.schema,
	}
	if minProps > 0 {
		s["minProperties"] = minProps
	}
	return node{schema: s, check: func(path string, v any, ps *problems) {
		m, ok := v.(map[string]any)
		if !ok {
			ps.add(path, "must be a mapping, got %s", typeName(v))
			return
		}
		if len(m) < minProps {
			ps.add(path, "must have at least %d entr(y/ies)", minProps)
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if !re.MatchString(k) {
				ps.add(join(path, k), "invalid key (must match %s)", keyPattern)
			}
			value.check(join(path, k), m[k], ps)
		}
	}}
}

func intValue(v any) (float64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(string(n), 64)
	if err != nil || f != math.Trunc(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

func typeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "a string"
	case bool:
		return "a boolean"
	case json.Number:
		return "a number"
	case []any:
		return "a list"
	case map[string]any:
		return "a mapping"
	default:
		return fmt.Sprintf("%T", v)
	}
}

func canonical(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func join(path, field string) string {
	if path == "" {
		return field
	}
	return path + "." + field
}

func clip(s string) string {
	if len(s) > 60 {
		return s[:60] + "…"
	}
	return s
}

// Reusable leaves.
var (
	idNode = func(what string) node {
		return str("Stable, unique ID of the "+what+" (e.g. \"argo.sync\").", strOpts{pattern: IDPattern, maxLen: 64})
	}
	titleNode = func(maxLen int) node {
		return str("Human title, shown in the UI.", strOpts{pattern: linePattern, minLen: 1, maxLen: maxLen})
	}
	descNode = str("Longer description, shown in the help and the palette.", strOpts{pattern: textPattern, maxLen: 1024})
	kindNode = str("Kind ID: resource[.group] as kubectl spells it, never versioned "+
		"(\"pods\", \"deployments.apps\", \"applications.argoproj.io\").", strOpts{pattern: kindPattern, maxLen: 253})
	kindsNode = func(desc string, minItems int) node {
		return array(desc, str("Kind ID, or \"*\" for every kind.", strOpts{pattern: kindOrAny, maxLen: 253}), minItems, 64, true)
	}
	// The pattern is the one of protocol.ValidFieldPath.
	fieldsNode = array("Paths the hook reads in the objects (\"metadata.labels\", \"spec.containers.resources\"): nothing else of them is sent. "+
		"Absent: whole objects.", str("Field names separated by dots; lists are gone through.", strOpts{pattern: `^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`, maxLen: 256}), 1, 64, true)
	keyNode   = str("Default key hint (\"R\", \"ctrl+g\"); the user's keymap may override it. Empty means none.", strOpts{pattern: KeyPattern})
	alignNode = str("Horizontal alignment.", strOpts{enum: []string{"left", "right"}})
	widthNode = integer("Minimum width in cells (0: default).", 0, 200)
	flexNode  = integer("Share of the remaining width (0: fixed width).", 0, 10)
)

func buildSchema() node {
	column := object("A column added to the lists of one kind; cells come from \"columns/compute\".",
		[]string{"id", "kind", "title"},
		prop{"id", idNode("column")},
		prop{"kind", kindNode},
		prop{"title", titleNode(32)},
		prop{"minWidth", widthNode},
		prop{"flex", flexNode},
		prop{"align", alignNode},
		prop{"wide", boolean("Only shown in wide mode.")},
		prop{"description", descNode},
		prop{"fields", fieldsNode},
	)
	param := object("An input the action asks for before running.", []string{"name"},
		prop{"name", str("Parameter name, the key in \"params\".", strOpts{pattern: ParamPattern, maxLen: 64})},
		prop{"prompt", str("Prompt shown to the user.", strOpts{pattern: linePattern, maxLen: 128})},
		prop{"default", str("Default value.", strOpts{pattern: linePattern, maxLen: 256})},
		prop{"choices", array("Valid values: the UI offers a picker.", str("", strOpts{pattern: linePattern, maxLen: 256}), 0, 256, true)},
		prop{"required", boolean("The value must not be empty.")},
	)
	viewsNode := func(desc string) node {
		return array(desc, str("ID of a view of this manifest.", strOpts{pattern: IDPattern, maxLen: 64}), 1, 16, true)
	}
	action := requireOneOf(object("An action on objects, or on rows of the plugin's views; previewed by \"action/preview\", run by \"action/run\" after the host's confirmation.",
		[]string{"id", "title"},
		prop{"id", idNode("action")},
		prop{"title", titleNode(64)},
		prop{"kinds", kindsNode("Kinds the action applies to.", 1)},
		prop{"views", viewsNode("Views of the plugin whose rows the action applies to.")},
		prop{"key", keyNode},
		prop{"destructive", boolean("Deletes or disrupts: stronger confirmation. Implies writes.")},
		prop{"writes", boolean("Changes the cluster: hidden in read-only mode, confirmed, audited.")},
		prop{"multi", boolean("Can run on a multi-selection.")},
		prop{"params", array("Inputs asked before running.", param, 0, 16, false)},
		prop{"description", descNode},
	), "kinds", "views")
	tab := requireOneOf(object("A tab of the detail panel; content from \"details/render\".", []string{"id", "title"},
		prop{"id", idNode("tab")},
		prop{"title", titleNode(32)},
		prop{"kinds", kindsNode("Kinds the tab is shown for.", 1)},
		prop{"views", viewsNode("Views of the plugin whose rows the tab is shown for.")},
		prop{"description", descNode},
	), "kinds", "views")
	rule := object("A security rule evaluated on batches of objects by \"security/check\".", []string{"id", "title", "severity", "kinds"},
		prop{"id", idNode("rule")},
		prop{"title", titleNode(128)},
		prop{"severity", str("Default severity of the rule's findings.", strOpts{enum: []string{"info", "low", "medium", "high", "critical"}})},
		prop{"kinds", kindsNode("Kinds the rule checks.", 1)},
		prop{"description", descNode},
		prop{"fields", fieldsNode},
	)
	provider := object("A source of findings (\"security/findings\"): external scanner, runtime alerts…", []string{"id", "title"},
		prop{"id", idNode("provider")},
		prop{"title", titleNode(128)},
		prop{"kinds", kindsNode("Kinds the provider reports on (informational).", 0)},
		prop{"description", descNode},
	)
	detector := object("A source of problems (\"problems/detect\") for the Problems view.", []string{"id", "title"},
		prop{"id", idNode("detector")},
		prop{"title", titleNode(128)},
		prop{"kinds", kindsNode("Kinds the detector reports on (informational).", 0)},
		prop{"description", descNode},
	)
	command := object("A palette command, run by \"command/run\".", []string{"id", "title"},
		prop{"id", idNode("command")},
		prop{"title", titleNode(64)},
		prop{"key", keyNode},
		prop{"kinds", kindsNode("Kinds the command is offered for; absent means everywhere.", 0)},
		prop{"description", descNode},
	)
	viewColumn := object("A column of a plugin view.", []string{"id", "title"},
		prop{"id", idNode("column")},
		prop{"title", titleNode(32)},
		prop{"minWidth", widthNode},
		prop{"flex", flexNode},
		prop{"align", alignNode},
	)
	view := object("A complete view whose rows come from \"view/rows\".", []string{"id", "title", "columns"},
		prop{"id", idNode("view")},
		prop{"title", titleNode(64)},
		prop{"alias", str("Palette alias (\":costs\"). Empty means none.", strOpts{pattern: AliasPattern})},
		prop{"columns", array("Columns of the view.", viewColumn, 1, 32, false)},
		prop{"description", descNode},
	)
	segment := object("A status bar segment rendered by \"status/render\".", []string{"id", "title"},
		prop{"id", idNode("segment")},
		prop{"title", titleNode(64)},
		prop{"refreshSeconds", zeroOrRange("Refresh period in seconds (0: default, 30).", 5, 3600)},
		prop{"description", descNode},
	)
	runtime := requireOneOf(object("How Vigie runs the plugin.", []string{"type"},
		prop{"type", str("command (T1: an executable per action), rpc (T2: JSON-RPC over stdio) or wasm (T3).",
			strOpts{enum: []string{"command", "rpc", "wasm"}})},
		prop{"entrypoint", str("Executable or module, relative to the plugin directory.", strOpts{pattern: RelPathPattern, maxLen: 256})},
		prop{"platforms", mapOf("Per-platform entrypoints, keyed by GOOS/GOARCH (\"linux/amd64\").",
			PlatformPattern, str("Relative path.", strOpts{pattern: RelPathPattern, maxLen: 256}), 1)},
		prop{"args", array("Arguments of a command runtime (Go templates: {{.Namespace}}, {{.Name}}…).",
			str("", strOpts{maxLen: 256}), 0, 64, false)},
		prop{"mode", str("How a command runtime runs.", strOpts{enum: []string{"foreground", "background", "output"}})},
	), "entrypoint", "platforms")

	contributes := object("What the plugin adds to Vigie, declared statically.", nil,
		prop{"columns", array("", column, 0, 64, false)},
		prop{"actions", array("", action, 0, 64, false)},
		prop{"detailTabs", array("", tab, 0, 64, false)},
		prop{"rules", array("", rule, 0, 256, false)},
		prop{"findingsProviders", array("", provider, 0, 16, false)},
		prop{"problemDetectors", array("", detector, 0, 16, false)},
		prop{"commands", array("", command, 0, 64, false)},
		prop{"views", array("", view, 0, 16, false)},
		prop{"statusSegments", array("", segment, 0, 8, false)},
	)

	root := object("Manifest of a Vigie plugin (vigie-plugin.yaml).",
		[]string{"apiVersion", "name", "version", "protocol", "runtime"},
		prop{"apiVersion", constant("Manifest format version.", APIVersion)},
		prop{"name", str("Unique plugin name: lower-case letters, digits and dashes.", strOpts{pattern: NamePattern})},
		prop{"version", str("Plugin version (Semantic Versioning 2.0.0).", strOpts{pattern: VersionPattern, maxLen: 128})},
		prop{"description", descNode},
		prop{"author", str("Author, \"Name <email>\".", strOpts{pattern: linePattern, maxLen: 256})},
		prop{"homepage", str("Project URL.", strOpts{pattern: homepagePattern, maxLen: 512})},
		prop{"license", str("SPDX license identifier.", strOpts{pattern: linePattern, maxLen: 64})},
		prop{"vigie", str("Compatible Vigie versions (\">=0.6.0\", \"^1.0.0\", \">=0.6.0, <1.0.0\"). Empty means any.",
			strOpts{pattern: ConstraintPattern, maxLen: 256})},
		prop{"protocol", integer("Plugin protocol version (docs/plugin-protocol.md).", 1, 1000)},
		prop{"runtime", runtime},
		prop{"permissions", array("Requested permissions; the user grants them at install time.",
			str("Permission string (docs/plugin-protocol.md, Permissions).", strOpts{pattern: protocol.PermissionPattern, maxLen: 512}),
			0, 128, true)},
		prop{"activation", object("When the plugin is needed in a cluster. Absent: in every cluster.", nil,
			prop{"kinds", kindsNode("In a cluster that serves none of these kinds, Vigie asks the plugin for no column, "+
				"finding or problem, so the plugin does not start for it; its views, commands, actions and tabs stay available.", 1)},
			prop{"onDemand", boolean("The plugin keeps nothing in memory that is long to get again: Vigie stops it soon after " +
				"each use, and refreshes its problems, findings and status segments every 2 minutes at most.")},
		)},
		prop{"contributes", contributes},
	)
	root.schema["$schema"] = "https://json-schema.org/draft/2020-12/schema"
	root.schema["$id"] = SchemaID
	root.schema["title"] = "Vigie plugin manifest"
	root.schema["$comment"] = "Generated from pkg/sdk/manifest (go test ./pkg/sdk/manifest -update). " +
		"Optional strings: empty is equivalent to absent. Parse also performs semantic checks the schema " +
		"cannot express (unique contribution IDs and parameter names, defaults among choices, views declared in the " +
		"manifest, command runtimes contributing actions only, no kubeconfig for wasm)."
	return root
}

var rootNode = sync.OnceValue(buildSchema)

// Schema returns the JSON Schema (draft 2020-12) of the manifest, as
// published in docs/plugin-manifest.schema.json.
func Schema() []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	// Static data of plain types: encoding cannot fail.
	_ = enc.Encode(rootNode().schema)
	return buf.Bytes()
}

// validateStructure applies the schema rules to a generic document.
func validateStructure(doc any) []Problem {
	var ps problems
	rootNode().check("", doc, &ps)
	return ps
}
