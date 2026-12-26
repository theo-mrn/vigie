package keys

import (
	"strings"
	"testing"

	"github.com/theo-mrn/vigie/internal/core/action"
)

// builtinActions mirrors the real engine's pod actions and keys.
var builtinActions = []action.Descriptor{
	{ID: "pod.delete", Title: "Delete", Key: "d"}, {ID: "pod.yaml-copy", Title: "Copy YAML", Key: "Y"},
	{ID: "pod.shell", Title: "Shell", Key: "s"}, {ID: "workload.scale", Title: "Scale", Key: "S"},
	{ID: "workload.restart", Title: "Restart", Key: "r"}, {ID: "secret.copy", Title: "Copy", Key: "C"},
	{ID: "node.uncordon", Title: "Uncordon", Key: "U"}, {ID: "node.drain", Title: "Drain", Key: "D"},
	{ID: "pod.port-forward", Title: "Port-forward", Key: "p"}, {ID: "pod.edit", Title: "Edit", Key: "e"},
	{ID: "pod.terminal", Title: "Terminal", Key: "t"}, {ID: "pod.debug", Title: "Debug container", Key: "x"},
	{ID: "workload.rollback", Title: "Rollback", Key: "u"}, {ID: "workload.resume", Title: "Resume rollout", Key: "R"},
	{ID: "resource.incident-bundle", Title: "Export incident bundle", Key: "E"},
}

func TestDefaultKeymapHasNoConflicts(t *testing.T) {
	km := Default()
	if cs := km.Conflicts(builtinActions, []string{"theme.cycle"}); len(cs) > 0 {
		t.Fatalf("default keymap conflicts: %v", cs)
	}
	perKind := map[string][]action.Descriptor{
		"pods": {
			{ID: "resource.delete", Title: "Delete", Key: "d"},
			{ID: "resource.edit", Title: "Edit", Key: "e"},
			{ID: "resource.copy-yaml", Title: "Copy YAML", Key: "Y"},
			{ID: "pod.shell", Title: "Shell", Key: "s"},
			{ID: "pod.port-forward", Title: "Port-forward", Key: "p"},
			{ID: "pod.debug", Title: "Debug container", Key: "x"},
		},
		"deployments.apps": {
			{ID: "resource.delete", Title: "Delete", Key: "d"},
			{ID: "resource.edit", Title: "Edit", Key: "e"},
			{ID: "resource.copy-yaml", Title: "Copy YAML", Key: "Y"},
			{ID: "workload.scale", Title: "Scale", Key: "S"},
			{ID: "workload.restart", Title: "Restart", Key: "r"},
			{ID: "workload.rollback", Title: "Rollback", Key: "u"},
			{ID: "workload.pause", Title: "Pause rollout", Key: "p"},
			{ID: "workload.resume", Title: "Resume rollout", Key: "R"},
		},
		"nodes": {
			{ID: "resource.delete", Title: "Delete", Key: "d"},
			{ID: "resource.edit", Title: "Edit", Key: "e"},
			{ID: "resource.copy-yaml", Title: "Copy YAML", Key: "Y"},
			{ID: "node.cordon", Title: "Cordon", Key: "C"},
			{ID: "node.uncordon", Title: "Uncordon", Key: "U"},
			{ID: "node.drain", Title: "Drain", Key: "D"},
			{ID: "node.debug", Title: "Debug node", Key: "x"},
		},
	}
	for kind, acts := range perKind {
		if cs := km.Conflicts(acts, []string{"theme.cycle"}); len(cs) > 0 {
			t.Errorf("%s keymap conflicts: %v", kind, cs)
		}
	}
}

func TestConflictsDetected(t *testing.T) {
	km := Default()
	if err := km.Apply(map[string][]string{Wide: {"d"}, "theme.cycle": {"j"}, LogPause: {"G"}}); err != nil {
		t.Fatal(err)
	}
	cs := km.Conflicts(builtinActions, []string{"theme.cycle"})
	var got []string
	for _, c := range cs {
		got = append(got, c.String())
	}
	all := strings.Join(got, "; ")
	for _, want := range []string{"d: wide, pod.delete", "j: down, theme.cycle", "G: bottom, logPause"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing conflict %q in %q", want, all)
		}
	}
	// Merged over kinds: no duplicates, sorted.
	merged := MergeConflicts(append(cs, cs...))
	if len(merged) != len(cs) {
		t.Fatalf("MergeConflicts kept duplicates: %v", merged)
	}
}

func TestApplyValidation(t *testing.T) {
	km := Default()
	err := km.Apply(map[string][]string{
		Filter:    {"ctrl+shift+", "f", "f", "shift+g"},
		Palette:   {"hyper+meta+x"},
		Namespace: {"F5", "ctrl+K", "Return"},
	})
	if err == nil || !strings.Contains(err.Error(), `filter: invalid key "ctrl+shift+"`) {
		t.Fatalf("invalid key not reported: %v", err)
	}
	if got := km.Filter.Keys(); strings.Join(got, ",") != "f,G" {
		t.Errorf("valid keys must still apply, deduplicated and normalized: %v", got)
	}
	if got := km.Palette.Keys(); strings.Join(got, ",") != "meta+hyper+x" {
		t.Errorf("modifier order: %v", got)
	}
	if got := km.Namespace.Keys(); strings.Join(got, ",") != "f5,ctrl+k,enter" {
		t.Errorf("named keys: %v", got)
	}
}

func TestValidKeyAndNormalize(t *testing.T) {
	for k, want := range map[string]bool{
		"a": true, "ctrl+a": true, "alt+left": true, "f12": true, "f64": false, "pgdown": true,
		"ctrl+": false, "foo": false, "ctrl+alt": false, "": false, "super+space": true,
	} {
		if got := ValidKey(normalize(k)); got != want {
			t.Errorf("ValidKey(%q) = %v", k, got)
		}
	}
	for in, want := range map[string]string{
		"^o": "ctrl+o", "Shift+H": "H", "alt+ctrl+x": "ctrl+alt+x", "escape": "esc", "PageUp": "pgup", " ": "space",
	} {
		if got := normalize(in); got != want {
			t.Errorf("normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUnknownOverridesAndCommands(t *testing.T) {
	km := Default()
	_ = km.Apply(map[string][]string{"delete": {"x"}, "bogus": {"z"}, "theme.cycle": {"T"}})
	ids := []string{"pod.delete"}
	if got := km.UnknownOverrides(ids, []string{"theme.cycle"}); len(got) != 1 || got[0] != "bogus" {
		t.Fatalf("unknown overrides: %v", got)
	}
	if id, ok := km.MatchCommand(press("T"), []string{"theme.cycle"}); !ok || id != "theme.cycle" {
		t.Fatal("command override not matched")
	}
	if ks := km.CommandKeys("theme.cycle"); len(ks) != 1 || ks[0] != "T" {
		t.Fatalf("CommandKeys: %v", ks)
	}
	if d := km.Describe(); len(d[SplitGrow]) == 0 {
		t.Fatal("Describe must list the split bindings")
	}
}
