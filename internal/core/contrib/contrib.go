// Package contrib holds the identity shared by every contribution
// (action, column, tab, rule, command, view) registered in a Vigie registry.
//
// Built-in features and plugins go through the same registries
// (ARCHITECTURE.md §9.1 "dogfooding"); Source tells them apart so the UI
// can display where a contribution comes from.
package contrib

import "strings"

// Source identifies the origin of a contribution: "builtin" or "plugin:<name>".
type Source string

// Builtin is the source of every contribution shipped with Vigie.
const Builtin Source = "builtin"

const pluginPrefix = "plugin:"

// Plugin returns the Source of a contribution made by the named plugin.
func Plugin(name string) Source { return Source(pluginPrefix + name) }

// IsBuiltin reports whether the contribution ships with Vigie.
func (s Source) IsBuiltin() bool { return s == Builtin || s == "" }

// PluginName returns the plugin name, or "" for a built-in contribution.
func (s Source) PluginName() string {
	name, ok := strings.CutPrefix(string(s), pluginPrefix)
	if !ok {
		return ""
	}
	return name
}

// String implements fmt.Stringer.
func (s Source) String() string {
	if s == "" {
		return string(Builtin)
	}
	return string(s)
}
