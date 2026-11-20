package palette

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// User aliases (config `aliases: {dp: deployments}`): an alias names a
// palette entry by kind ("deployments", "deploy", "apps/v1/deployments"),
// view ("security", "sec") or command ID ("ui.wide"). An exact alias wins
// over everything else (it overrides a built-in alias with the same name),
// so ":dp" + enter opens what the user meant.

// aliasBoost is the score of an exact user alias: above a built-in exact
// alias or title (+1000).
const aliasBoost = 1500

// AliasProblem explains why an alias was ignored or what it overrides.
type AliasProblem struct {
	Alias, Target string
	Msg           string
}

func (p AliasProblem) String() string {
	return fmt.Sprintf("alias %s → %s: %s", p.Alias, p.Target, p.Msg)
}

// ApplyAliases attaches the user aliases to the entries they resolve to
// (Entry.Aliases, Keywords and the ":alias" hint) and reports the aliases
// that resolve to nothing or shadow a built-in alias of another entry.
func ApplyAliases(entries []Entry, aliases map[string]string, ctx Context) []AliasProblem {
	if len(aliases) == 0 {
		return nil
	}
	names := make([]string, 0, len(aliases))
	for a := range aliases {
		names = append(names, a)
	}
	sort.Strings(names)
	var problems []AliasProblem
	for _, a := range names {
		target := strings.TrimSpace(aliases[a])
		alias := strings.ToLower(strings.TrimLeft(strings.TrimSpace(a), ":"))
		switch {
		case alias == "" || strings.ContainsAny(alias, " \t"):
			problems = append(problems, AliasProblem{a, target, "an alias is one word"})
			continue
		case target == "":
			problems = append(problems, AliasProblem{a, target, "empty target"})
			continue
		}
		i := ResolveAlias(entries, target, ctx)
		if i < 0 {
			problems = append(problems, AliasProblem{a, target, "no kind, view or command by that name"})
			continue
		}
		for j := range entries {
			if j != i && entries[j].Category != CatRecent && slices.ContainsFunc(entries[j].Keywords, func(k string) bool {
				return strings.EqualFold(k, alias)
			}) && isAliasable(entries[j]) {
				problems = append(problems, AliasProblem{a, target, "overrides the built-in alias of " + entries[j].Title})
				break
			}
		}
		e := &entries[i]
		e.Aliases = append(e.Aliases, alias)
		e.Keywords = append(e.Keywords, alias)
		e.Hint = ":" + alias
	}
	return problems
}

// isAliasable reports whether an entry can be named by an alias.
func isAliasable(e Entry) bool {
	return e.Category == CatResources || e.Category == CatViews || e.Category == CatCommands
}

// ResolveAlias returns the index of the entry target names, or -1: an
// entry ID ("kind:pods"), a view or command ID, a view alias, a kind
// known to the engine, an exact title, or a keyword of a view or command.
func ResolveAlias(entries []Entry, target string, ctx Context) int {
	t := strings.TrimLeft(strings.TrimSpace(target), ":")
	find := func(id string) int {
		return slices.IndexFunc(entries, func(e Entry) bool { return e.ID == id })
	}
	if i := find(t); i >= 0 {
		return i
	}
	for _, prefix := range []string{"view:", "cmd:"} {
		if i := find(prefix + t); i >= 0 {
			return i
		}
	}
	for i, e := range entries { // a view's built-in alias (":sec")
		if e.Category == CatViews && strings.EqualFold(e.Hint, ":"+t) {
			return i
		}
	}
	if ctx.Engine != nil {
		if k, ok := ctx.Engine.LookupKind(t); ok {
			if i := find("kind:" + k.ID()); i >= 0 {
				return i
			}
		}
	}
	for i, e := range entries {
		if isAliasable(e) && strings.EqualFold(e.Title, t) {
			return i
		}
	}
	for i, e := range entries { // last: any keyword of a view or command
		if (e.Category == CatViews || e.Category == CatCommands) && slices.ContainsFunc(e.Keywords, func(k string) bool {
			return strings.EqualFold(k, t)
		}) {
			return i
		}
	}
	return -1
}
