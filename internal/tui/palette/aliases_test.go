package palette

import (
	"strings"
	"testing"

	"github.com/charmbracelet/colorprofile"

	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/tui/keys"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

func aliasEntries(t *testing.T, aliases map[string]string) ([]Entry, []AliasProblem) {
	t.Helper()
	f := enginetest.New()
	s, _ := f.Session()
	reg := DefaultRegistry(
		[]View{{ID: "security", Title: "Security overview", Alias: "sec"}},
		[]Command{{ID: msgs.CmdToggleWide, Title: "Toggle wide columns", Msg: msgs.Command{ID: msgs.CmdToggleWide}}},
	)
	ctx := Context{Engine: f, Session: s, Namespace: "payments", Keys: keys.Default()}
	entries := reg.Entries(ctx)
	return entries, ApplyAliases(entries, aliases, ctx)
}

func TestAliasResolution(t *testing.T) {
	entries, problems := aliasEntries(t, map[string]string{
		"dp":    "deployments",     // kind by resource name
		"D":     "deploy",          // kind by built-in alias, upper case alias
		"sx":    "sec",             // view by alias
		"W":     "view.wide",       // command ID
		"cfg":   "kind:configmaps", // entry ID
		"po":    "secrets",         // overrides the built-in "po"
		"nope":  "unicorns",
		"two w": "pods",
	})
	byID := map[string]Entry{}
	for _, e := range entries {
		byID[e.ID] = e
	}
	check := func(id, alias string) {
		t.Helper()
		e := byID[id]
		if !strings.Contains(strings.Join(e.Aliases, ","), alias) || e.Hint == "" {
			t.Errorf("%s: aliases %v hint %q, want %q", id, e.Aliases, e.Hint, alias)
		}
	}
	check("kind:deployments.apps", "dp")
	check("kind:deployments.apps", "d")
	check("view:security", "sx")
	check("cmd:"+msgs.CmdToggleWide, "w")
	check("kind:configmaps", "cfg")
	check("kind:secrets", "po")
	var msgsOut []string
	for _, p := range problems {
		msgsOut = append(msgsOut, p.String())
	}
	all := strings.Join(msgsOut, "\n")
	for _, want := range []string{"alias nope → unicorns: no kind", "alias po → secrets: overrides the built-in alias of Pods", "alias two w → pods: an alias is one word"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing problem %q in:\n%s", want, all)
		}
	}
}

func TestUserAliasWinsInPalette(t *testing.T) {
	entries, _ := aliasEntries(t, map[string]string{"po": "secrets", "dp": "deployments"})
	th := theme.MustNew(theme.Dark, colorprofile.TrueColor, true, theme.IconsAuto)
	for q, want := range map[string]string{"po": "kind:secrets", ":dp": "kind:deployments.apps", "DP": "kind:deployments.apps"} {
		m := New(th, entries, NewHistory(10), q, false)
		if e := first(t, m); e.ID != want {
			t.Errorf("%q → %s, want %s", q, e.ID, want)
		}
	}
}

func TestHistoryLoadAndGen(t *testing.T) {
	h := NewHistory(3)
	h.Load([]string{"a", "b", "", "c", "d"})
	if got := strings.Join(h.IDs(), ","); got != "a,b,c" || h.Gen() != 0 {
		t.Fatalf("Load: %s gen %d", got, h.Gen())
	}
	h.Push("c")
	if got := strings.Join(h.IDs(), ","); got != "c,a,b" || h.Gen() != 1 {
		t.Fatalf("Push: %s gen %d", got, h.Gen())
	}
}
