package tui

import (
	"testing"

	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
)

func TestImpersonationBannerAndReturn(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	h := newHarness(t, f, Options{})
	h.waitFor("Pods")
	h.tm.Send(msgs.Impersonate{User: "payments/api"})
	h.waitFor("as: sa:payments/api", "READ-ONLY")
	// Picking the current context again means "as myself".
	h.tm.Send(msgs.SwitchContext{Name: enginetest.ContextDev})
	h.waitGone("as: sa:payments/api")
}
