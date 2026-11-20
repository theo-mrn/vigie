package keys

import (
	"testing"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/action"
)

func press(s string) tea.KeyPressMsg {
	switch s {
	case "ctrl+p":
		return tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl}
	case "ctrl+k":
		return tea.KeyPressMsg{Code: 'k', Mod: tea.ModCtrl}
	case "ctrl+c":
		return tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
	}
	return tea.KeyPressMsg{Code: []rune(s)[0], Text: s}
}

func TestDefaults(t *testing.T) {
	km := Default()
	for k, b := range map[string]key.Binding{"ctrl+k": km.Palette, ":": km.Command, "/": km.Filter, "?": km.Help, "q": km.Quit} {
		if !key.Matches(press(k), b) {
			t.Errorf("%q does not match its default binding", k)
		}
	}
}

func TestApplyOverrides(t *testing.T) {
	km := Default()
	err := km.Apply(map[string][]string{
		Palette:      {"ctrl+p"},
		Quit:         {"Q"},
		Wide:         {},
		"pod.delete": {"x"},
		"restart":    {"R"},
		Filter:       {" "},
		Command:      {"^o"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !key.Matches(press("ctrl+p"), km.Palette) || key.Matches(press("ctrl+k"), km.Palette) {
		t.Error("palette override not applied")
	}
	if !key.Matches(press("Q"), km.Quit) || !key.Matches(press("ctrl+c"), km.Quit) {
		t.Error("quit must keep ctrl+c")
	}
	if km.Wide.Enabled() {
		t.Error("an empty list must unbind")
	}
	if got := km.Filter.Keys(); len(got) != 1 || got[0] != "space" {
		t.Errorf("space not normalized: %v", got)
	}
	if got := km.Command.Keys(); len(got) != 1 || got[0] != "ctrl+o" {
		t.Errorf("^o not normalized: %v", got)
	}
	if h := km.Palette.Help(); h.Key != "^P" {
		t.Errorf("help label not refreshed: %q", h.Key)
	}

	del := action.Descriptor{ID: "pod.delete", Title: "Delete", Key: "d"}
	restart := action.Descriptor{ID: "workload.restart", Title: "Restart", Key: "r"}
	shell := action.Descriptor{ID: "pod.shell", Title: "Shell", Key: "s"}
	ds := []action.Descriptor{del, restart, shell}
	for k, want := range map[string]string{"x": "pod.delete", "R": "workload.restart", "s": "pod.shell"} {
		d, ok := km.MatchAction(press(k), ds)
		if !ok || d.ID != want {
			t.Errorf("%q → %q, %v; want %q", k, d.ID, ok, want)
		}
	}
	for _, k := range []string{"d", "r"} {
		if d, ok := km.MatchAction(press(k), ds); ok {
			t.Errorf("%q still triggers %s after override", k, d.ID)
		}
	}
	if b := km.ActionBinding(action.Descriptor{ID: "x.copy", Title: "Copy"}); b.Enabled() {
		t.Error("an action without key must have a disabled binding")
	}
}

func TestASCIILabels(t *testing.T) {
	km := Default()
	if km.Label("enter") != "⏎" || km.Label("ctrl+k") != "^K" {
		t.Errorf("labels: %q %q", km.Label("enter"), km.Label("ctrl+k"))
	}
	km.SetASCII(true)
	if km.Label("enter") != "enter" {
		t.Errorf("ascii label: %q", km.Label("enter"))
	}
}

func TestGroupsCoverNames(t *testing.T) {
	km := Default()
	seen := map[string]bool{}
	for _, g := range km.Groups() {
		for _, b := range g.Bindings {
			seen[b.Help().Desc] = true
		}
	}
	if len(seen) < 25 {
		t.Errorf("help groups list %d bindings", len(seen))
	}
}
