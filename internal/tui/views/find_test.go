package views

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
)

func TestFindViewSearchAndOpen(t *testing.T) {
	fake := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	env := testEnv(t, fake, 0)
	v := NewFindView(env)
	v.allNS = true
	v.input.SetValue("api")
	v.runSearch()
	if len(v.res.Hits) == 0 {
		t.Fatalf("expected hits for 'api', got %+v (cached=%d, ns=%q)", v.res, v.res.CachedKinds, env.Session.Namespace)
	}
	out := ansi.Strip(v.View(100, 15))
	if !strings.Contains(out, "api") || !strings.Contains(out, "hit(s)") {
		t.Fatalf("unexpected FindView output:\n%s", out)
	}
	_, cmd := v.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("expected Enter to open selected hit")
	}
	if _, ok := cmd().(msgs.OpenQuery); !ok {
		t.Fatalf("expected OpenQuery, got %#v", cmd())
	}
	_, cmd = v.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if _, ok := cmd().(msgs.Pop); !ok {
		t.Fatalf("expected Pop on Esc, got %#v", cmd())
	}
}
