package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/core/security"
)

const testManifestPod = `apiVersion: v1
kind: Pod
metadata:
  name: web
  namespace: prod
spec:
  containers:
    - name: app
      image: nginx:latest
      securityContext:
        privileged: true
`

func TestSecurityCmdLocalFormatsAndStdin(t *testing.T) {
	dir := t.TempDir()
	mf := filepath.Join(dir, "pod.yaml")
	if err := os.WriteFile(mf, []byte(testManifestPod), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		format string
		want   string
	}{
		{"table", "VIG-POD-001"},
		{"json", `"fingerprint"`},
		{"sarif", `"version": "2.1.0"`},
		{"markdown", "## PSS & NSA-CISA Mapping"},
		{"md", "# Vigie Security Audit Report"},
	} {
		var buf bytes.Buffer
		err := runSecurity(t.Context(), nil, &buf, options{}, securityFlags{files: []string{mf}, format: tc.format, failOn: "never"})
		if err != nil {
			t.Fatalf("format %s error: %v", tc.format, err)
		}
		if !strings.Contains(buf.String(), tc.want) {
			t.Errorf("format %s output missing %q:\n%s", tc.format, tc.want, buf.String())
		}
		if tc.format == "json" || tc.format == "sarif" {
			var v any
			if err := json.Unmarshal(buf.Bytes(), &v); err != nil {
				t.Errorf("format %s produced invalid JSON: %v", tc.format, err)
			}
		}
	}

	// Stdin scan with --fail-on critical returns errSecurityFailed.
	var buf bytes.Buffer
	err := runSecurity(t.Context(), strings.NewReader(testManifestPod), &buf, options{}, securityFlags{
		files: []string{"-"}, format: "json", failOn: "critical",
	})
	if !errors.Is(err, errSecurityFailed) {
		t.Fatalf("expected errSecurityFailed, got %v", err)
	}
}

func TestSecurityCmdConfigCELAndBaseline(t *testing.T) {
	dir := t.TempDir()
	mf := filepath.Join(dir, "pod.yaml")
	if err := os.WriteFile(mf, []byte(testManifestPod), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgFile := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgFile, []byte(`
security:
  customRules:
    - id: TEAM-OWNER
      title: Pod must have owner label
      severity: critical
      kinds: [pods]
      expression: "has(object.metadata.labels) && has(object.metadata.labels.owner)"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	baselineFile := filepath.Join(dir, "baseline.json")

	// First run writes baseline (and fails on critical before baseline exists).
	var buf bytes.Buffer
	err := runSecurity(t.Context(), nil, &buf, options{configFile: cfgFile}, securityFlags{
		files: []string{mf}, format: "table", failOn: "critical", writeBaseline: baselineFile,
	})
	if !errors.Is(err, errSecurityFailed) {
		t.Fatalf("expected errSecurityFailed on initial run, got %v", err)
	}
	if !strings.Contains(buf.String(), "TEAM-OWNER") {
		t.Fatalf("expected custom CEL finding TEAM-OWNER, got:\n%s", buf.String())
	}

	// Second run with baseline suppresses all existing findings and passes.
	buf.Reset()
	err = runSecurity(t.Context(), nil, &buf, options{configFile: cfgFile}, securityFlags{
		files: []string{mf}, format: "table", failOn: "critical", baseline: baselineFile,
	})
	if err != nil {
		t.Fatalf("expected clean pass with baseline, got %v\n%s", err, buf.String())
	}
	if !strings.Contains(buf.String(), "suppressed by baseline") {
		t.Fatalf("expected baseline suppression notice, got:\n%s", buf.String())
	}

	// Adding a second privileged pod triggers errSecurityFailed again.
	mf2 := filepath.Join(dir, "pod2.yaml")
	if err := os.WriteFile(mf2, []byte(strings.ReplaceAll(testManifestPod, "name: web", "name: api")), 0o600); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	err = runSecurity(t.Context(), nil, &buf, options{configFile: cfgFile}, securityFlags{
		files: []string{mf, mf2}, format: "table", failOn: "critical", baseline: baselineFile,
	})
	if !errors.Is(err, errSecurityFailed) {
		t.Fatalf("expected errSecurityFailed on new regression, got %v", err)
	}

	// --exclude-namespace skips prod completely.
	buf.Reset()
	err = runSecurity(t.Context(), nil, &buf, options{configFile: cfgFile}, securityFlags{
		files: []string{mf}, format: "table", failOn: "low", excludeNamespaces: []string{"prod"},
	})
	if err != nil {
		t.Fatalf("expected excluded namespace to pass, got %v", err)
	}

	// Invalid flags return explicit errors.
	if err := runSecurity(t.Context(), nil, &buf, options{}, securityFlags{format: "xml", failOn: "never"}); err == nil {
		t.Fatal("expected invalid --format error")
	}
	if err := runSecurity(t.Context(), nil, &buf, options{}, securityFlags{format: "table", failOn: "urgent"}); err == nil {
		t.Fatal("expected invalid --fail-on error")
	}
}

func TestSecurityCmdLiveEngine(t *testing.T) {
	eng := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	var buf bytes.Buffer
	err := runSecurityWithEngine(t.Context(), &buf, eng, engine.AllNamespaces, securityFlags{
		format: "json", failOn: "never", timeout: 2 * time.Second,
	}, "json", security.SeverityInfo, false)
	if err != nil {
		t.Fatalf("live engine run failed: %v", err)
	}
	var doc struct {
		Scope string `json:"scope"`
	}
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if doc.Scope != "the cluster" {
		t.Fatalf("scope = %q, want %q", doc.Scope, "the cluster")
	}
}
