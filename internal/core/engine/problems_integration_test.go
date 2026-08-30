//go:build integration

package engine

import (
	"testing"
	"time"

	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// The seed's crasher deployment crash-loops for good: the real engine
// reports its pod, critical, with its owner and the last exit.
func TestIntegrationProblems(t *testing.T) {
	eng, err := New(Options{Context: kindContext})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	deadline := time.Now().Add(60 * time.Second)
	var rep ProblemReport
	for time.Now().Before(deadline) {
		rep = eng.Problems("payments")
		if rep.Synced {
			for _, p := range rep.Problems {
				if p.Ref.Kind == resource.Pods.ID() && p.Owner != nil && p.Owner.Name == "crasher" {
					// Between two crashes the pod runs for a moment: it is then
					// a recent restart (warning) rather than a crash loop.
					crashing := p.Severity == problems.Critical || (p.Severity == problems.Warning && p.Restarts > 0)
					if !crashing || p.Owner.Kind != resource.Deployments.ID() || p.Message == "" {
						t.Fatalf("crasher problem = %+v", p)
					}
					if len(rep.Unreadable) != 0 {
						t.Fatalf("unreadable = %v", rep.Unreadable)
					}
					return
				}
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("crasher pod never reported: synced=%v problems=%+v", rep.Synced, rep.Problems)
}
