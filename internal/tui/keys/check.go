package keys

import (
	"fmt"
	"sort"
	"strings"

	"github.com/theo-mrn/vigie/internal/core/action"
)

// Scopes of the conflict check: two things bound to one key conflict when
// they are reachable from the same place. Global and list bindings share
// the main screen (with the actions of the listed kind and the global
// commands); the logs view has its own keys and may reuse global ones on
// purpose (n = next match there, namespace elsewhere).
var (
	globalScope = []string{Palette, Command, Find, Help, Quit, Namespace, Context, Wide, Problems, Apps}
	listScope   = []string{
		Filter, Up, Down, Top, Bottom, PageDown, PageUp, Enter, Back, NextPanel, Collapse, Fullscreen,
		YAML, Logs, Security, Mark, ClearMarks, SortNext, SortPrev, SortReverse, PrevTab, NextTab,
		SplitShrink, SplitGrow, SplitReset, SplitToggle,
	}
	logScope = []string{
		Up, Down, Top, Bottom, PageDown, PageUp, Back, Filter,
		LogPause, LogFilter, LogNext, LogPrev, LogTimestamps, LogWrap, LogPrevious, LogPrefix, LogCopy, LogEvents, LogExport,
	}
)

// Conflict is a key bound to several bindings, actions or commands that
// are reachable from the same screen: only the first one would ever run.
type Conflict struct {
	Key   string
	Names []string
}

// String renders "j: down, pod.delete".
func (c Conflict) String() string { return c.Key + ": " + strings.Join(c.Names, ", ") }

// Conflicts lists the keys bound twice in one scope. actions are the
// actions of one kind (call it for each kind); commands are the global
// command IDs that may be bound through overrides.
func (km *KeyMap) Conflicts(actions []action.Descriptor, commands []string) []Conflict {
	named := km.named()
	var out []Conflict
	check := func(owners map[string][]string) {
		for k, names := range owners {
			if len(names) > 1 {
				out = append(out, Conflict{Key: k, Names: names})
			}
		}
	}
	add := func(owners map[string][]string, name string, ks []string) {
		for _, k := range ks {
			if !contains(owners[k], name) {
				owners[k] = append(owners[k], name)
			}
		}
	}
	screen := map[string][]string{}
	for _, n := range append(append([]string(nil), globalScope...), listScope...) {
		add(screen, n, named[n].Keys())
	}
	for _, d := range actions {
		if Listed(d) {
			add(screen, d.ID, km.ActionKeys(d))
		}
	}
	for _, c := range commands {
		add(screen, c, km.actionOverrides[c])
	}
	check(screen)
	logs := map[string][]string{}
	for _, n := range logScope {
		add(logs, n, named[n].Keys())
	}
	check(logs)
	return sortConflicts(out)
}

func sortConflicts(cs []Conflict) []Conflict {
	sort.Slice(cs, func(i, j int) bool {
		if cs[i].Key != cs[j].Key {
			return cs[i].Key < cs[j].Key
		}
		return strings.Join(cs[i].Names, ",") < strings.Join(cs[j].Names, ",")
	})
	return cs
}

// MergeConflicts de-duplicates conflicts collected over several kinds.
func MergeConflicts(cs []Conflict) []Conflict {
	seen := map[string]bool{}
	var out []Conflict
	for _, c := range cs {
		k := c.String()
		if !seen[k] {
			seen[k] = true
			out = append(out, c)
		}
	}
	return sortConflicts(out)
}

// UnknownOverrides lists the override names that match no binding, no
// action ID or verb among actionIDs, and no command.
func (km *KeyMap) UnknownOverrides(actionIDs, commands []string) []string {
	known := map[string]bool{}
	for _, id := range actionIDs {
		known[id] = true
		if i := strings.LastIndexByte(id, '.'); i >= 0 {
			known[id[i+1:]] = true
		}
	}
	for _, c := range commands {
		known[c] = true
	}
	var out []string
	for name := range km.actionOverrides {
		if !known[name] {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// CommandKeys returns the keys bound to a global command ID by overrides.
func (km *KeyMap) CommandKeys(id string) []string { return km.actionOverrides[id] }

// MatchCommand returns the command whose override keys match a key press.
func (km *KeyMap) MatchCommand(k fmt.Stringer, commands []string) (string, bool) {
	s := k.String()
	for _, c := range commands {
		if contains(km.actionOverrides[c], s) {
			return c, true
		}
	}
	return "", false
}

// Describe returns the effective keys of every binding, by name (for the
// help and for diagnostics).
func (km *KeyMap) Describe() map[string][]string {
	out := map[string][]string{}
	for n, b := range km.named() {
		out[n] = b.Keys()
	}
	return out
}
