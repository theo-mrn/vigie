package palette

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"

	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/keys"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

func testEntries(t *testing.T, withSelection bool) []Entry {
	t.Helper()
	f := enginetest.New()
	s, err := f.Session()
	if err != nil {
		t.Fatal(err)
	}
	ctx := Context{Engine: f, Session: s, Namespace: "payments", Keys: keys.Default()}
	if withSelection {
		k, _ := f.LookupKind(resource.Pods.ID())
		ctx.Kind, ctx.HasKind = k, true
		ctx.Selection = []resource.Ref{{Kind: k.ID(), Namespace: "payments", Name: "api-1"}}
	}
	reg := DefaultRegistry(nil, []Command{{ID: msgs.CmdQuit, Title: "Quit Vigie", Keywords: []string{"exit"}, Msg: msgs.Command{ID: msgs.CmdQuit}}})
	return reg.Entries(ctx)
}

func newPalette(t *testing.T, h *History, query string, command bool) *Model {
	t.Helper()
	th := theme.MustNew(theme.Dark, colorprofile.TrueColor, true, theme.IconsAuto)
	return New(th, testEntries(t, false), h, query, command)
}

func typeIn(m *Model, s string) {
	for _, r := range s {
		m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

func first(t *testing.T, m *Model) Entry {
	t.Helper()
	e, ok := m.Selected()
	if !ok {
		t.Fatalf("nothing selected for %q (items %v)", m.Query(), m.Items())
	}
	return e
}

func TestK9sAliases(t *testing.T) {
	for q, want := range map[string]string{
		"po":     "kind:" + resource.Pods.ID(),
		"deploy": "kind:deployments.apps",
		"svc":    "kind:services",
		"cm":     "kind:configmaps",
		"app":    "kind:applications.argoproj.io",
	} {
		m := newPalette(t, NewHistory(10), "", true)
		typeIn(m, q)
		if e := first(t, m); e.ID != want {
			t.Errorf(":%s selects %q, want %q", q, e.ID, want)
		}
	}
}

func TestScopes(t *testing.T) {
	m := newPalette(t, NewHistory(10), "", true)
	typeIn(m, "ns check")
	e := first(t, m)
	if e.Category != CatNamespaces {
		t.Fatalf(":ns check → %q (%s)", e.Title, e.Category)
	}
	if sw, ok := e.Msg.(msgs.SwitchNamespace); !ok || sw.Namespace != "checkout" {
		t.Errorf(":ns check → %#v", e.Msg)
	}
	for _, it := range m.Items() {
		if it == "Pods" {
			t.Error("the ns scope must hide resources")
		}
	}

	m = newPalette(t, NewHistory(10), "", true)
	typeIn(m, "ctx prod")
	e = first(t, m)
	if sw, ok := e.Msg.(msgs.SwitchContext); !ok || sw.Name != enginetest.ContextProd {
		t.Errorf(":ctx prod → %#v", e.Msg)
	}
	if !e.Danger {
		t.Error("a protected context must be flagged")
	}
}

func TestHistoryBoostsAndRecent(t *testing.T) {
	h := NewHistory(3)
	m := newPalette(t, h, "", false)
	typeIn(m, "secrets")
	cmd, closed := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !closed || cmd == nil {
		t.Fatal("enter must choose and close")
	}
	if _, ok := cmd().(msgs.OpenKind); !ok {
		t.Fatal("choosing a kind must open it")
	}
	if h.Rank("kind:secrets") != 0 {
		t.Fatalf("history: %v", h.IDs())
	}

	m = newPalette(t, h, "", false)
	if e := first(t, m); e.ID != "kind:secrets" || m.Items()[0] != "Secrets" {
		t.Errorf("empty query must start with recent entries, got %v", m.Items()[:3])
	}

	for _, id := range []string{"a", "b", "c", "d"} {
		h.Push(id)
	}
	if got := h.IDs(); len(got) != 3 || got[0] != "d" || got[2] != "b" {
		t.Errorf("history cap/order: %v", got)
	}
	h.Push("c")
	if got := h.IDs(); got[0] != "c" || len(got) != 3 {
		t.Errorf("re-push must move to front without duplicate: %v", got)
	}
}

func TestQuitAndClose(t *testing.T) {
	m := newPalette(t, NewHistory(1), "", true)
	typeIn(m, "q")
	cmd, closed := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !closed || cmd == nil {
		t.Fatal(":q must close")
	}
	if c, ok := cmd().(msgs.Command); !ok || c.ID != msgs.CmdQuit {
		t.Errorf(":q → %#v", cmd())
	}

	m = newPalette(t, NewHistory(1), "", true)
	if _, closed := m.Update(tea.KeyPressMsg{Code: tea.KeyBackspace}); !closed {
		t.Error("backspace on an empty : must close")
	}
	m = newPalette(t, NewHistory(1), "", false)
	if _, closed := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape}); !closed {
		t.Error("esc must close")
	}
}

func TestActionsNeedSelection(t *testing.T) {
	th := theme.MustNew(theme.Dark, colorprofile.TrueColor, true, theme.IconsAuto)
	for _, e := range testEntries(t, false) {
		if e.Category == CatActions {
			t.Fatalf("action %q listed without a selection", e.Title)
		}
	}
	m := New(th, testEntries(t, true), NewHistory(1), "", false)
	typeIn(m, "shell")
	e := first(t, m)
	if ra, ok := e.Msg.(msgs.RunAction); !ok || ra.Action.ID != enginetest.ActionShell {
		t.Errorf("shell → %#v", e.Msg)
	}
	if e.Hint != "s" {
		t.Errorf("action hint = %q", e.Hint)
	}
}

func TestRegistryReplaceAndUnregister(t *testing.T) {
	r := &Registry{}
	r.Register(CommandsSource{Commands: []Command{{ID: "a", Title: "A"}}})
	r.Register(CommandsSource{Commands: []Command{{ID: "b", Title: "B"}}})
	if got := r.Entries(Context{}); len(got) != 1 || got[0].Title != "B" {
		t.Errorf("register must replace by ID: %v", got)
	}
	r.Unregister("commands")
	if got := r.Entries(Context{}); len(got) != 0 {
		t.Errorf("unregister: %v", got)
	}
}

func TestViewFits(t *testing.T) {
	m := newPalette(t, NewHistory(1), "", false)
	out := m.View(70, 20)
	w, h := 0, 0
	for _, l := range splitLines(out) {
		h++
		w = max(w, textWidth(l))
	}
	if w > 70 || h > 20 {
		t.Errorf("palette view %dx%d exceeds 70x20", w, h)
	}
}
