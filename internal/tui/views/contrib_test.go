package views

import (
	"context"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// tabEngine renders a tab asking to be rendered again.
type tabEngine struct {
	engine.Engine
	after time.Duration
}

func (e *tabEngine) RenderTab(context.Context, string, resource.Ref) (engine.TabContent, error) {
	return engine.TabContent{Details: render.Details{RefreshAfter: e.after}}, nil
}

func TestContribTabRefresh(t *testing.T) {
	eng := &tabEngine{after: time.Millisecond}
	env := &Env{Ctx: t.Context(), Engine: eng}
	tab := contribTabDef{}.New(env).(*contribTab)
	tab.target = Target{Valid: true}
	tab.Activate()
	rendered := func() contribTabMsg {
		return contribTabMsg{tab: tab.id, seq: tab.seq, key: tab.key(), content: engine.TabContent{Details: render.Details{RefreshAfter: eng.after}}}
	}
	cmd := tab.Update(rendered())
	if cmd == nil || tab.loading {
		t.Fatal("the tab must schedule its refresh")
	}
	msg := cmd()
	if tab.Update(msg) == nil || !tab.loading {
		t.Fatal("the tab must render again")
	}
	stale := msg
	msg = tab.Update(rendered())()
	if tab.Update(stale) != nil || tab.loading {
		t.Error("the refresh of an older content must be ignored")
	}
	tab.Deactivate()
	if tab.Update(msg) != nil || tab.loading {
		t.Error("a hidden tab must not render")
	}
	if tab.Activate() == nil || !tab.loading {
		t.Error("shown again, it must render at once")
	}
	eng.after = 0
	if tab.Update(rendered()) != nil {
		t.Error("a content that asks for nothing must not be refreshed")
	}
	tab.Deactivate()
	if tab.Activate() != nil {
		t.Error("and not rendered again when shown")
	}
}
