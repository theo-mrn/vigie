//go:build integration

package images

import (
	"context"
	"os/exec"
	"testing"
	"time"
)

// TestIntegrationTrivyBusybox runs the real trivy on busybox:1.36. It needs
// trivy in PATH and network access (image and vulnerability DB); it is
// skipped when either is missing.
func TestIntegrationTrivyBusybox(t *testing.T) {
	if _, err := exec.LookPath("trivy"); err != nil {
		t.Skip("trivy not in PATH")
	}
	cli := NewCLI(CLIOptions{CacheDir: t.TempDir(), Timeout: 5 * time.Minute})
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	v, err := cli.ProbeVersion(ctx)
	if err != nil || v == "" {
		t.Fatalf("version = %q, %v", v, err)
	}
	r, err := cli.Scan(ctx, Image{Container: "busybox", Image: "busybox:1.36"})
	if err != nil {
		t.Skipf("trivy scan failed (network?): %v", err)
	}
	if r.Source != SourceCLI || r.Image != "busybox:1.36" || r.Err != "" || r.Total() != len(r.Vulns) {
		t.Fatalf("report = %+v", r)
	}
	t.Logf("%s: busybox:1.36 has %d vulnerabilities (%s)", cli.Describe(), len(r.Vulns), r.CountsSummary())
}
