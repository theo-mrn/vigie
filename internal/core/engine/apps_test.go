package engine

import (
	"slices"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/internal/core/apps"
)

func TestApps(t *testing.T) {
	ce := newClusterEnv(t, true, true, nil)
	deadline := time.Now().Add(10 * time.Second)
	rep := ce.e.Apps("shop")
	for !rep.Synced && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		rep = ce.e.Apps("shop")
	}
	if !rep.Synced || rep.Namespace != "shop" || len(rep.Observed) == 0 {
		t.Fatalf("report = %+v", rep)
	}
	if slices.ContainsFunc(rep.Apps, func(a apps.App) bool { return a.Ref.Namespace != "shop" }) {
		t.Fatalf("applications of another namespace: %+v", rep.Apps)
	}
	// A report already handed out never changes under its reader.
	held := slices.Clone(rep.Apps)
	time.Sleep(problemsTTL)
	ce.e.Apps("shop")
	for i := range held {
		if len(held[i].Spans) != len(rep.Apps[i].Spans) {
			t.Fatal("the report was changed after it was returned")
		}
	}
}
