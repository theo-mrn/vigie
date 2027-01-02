package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/theo-mrn/vigie/internal/core/apps"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/views"
)

func showcase() *enginetest.Fake {
	return enginetest.New(append(enginetest.Deterministic(fixedNow()), enginetest.WithShowcase())...)
}

func TestAppScreensCycle(t *testing.T) {
	h := newHarnessSized(t, showcase(), Options{Namespace: "payments"}, 140, 40)
	h.waitFor("Pods (")
	h.key("a")
	h.waitFor("2 failing", "panic: runtime error", "2/3 ready", "a  timeline")
	h.key("right")
	h.key("a") // the same application on the next screen
	h.waitFor("What happened to fraud-scorer", "ImagePullBackOff", "before Vigie was watching")
	h.key("a")
	h.waitFor("Entry", "api.example.com", "fraud-scorer   deployment", "a  apps")
	h.key("a")
	h.waitFor("2 failing", "a  timeline")
	h.key("esc") // they replaced each other: one step back
	h.waitFor("Pods (")
	h.waitGone("2 failing")
}

func TestAppScreensDrawerAndNamespace(t *testing.T) {
	h := newHarnessSized(t, showcase(), Options{Namespace: "payments"}, 140, 40)
	h.waitFor("Problems (")
	h.command("flow")
	h.waitFor("Applications", "Uses")
	h.waitGone("Problems (")
	h.key("P")
	h.waitFor("Problems (")
	h.key("esc")
	h.waitGone("Problems (")
	h.command("ns monitoring")
	h.waitFor("ns monitoring", "Uses") // the screen stays, for the new scope
}

func TestTimelineWindow(t *testing.T) {
	h := newHarnessSized(t, showcase(), Options{Namespace: "payments"}, 140, 40)
	h.waitFor("Pods (")
	h.command("timeline")
	h.waitFor("window 6h", "Revision 8 rolled out")
	h.key("w")
	h.waitFor("window 24h")
	h.key("w")
	h.key("w")
	h.waitFor("window 6h")
	h.key("left") // 15 minutes earlier: the last restart is out of sight
	h.waitGone("qjvl2 restarted")
	h.key("right")
	h.waitFor("qjvl2 restarted")
}

// brokenCall is an application that fails because a Service refuses it.
func brokenCall(ns string) *engine.AppsReport {
	ref := func(k resource.Kind, name string) resource.Ref {
		return resource.Ref{Kind: k.ID(), Namespace: ns, Name: name}
	}
	db := ref(resource.Services, "postgres")
	return &engine.AppsReport{Synced: true, Namespace: ns, Report: apps.Report{
		Apps: []apps.App{{
			Ref: ref(resource.Deployments, "api"), Desired: 1,
			Problem: &problems.Problem{Severity: problems.Critical, Status: "CrashLoopBackOff", Message: "cannot connect to postgres:5432: connection refused"},
			Pods:    []apps.Pod{{Ref: ref(resource.Pods, "api-1"), Severity: problems.Critical, Restarts: 2}},
			Uses:    []apps.Link{{Ref: db, Guessed: true, Via: "DB_URL"}},
		}, {Ref: ref(resource.StatefulSets, "postgres"), Desired: 1, Ready: 1}},
		Services: []apps.Service{{Ref: db, Apps: []int{1}}},
	}}
}

func TestFlowStoresAndGuesses(t *testing.T) {
	f := showcase()
	f.SetApps(brokenCall("payments"))
	h := newHarnessSized(t, f, Options{Namespace: "payments"}, 140, 40)
	h.waitFor("Pods (")
	h.command("flow")
	h.waitFor("CrashLoopBackOff", "refused", "cannot connect to postgres")
	if n := strings.Count(ansi.Strip(h.m.LastFrame()), "postgres  "); n != 1 {
		t.Fatalf("a called database is shown once, on the right:\n%s", ansi.Strip(h.m.LastFrame()))
	}
	h.key("right")
	h.waitFor("postgres   statefulset", "Used by", "guessed from DB_URL")
	h.key("left")
	h.waitFor("api   deployment")
}

func TestAppScreensEmpty(t *testing.T) {
	f := showcase()
	f.SetApps(&engine.AppsReport{Synced: true})
	h := newHarnessSized(t, f, Options{Namespace: "payments"}, 120, 30)
	h.waitFor("Pods (")
	for range 3 {
		h.key("a")
		h.waitFor("No application here")
		for _, k := range []string{"down", "left", "right", "enter", "G", "l"} {
			h.key(k)
		}
	}
}

// Every screen fits its size exactly, in every icon set and theme, however
// small.
func TestAppScreensSizes(t *testing.T) {
	for _, o := range []Options{{}, {Icons: "ascii"}, {Theme: "no-color"}} {
		o.Namespace = "payments"
		h := newHarnessSized(t, showcase(), o, 120, 30)
		h.waitFor("Pods (")
		h.stop() // the views are drawn here, not by the program
		for _, id := range []string{views.ViewApps, views.ViewTimeline, views.ViewFlow} {
			def, _ := h.m.viewDefs.Lookup(id)
			v := def.New(h.m.env)
			v.Init()
			for _, sz := range [][2]int{{1, 1}, {8, 3}, {20, 6}, {40, 12}, {60, 20}, {79, 24}, {120, 30}, {260, 70}} {
				lines := strings.Split(v.View(sz[0], sz[1]), "\n")
				if len(lines) != sz[1] {
					t.Fatalf("%s %v %+v: %d lines", id, sz, o, len(lines))
				}
				for _, l := range lines {
					if w := ansi.StringWidth(l); w != sz[0] {
						t.Fatalf("%s %v %+v: line of %d columns: %q", id, sz, o, w, ansi.Strip(l))
					}
					if o.Icons == "ascii" && strings.ContainsAny(ansi.Strip(l), "─│▶▲↻▆←→") {
						t.Fatalf("%s: not ASCII: %q", id, ansi.Strip(l))
					}
				}
			}
			v.Close()
		}
	}
}
