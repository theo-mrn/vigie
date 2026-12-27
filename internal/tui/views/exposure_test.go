package views

import (
	"strings"
	"testing"

	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"

	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/core/graph"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

func TestExposureTabRegisteredAndRenders(t *testing.T) {
	tabs := DefaultTabs().All()
	ubIdx, expIdx := -1, -1
	for i, tb := range tabs {
		if tb.ID() == TabUsedBy {
			ubIdx = i
		}
		if tb.ID() == TabExposure {
			expIdx = i
		}
	}
	if ubIdx < 0 || expIdx <= ubIdx {
		t.Fatalf("TabExposure must follow TabUsedBy (ub=%d, exp=%d)", ubIdx, expIdx)
	}

	f := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	ref := resource.Ref{Kind: resource.Deployments.ID(), Namespace: "payments", Name: "api"}
	gwRef := resource.Ref{Kind: resource.GatewayKindID, Namespace: "infra", Name: "edge"}
	rtRef := resource.Ref{Kind: resource.HTTPRouteKindID, Namespace: "payments", Name: "api-route"}
	svcRef := resource.Ref{Kind: resource.Services.ID(), Namespace: "payments", Name: "api"}
	sess, err := f.Session()
	if err != nil {
		t.Fatal(err)
	}
	f.Data(sess.Context).ExposureData = map[resource.Ref]graph.ExposureReport{
		ref: {
			Target:   ref,
			External: true,
			Summary:  "External (HTTPRoute api.example.com)",
			Chain: graph.ExposureChain{
				Entries:  []graph.ExposureEntry{{Kind: "HTTPRoute", Ref: &rtRef, Parent: &gwRef, Label: "api.example.com", External: true, TLS: true}},
				Services: []graph.ExposureNode{{Ref: svcRef, Label: "api", Detail: "ClusterIP :8080", Ready: true}},
			},
			NetPol: graph.NetPolSummary{IngressMode: "restricted", IngressAllow: []string{"from ns:env=prod on 8080/TCP"}, EgressMode: "deny-all"},
		},
	}

	env := testEnv(t, f, 0)
	env.Theme = theme.MustNew(theme.Dark, colorprofile.Ascii, true, theme.IconsASCII)
	tab := newExposureTab(env)
	tab.SetTarget(Target{Kind: resource.Deployments, Ref: ref, Valid: true}, true, true)
	out := ansi.Strip(tab.View(100, 30, true))
	for _, want := range []string{"EXTERNAL", "Exposure Chain", "->", "Gateway infra/edge", "restricted", "deny-all"} {
		if !strings.Contains(out, want) {
			t.Errorf("exposure tab output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "→") {
		t.Errorf("expected ASCII arrow in ascii icon mode, got:\n%s", out)
	}
}
