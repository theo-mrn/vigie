package tui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/tui/state"
	"github.com/theo-mrn/vigie/internal/tui/views"
)

// ---- resizable panels ------------------------------------------------------

func TestGoldenResizedSplit(t *testing.T) {
	h := newHarness(t, enginetest.New(enginetest.Deterministic(fixedNow())...), Options{Namespace: "payments"})
	h.waitFor("Pods (6)", "Usage")
	for range 3 {
		h.key("L") // grow the list: 66 → 78 columns
	}
	h.waitFor("Service Acc…") // the narrower panel
	h.golden()
}

func TestSplitDragPersists(t *testing.T) {
	dir := t.TempDir()
	h := newHarness(t, enginetest.New(enginetest.Deterministic(fixedNow())...), Options{Namespace: "payments", StateDir: dir})
	h.waitFor("Pods (6)", "Usage")
	border := views.SidebarW + 66 - 1 // default list width 66, after the sidebar
	h.tm.Send(tea.MouseClickMsg{X: border, Y: 10, Button: tea.MouseLeft})
	h.waitFor("↔ 55%")
	h.tm.Send(tea.MouseMotionMsg{X: border - 24, Y: 10, Button: tea.MouseLeft})
	h.waitFor("↔ 35%")
	// Released over the footer: the drag still ends.
	h.tm.Send(tea.MouseReleaseMsg{X: border - 24, Y: testH - 1, Button: tea.MouseLeft})
	h.waitGone("↔")
	st := waitState(t, dir, func(s state.State) bool { return s.Layout.Split > 0 })
	if st.Layout.Split < 0.34 || st.Layout.Split > 0.36 {
		t.Fatalf("split persisted as %v", st.Layout.Split)
	}
}

func TestStackedOnNarrowTallTerminal(t *testing.T) {
	h := newHarnessSized(t, enginetest.New(enginetest.Deterministic(fixedNow())...), Options{Namespace: "payments"}, 90, 44)
	h.waitFor("Pods (6)", "Usage") // details under the list, not collapsed
	frame := ansi.Strip(h.m.LastFrame())
	lines := strings.Split(frame, "\n")
	pods, details := -1, -1
	for i, l := range lines {
		if strings.Contains(l, "Pods (6)") && pods < 0 {
			pods = i
		}
		if strings.Contains(l, "Details") && details < 0 {
			details = i
		}
	}
	if pods < 0 || details <= pods {
		t.Fatalf("details must be stacked under the list:\n%s", frame)
	}
	h.key("|") // back to side by side
	deadline := time.Now().Add(5 * time.Second)
	for {
		first := strings.SplitN(ansi.Strip(h.m.LastFrame()), "\n", 3)[1]
		if strings.Contains(first, "Pods (6)") && strings.Contains(first, "Details") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("| must put the panels side by side:\n%s", ansi.Strip(h.m.LastFrame()))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ---- metrics ---------------------------------------------------------------

func TestGoldenSparklineDetails(t *testing.T) {
	h := newHarness(t, enginetest.New(enginetest.Deterministic(fixedNow())...), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key("j")
	h.key("j")
	h.key("j") // worker-…-kghgf leaks memory: near its limit
	h.waitFor("kghgf", "near limit")
	h.golden()
}

func TestMetricsUnavailable(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(fixedNow())...)
	f.SetMetricsAvailable(false)
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)", "metrics-server unavailable")
}

// ---- narrow terminals --------------------------------------------------------

func TestGolden80x24Pods(t *testing.T) {
	h := newHarnessSized(t, enginetest.New(enginetest.Deterministic(fixedNow())...), Options{Namespace: "payments"}, 80, 24)
	h.waitFor("Pods (6)", "CrashLoopBackOff", "37 (40s ago)")
	h.golden()
}

// ---- params ----------------------------------------------------------------

func TestGoldenParamsPicker(t *testing.T) {
	h := newHarness(t, enginetest.New(enginetest.Deterministic(fixedNow())...), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key("s")
	h.waitFor("Container", "envoy", "2 choices")
	h.key("down")
	h.waitFor("▌ envoy")
	h.golden()
}

// ---- user theme --------------------------------------------------------------

const testTheme = `name: test-nord
extends: dark
colors:
  accent: "#88c0d0"
  header: "#3b4252"
  headerFg: "#eceff4"
  ok: green
  bad: 167
`

func TestGoldenUserTheme(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nord.yaml")
	if err := os.WriteFile(path, []byte(testTheme), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, enginetest.New(enginetest.Deterministic(fixedNow())...), Options{Namespace: "payments", Theme: path})
	h.waitFor("Pods (6)")
	if h.m.env.Theme.Name != "test-nord" || !h.m.env.Theme.Custom {
		t.Fatalf("theme = %q", h.m.env.Theme.Name)
	}
	if raw := h.m.LastFrame(); !strings.Contains(raw, "136;192;208") || !strings.Contains(raw, "59;66;82") {
		t.Fatal("user colors (accent, header) not applied")
	}
	h.key("ctrl+k")
	h.typeText("theme")
	h.key("enter")
	h.waitFor("Theme: dark") // the cycle goes on to the built-in themes
	h.key("ctrl+k")
	h.typeText("theme")
	h.key("enter")
	h.waitFor("Theme: light")
	h.key("ctrl+k")
	h.typeText("theme")
	h.key("enter")
	h.waitFor("Theme: high-contrast")
	h.key("ctrl+k")
	h.typeText("theme")
	h.key("enter")
	h.waitFor("Theme: test-nord")
	h.golden()
}

func TestBrokenThemeFallsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(path, []byte("colors:\n  acent: \"#zzz\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, enginetest.New(enginetest.Deterministic(fixedNow())...), Options{Namespace: "payments", Theme: path})
	h.waitFor("Pods (6)", "colors.acent: unknown role", "you mean accent")
}

func TestThemeHotReload(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the 1s tick")
	}
	path := filepath.Join(t.TempDir(), "live.yaml")
	if err := os.WriteFile(path, []byte(testTheme), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, enginetest.New(enginetest.Deterministic(fixedNow())...), Options{Namespace: "payments", Theme: path})
	h.waitFor("Pods (6)")
	h.m.themeMod = h.m.themeMod.Add(-1e9) // the file looks newer than what was loaded
	if err := os.WriteFile(path, []byte(strings.Replace(testTheme, "#88c0d0", "#ff00ff", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	h.waitFor("Theme reloaded: test-nord")
}

// ---- aliases & keymap ------------------------------------------------------------

func TestAliasOpensKind(t *testing.T) {
	h := newHarness(t, enginetest.New(enginetest.Deterministic(fixedNow())...), Options{
		Namespace: "payments", Aliases: map[string]string{"dp": "deployments", "po": "secrets", "zz": "nothing"},
	})
	h.waitFor("Pods (6)", "alias po → secrets: overrides the built-in", "alias zz → nothing")
	h.key(":")
	h.typeText("dp")
	h.waitFor(":dp")
	h.key("enter")
	h.waitFor("Deployments (")
	h.key(":")
	h.typeText("po") // the user alias wins over the built-in one
	h.key("enter")
	h.waitFor("Secrets (")
}

func TestKeymapConflictToast(t *testing.T) {
	h := newHarness(t, enginetest.New(enginetest.Deterministic(fixedNow())...), Options{
		Namespace: "payments", Keys: map[string][]string{"wide": {"d"}, "bogus": {"x"}, "filter": {"ctrl+shift+"}},
	})
	h.waitFor("Pods (6)", "key d: ", "keys: bogus", "invalid key")
}

func TestKeyBindsCommand(t *testing.T) {
	h := newHarnessSized(t, enginetest.New(enginetest.Deterministic(fixedNow())...), Options{
		Namespace: "payments", Keys: map[string][]string{"theme.cycle": {"T"}},
		Aliases: map[string]string{"dp": "deployments"},
	}, testW, 60)
	h.waitFor("Pods (6)")
	h.key("T")
	h.waitFor("Theme: light")
	h.key("?")
	h.waitFor("Commands (config)", "Theme: next", "Aliases (palette)", ":dp", "grow list")
}

func TestGoldenHelp(t *testing.T) {
	h := newHarness(t, enginetest.New(enginetest.Deterministic(fixedNow())...), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key("?")
	h.waitFor("Keyboard shortcuts", "reset split")
	h.golden()
}

// ---- persistence ---------------------------------------------------------------

func waitState(t *testing.T, dir string, ok func(state.State) bool) state.State {
	t.Helper()
	var st state.State
	for range 500 {
		data, err := os.ReadFile(state.Path(dir))
		if err == nil && json.Unmarshal(data, &st) == nil && ok(st) {
			return st
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("state never matched; last %+v", st)
	return st
}

func TestStateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	f := enginetest.New(enginetest.Deterministic(fixedNow())...)
	h := newHarness(t, f, Options{Namespace: "payments", StateDir: dir})
	h.waitFor("Pods (6)")
	h.key("w")
	h.key(":")
	h.typeText("deploy")
	h.key("enter")
	h.waitFor("Deployments (")
	st := waitState(t, dir, func(s state.State) bool {
		return s.Wide != nil && *s.Wide && len(s.History) > 0 && s.LastKind[enginetest.ContextDev] != ""
	})
	if st.History[0] != "kind:deployments.apps" {
		t.Fatalf("history %v", st.History)
	}
	fi, err := os.Stat(state.Path(dir))
	if err != nil || (posixModes && fi.Mode().Perm() != 0o600) {
		t.Fatalf("state file mode: %v %v", fi.Mode(), err)
	}
	// A new session restores the kind, the wide mode and the history.
	h2 := newHarness(t, enginetest.New(enginetest.Deterministic(fixedNow())...), Options{Namespace: "payments", StateDir: dir})
	h2.waitFor("Deployments (")
	if !h2.m.env.Wide || len(h2.m.history.IDs()) == 0 {
		t.Fatal("wide mode or history not restored")
	}
}

func TestCorruptStateIsNotFatal(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(state.Path(dir), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, enginetest.New(enginetest.Deterministic(fixedNow())...), Options{Namespace: "payments", StateDir: dir})
	h.waitFor("Pods (6)", "state file unreadable")
}
