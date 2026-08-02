package builtin

import (
	"strings"

	"github.com/pmezard/go-difflib/difflib"
)

// unifiedDiff returns a unified diff of two texts ("" when they are equal),
// with 3 lines of context.
func unifiedDiff(fromName, toName, from, to string) string {
	if from == to {
		return ""
	}
	out, err := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
		A:        difflib.SplitLines(ensureNewline(from)),
		B:        difflib.SplitLines(ensureNewline(to)),
		FromFile: fromName,
		ToFile:   toName,
		Context:  3,
	})
	if err != nil {
		// difflib only fails on writer errors (strings.Builder never does).
		return "--- " + fromName + "\n+++ " + toName + "\n"
	}
	return out
}

func ensureNewline(s string) string {
	if s == "" || strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}
