package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/exp/golden"
	"github.com/charmbracelet/x/exp/teatest/v2"

	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
)

const (
	testW = 120
	testH = 30
)

func fixedNow() time.Time { return enginetest.Epoch }

// harness drives the real Bubble Tea program on the fake engine with a
// fixed size, clock and color profile.
type harness struct {
	t  *testing.T
	m  *Model
	tm *teatest.TestModel
}

func newHarness(t *testing.T, f *enginetest.Fake, opts Options) *harness {
	t.Helper()
	return newHarnessSized(t, f, opts, testW, testH)
}

func newHarnessSized(t *testing.T, f *enginetest.Fake, opts Options, w, h int) *harness {
	t.Helper()
	if opts.Theme == "" {
		opts.Theme = "dark"
	}
	if opts.Icons == "" {
		opts.Icons = "auto"
	}
	t.Setenv("VIGIE_NERD_FONT", "")
	t.Setenv("LANG", "en_US.UTF-8")
	m, err := newModel(context.Background(), f, opts, fixedNow, colorprofile.TrueColor)
	if err != nil {
		t.Fatal(err)
	}
	tm := teatest.NewTestModel(t, m,
		teatest.WithInitialTermSize(w, h),
		teatest.WithProgramOptions(tea.WithColorProfile(colorprofile.TrueColor)),
	)
	t.Cleanup(func() {
		_ = tm.Quit()
		tm.WaitFinished(t, teatest.WithFinalTimeout(5*time.Second))
		m.Close()
	})
	return &harness{t: t, m: m, tm: tm}
}

// waitFor waits until the rendered frame contains every string.
func (h *harness) waitFor(subs ...string) {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		frame := ansi.Strip(h.m.LastFrame())
		ok := true
		for _, s := range subs {
			if !strings.Contains(frame, s) {
				ok = false
				break
			}
		}
		if ok {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("frame never showed %q; last frame:\n%s", subs, frame)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitGone waits until the rendered frame no longer contains s.
func (h *harness) waitGone(s string) {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for strings.Contains(ansi.Strip(h.m.LastFrame()), s) {
		if time.Now().After(deadline) {
			h.t.Fatalf("frame still shows %q:\n%s", s, ansi.Strip(h.m.LastFrame()))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (h *harness) key(s string) {
	h.t.Helper()
	h.tm.Send(keyMsg(s))
}

func (h *harness) typeText(s string) {
	for _, r := range s {
		h.tm.Send(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

// stop quits the program: the test may then use the model itself.
func (h *harness) stop() {
	h.t.Helper()
	if err := h.tm.Quit(); err != nil {
		h.t.Fatal(err)
	}
	h.tm.WaitFinished(h.t, teatest.WithFinalTimeout(5*time.Second))
}

// golden quits the program and compares the final frame, without colors.
func (h *harness) golden() {
	h.t.Helper()
	h.stop()
	golden.RequireEqual(h.t, ansi.Strip(h.m.Render())+"\n")
}

func keyMsg(s string) tea.KeyPressMsg {
	switch s {
	case "enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter}
	case "esc":
		return tea.KeyPressMsg{Code: tea.KeyEscape}
	case "tab":
		return tea.KeyPressMsg{Code: tea.KeyTab}
	case "down":
		return tea.KeyPressMsg{Code: tea.KeyDown}
	case "up":
		return tea.KeyPressMsg{Code: tea.KeyUp}
	case "backspace":
		return tea.KeyPressMsg{Code: tea.KeyBackspace}
	case "space":
		return tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}
	}
	if rest, ok := strings.CutPrefix(s, "ctrl+"); ok {
		return tea.KeyPressMsg{Code: rune(rest[0]), Mod: tea.ModCtrl}
	}
	r := []rune(s)[0]
	return tea.KeyPressMsg{Code: r, Text: s}
}

func TestGoldenPodsList(t *testing.T) {
	h := newHarness(t, enginetest.New(enginetest.Deterministic(fixedNow())...), Options{AllNamespaces: true})
	h.waitFor("Pods (23)", "Problems (13)", "Metadata")
	h.golden()
}

func TestGoldenFilteredList(t *testing.T) {
	h := newHarness(t, enginetest.New(enginetest.Deterministic(fixedNow())...), Options{AllNamespaces: true})
	h.waitFor("Pods (23)")
	h.key("/")
	h.typeText("back")
	h.waitFor("(3/23)")
	h.key("enter")
	h.waitFor("/ back")
	h.golden()
}

func TestGoldenPaletteOpen(t *testing.T) {
	h := newHarness(t, enginetest.New(enginetest.Deterministic(fixedNow())...), Options{Namespace: "payments"})
	h.waitFor("Pods (")
	h.key("ctrl+k")
	h.typeText("dep")
	h.waitFor("› dep", "Deployments")
	h.golden()
}

func TestGoldenDetailYAML(t *testing.T) {
	h := newHarness(t, enginetest.New(enginetest.Deterministic(fixedNow())...), Options{Namespace: "payments"})
	h.waitFor("Pods (")
	h.key("j")
	h.key("y")
	h.waitFor("apiVersion: v1", "qjvl2")
	h.golden()
}

func TestGoldenConfirmModal(t *testing.T) {
	h := newHarness(t, enginetest.New(enginetest.Deterministic(fixedNow())...), Options{Namespace: "payments"})
	h.waitFor("Pods (")
	h.key("d")
	h.waitFor("Cancel", "Delete")
	h.golden()
}

func TestGoldenProdHeader(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(fixedNow())...)
	if _, err := f.SwitchContext(context.Background(), enginetest.ContextProd); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, f, Options{})
	h.waitFor("PROD", "Pods (")
	h.golden()
}

func TestGoldenForbiddenView(t *testing.T) {
	h := newHarness(t, enginetest.New(enginetest.Deterministic(fixedNow())...), Options{Namespace: "payments"})
	h.waitFor("Pods (")
	h.key(":")
	h.typeText("cr")
	h.key("enter")
	h.waitFor("Forbidden")
	h.golden()
}
