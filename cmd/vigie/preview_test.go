//go:build preview

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
)

// TestSiteCLIFrame renders `vigie problems -A --fail-on critical` on the
// showcase cluster of enginetest, as the terminal shows it (the CLI prints
// no colors; the prompt is dimmed), for the marketing site:
//
//	VIGIE_PREVIEW_DIR=/tmp/frames go test -tags preview -run TestSiteCLIFrame ./cmd/vigie/
func TestSiteCLIFrame(t *testing.T) {
	dir := os.Getenv("VIGIE_PREVIEW_DIR")
	if dir == "" {
		t.Skip("VIGIE_PREVIEW_DIR not set")
	}
	// The report's ages are relative to the wall clock (printProblems).
	f := enginetest.New(append(enginetest.Deterministic(time.Now()), enginetest.WithShowcase())...)
	var out strings.Builder
	if err := printProblems(&out, f, f.Problems(engine.AllNamespaces)); err != nil {
		t.Fatal(err)
	}
	const dim, reset = "\x1b[38;2;155;156;164m", "\x1b[m"
	prompt := dim + "$ " + reset
	lines := []string{prompt + "vigie problems -A --fail-on critical"}
	lines = append(lines, strings.Split(strings.TrimRight(out.String(), "\n"), "\n")...)
	lines = append(lines, prompt+"echo $?", "1", prompt)
	cols := 0
	for _, l := range lines {
		cols = max(cols, len([]rune(strings.ReplaceAll(strings.ReplaceAll(l, dim, ""), reset, ""))))
	}
	cols += 2
	if err := os.WriteFile(filepath.Join(dir, "cli-problems.ansi"), []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	b, _ := json.MarshalIndent(map[string]any{
		"frames": map[string]map[string]int{"cli-problems": {"cols": cols, "rows": len(lines)}},
		"order":  []string{"cli-problems"},
		"ragged": true, // plain output: short lines are padded silently
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "cli-frames.json"), append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}
