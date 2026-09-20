package modal

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

func testTheme() *theme.Theme {
	return theme.MustNew(theme.Dark, colorprofile.TrueColor, true, theme.IconsAuto)
}

func keyPress(s string) tea.KeyPressMsg {
	switch s {
	case "enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter}
	case "down":
		return tea.KeyPressMsg{Code: tea.KeyDown}
	case "esc":
		return tea.KeyPressMsg{Code: tea.KeyEscape}
	}
	return tea.KeyPressMsg{Code: []rune(s)[0], Text: s}
}

func target() action.Target {
	return action.Target{Kind: resource.Pods, Refs: []resource.Ref{{Kind: "pods", Namespace: "payments", Name: "api-1"}}}
}

func run(t *testing.T, cmd tea.Cmd) ParamsMsg {
	t.Helper()
	if cmd == nil {
		t.Fatal("no command")
	}
	msg, ok := cmd().(ParamsMsg)
	if !ok {
		t.Fatalf("unexpected message %T", cmd())
	}
	return msg
}

func TestPromptPickerFiltersAndPicks(t *testing.T) {
	d := action.Descriptor{ID: "pod.shell", Title: "Shell", Params: []action.Param{{Name: "container", Default: "auto"}}}
	p := NewResolvingPrompt(testTheme(), d, target(), func() string { return "*" })
	if !p.Loading() || !strings.Contains(ansi.Strip(p.View(100, 30)), "* Resolving parameters") {
		t.Fatal("loading state must show a spinner")
	}
	if _, closed := p.Update(keyPress("enter")); closed {
		t.Fatal("enter while loading must do nothing")
	}
	p.Resolved([]action.Param{{Name: "container", Prompt: "Container", Choices: []string{"api", "envoy", "istio-proxy"}, Default: "envoy"}}, nil)
	view := ansi.Strip(p.View(100, 30))
	if !strings.Contains(view, "▌ envoy  default") || !strings.Contains(view, "3 choices") {
		t.Fatalf("default must be preselected:\n%s", view)
	}
	for _, r := range "prx" {
		p.Update(keyPress(string(r)))
	}
	if view := ansi.Strip(p.View(100, 30)); !strings.Contains(view, "1/3") || !strings.Contains(view, "istio-proxy") {
		t.Fatalf("fuzzy filter:\n%s", view)
	}
	cmd, closed := p.Update(keyPress("enter"))
	if !closed || run(t, cmd).Target.Params["container"] != "istio-proxy" {
		t.Fatal("enter must pick the match")
	}
}

func TestPromptNoMatch(t *testing.T) {
	d := action.Descriptor{ID: "x", Title: "X", Params: []action.Param{{Name: "k", Choices: []string{"a", "b"}}}}
	p := NewPrompt(testTheme(), d, target())
	for _, r := range "zzz" {
		p.Update(keyPress(string(r)))
	}
	if _, closed := p.Update(keyPress("enter")); closed || !strings.Contains(ansi.Strip(p.View(100, 30)), "No matching choice") {
		t.Fatal("no match must keep the dialog open with a message")
	}
}

func TestPromptFallbackAndSingleChoice(t *testing.T) {
	d := action.Descriptor{ID: "pod.shell", Title: "Shell", Params: []action.Param{{Name: "container", Default: "auto"}}}
	p := NewResolvingPrompt(testTheme(), d, target(), nil)
	p.Resolved(nil, errors.New("timeout"))
	view := ansi.Strip(p.View(100, 30))
	if !strings.Contains(view, "Defaults could not be resolved: timeout") || !strings.Contains(view, "› auto") {
		t.Fatalf("fallback to static params:\n%s", view)
	}
	if cmd, closed := p.Update(keyPress("enter")); !closed || run(t, cmd).Target.Params["container"] != "auto" {
		t.Fatal("static default must be accepted")
	}

	p = NewResolvingPrompt(testTheme(), d, target(), nil)
	p.Resolved([]action.Param{{Name: "container", Choices: []string{"worker"}}}, nil)
	cmd, done := p.Done()
	if !done || run(t, cmd).Target.Params["container"] != "worker" {
		t.Fatal("a single choice must be filled without asking")
	}
}

func TestPromptMultiStep(t *testing.T) {
	d := action.Descriptor{ID: "pf", Title: "Port-forward", Params: []action.Param{
		{Name: "localPort", Default: "8080"}, {Name: "remotePort", Choices: []string{"8080", "9901"}},
	}}
	p := NewPrompt(testTheme(), d, target())
	if !strings.Contains(ansi.Strip(p.View(100, 30)), "(1/2)") {
		t.Fatal("step counter")
	}
	p.Update(keyPress("enter"))
	p.Update(keyPress("down"))
	cmd, closed := p.Update(keyPress("enter"))
	msg := run(t, cmd)
	if !closed || msg.Target.Params["localPort"] != "8080" || msg.Target.Params["remotePort"] != "9901" {
		t.Fatalf("params %v", msg.Target.Params)
	}
	if _, closed := NewPrompt(testTheme(), d, target()).Update(keyPress("esc")); !closed {
		t.Fatal("esc cancels")
	}
}
