package security

import (
	"strings"
	"testing"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestCompareRefStringsMatchesString(t *testing.T) {
	kinds := []string{"", "pods", "pods.x", "pod", "deployments.apps"}
	nss := []string{"", "a", "a/b", "ab", "payments"}
	names := []string{"", "x", "x/y", "api", "api-1"}
	var refs []resource.Ref
	for _, k := range kinds {
		for _, ns := range nss {
			for _, n := range names {
				refs = append(refs, resource.Ref{Kind: k, Namespace: ns, Name: n})
			}
		}
	}
	for _, a := range refs {
		for _, b := range refs {
			if got, want := compareRefStrings(a, b), strings.Compare(a.String(), b.String()); got != want {
				t.Fatalf("compare(%q, %q) = %d, want %d", a.String(), b.String(), got, want)
			}
		}
	}
	a, b := Finding{Target: refs[3]}, Finding{Target: refs[7]}
	if n := testing.AllocsPerRun(100, func() { CompareFindings(a, b) }); n != 0 {
		t.Fatalf("CompareFindings allocates %v times", n)
	}
}
