package report

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/theo-mrn/vigie/internal/core/security"
)

const baselineVersion = 1

// Baseline records accepted security findings so CI only fails on regressions.
type Baseline struct {
	Version int             `json:"version"`
	Entries []BaselineEntry `json:"entries"`
}

// BaselineEntry identifies one suppressed finding.
type BaselineEntry struct {
	Fingerprint string `json:"fingerprint"`
	RuleID      string `json:"ruleId"`
	Severity    string `json:"severity"`
	Target      string `json:"target"`
	Title       string `json:"title"`
}

// Fingerprint returns a deterministic identifier for f independent of cluster
// UIDs or file line numbers.
func Fingerprint(f security.Finding) string {
	h := sha256.New()
	_, _ = h.Write([]byte(strings.Join([]string{
		f.RuleID, f.Target.Kind, f.Target.Namespace, f.Target.Name, f.Title,
	}, "\x00")))
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// LoadBaseline reads and validates a baseline JSON file.
func LoadBaseline(path string) (*Baseline, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read baseline %s: %w", path, err)
	}
	var b Baseline
	if err := json.Unmarshal(data, &b); err != nil {
		return nil, fmt.Errorf("parse baseline %s: %w", path, err)
	}
	return &b, nil
}

// SaveBaseline writes findings as a sorted, deduplicated baseline JSON file.
func SaveBaseline(path string, findings []security.Finding) error {
	seen := make(map[string]bool, len(findings))
	entries := make([]BaselineEntry, 0, len(findings))
	for _, f := range findings {
		fp := Fingerprint(f)
		if seen[fp] {
			continue
		}
		seen[fp] = true
		entries = append(entries, BaselineEntry{
			Fingerprint: fp,
			RuleID:      f.RuleID,
			Severity:    f.Severity.String(),
			Target:      f.Target.String(),
			Title:       f.Title,
		})
	}
	slices.SortFunc(entries, func(a, b BaselineEntry) int {
		return strings.Compare(a.Fingerprint, b.Fingerprint)
	})
	doc := Baseline{Version: baselineVersion, Entries: entries}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("encode baseline: %w", err)
	}
	data = append(data, '\n')
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("create baseline directory: %w", err)
		}
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write baseline %s: %w", path, err)
	}
	return nil
}

// FilterBaseline returns findings not listed in b and the number suppressed.
func FilterBaseline(findings []security.Finding, b *Baseline) (kept []security.Finding, suppressed int) {
	if b == nil || len(b.Entries) == 0 {
		return findings, 0
	}
	known := make(map[string]bool, len(b.Entries))
	for _, e := range b.Entries {
		known[e.Fingerprint] = true
	}
	kept = make([]security.Finding, 0, len(findings))
	for _, f := range findings {
		if known[Fingerprint(f)] {
			suppressed++
			continue
		}
		kept = append(kept, f)
	}
	return kept, suppressed
}
