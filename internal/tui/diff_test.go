package tui

import (
	"context"
	"strings"
	"testing"

	"github.com/theo-mrn/vigie/internal/core/diff"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
)

// :diff opens on the object under the cursor.
func TestDiffOpensOnSelection(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	got := make(chan diff.Request, 4)
	f.SetDiffFunc(func(_ context.Context, req diff.Request) (diff.Result, error) {
		got <- req
		return diff.Result{Summary: "No drift detected"}, nil
	})
	h := newHarness(t, f, Options{})
	h.waitFor("Pods")
	h.tm.Send(msgs.OpenQuery{Query: engine.Query{Kind: resource.Deployments, Namespace: "payments"}})
	h.waitFor("Deployments (3)")
	h.key(":")
	h.typeText("diff")
	h.key("enter")
	h.waitFor("No drift detected")
	if req := <-got; req.KindID != resource.Deployments.ID() || req.Name == "" || req.Namespace != "payments" {
		t.Fatalf("diff request = %+v", req)
	}
	if !strings.Contains(h.m.LastFrame(), "deploy/") {
		t.Error("the view does not name the object compared")
	}
}
