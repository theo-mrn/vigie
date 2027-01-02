//go:build integration

package engine

import (
	"testing"
	"time"

	"github.com/theo-mrn/vigie/internal/core/problems"
)

func TestIntegrationApps(t *testing.T) {
	eng, err := New(Options{Context: kindContext})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	deadline := time.Now().Add(60 * time.Second)
	var rep AppsReport
	for time.Now().Before(deadline) {
		rep = eng.Apps("payments")
		for i := range rep.Apps {
			a := &rep.Apps[i]
			if rep.Synced && a.Ref.Name == "crasher" && a.Severity() >= problems.Warning {
				if len(a.Pods) == 0 || len(a.Marks) == 0 || len(a.Spans) == 0 || len(rep.Observed) == 0 {
					t.Fatalf("crasher = %+v, observed %v", a, rep.Observed)
				}
				return
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("crasher never reported: synced=%v apps=%+v", rep.Synced, rep.Apps)
}
