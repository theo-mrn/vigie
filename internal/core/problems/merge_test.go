package problems

import (
	"testing"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestMerge(t *testing.T) {
	ref := func(name string) resource.Ref {
		return resource.Ref{Kind: "pods", Namespace: "a", Name: name}
	}
	withUID := ref("warned")
	withUID.UID = "u1"
	owner := &resource.Ref{Kind: "deployments.apps", Namespace: "a", Name: "d"}
	detected := []Problem{
		{Ref: ref("broken"), Severity: Critical, Status: "CrashLoopBackOff"},
		{Ref: withUID, Severity: Warning, Status: "Restarting", Owner: owner, Restarts: 3, ResourceVersion: "7"},
	}
	src := contrib.Plugin("x")
	got := Merge(detected, []Problem{
		{Ref: ref("broken"), Severity: Critical, Status: "same severity", Source: src},
		{Ref: ref("warned"), Severity: Critical, Status: "worse", Source: src},
		{Ref: ref("new"), Severity: Warning, Status: "new", Source: src},
		{Ref: ref("new"), Severity: Warning, Status: "twice", Source: contrib.Plugin("y")},
	})
	if len(got) != 3 {
		t.Fatalf("got %+v", got)
	}
	want := []struct{ name, status string }{{"broken", "CrashLoopBackOff"}, {"warned", "worse"}, {"new", "new"}}
	for i, w := range want {
		if got[i].Ref.Name != w.name || got[i].Status != w.status {
			t.Errorf("%d: %s %q, want %s %q", i, got[i].Ref.Name, got[i].Status, w.name, w.status)
		}
	}
	if p := got[1]; p.Ref.UID != "u1" || p.Owner != owner || p.Restarts != 3 || p.ResourceVersion != "7" {
		t.Errorf("what Vigie knows of the object is lost: %+v", p)
	}
	if detected[1].Status != "Restarting" {
		t.Error("input modified")
	}
}
