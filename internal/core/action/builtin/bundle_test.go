package builtin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/internal/core/bundle"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestIncidentBundleAction(t *testing.T) {
	f := newFixture(t, nil, func(d *Deps) {
		d.Bundle = func(_ context.Context, _ string, r resource.Ref) (bundle.Result, error) {
			in := bundle.Input{
				Context:     "test",
				GeneratedAt: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC),
				Ref:         r,
				YAML:        "kind: Pod\n",
			}
			return bundle.Result{Input: in, Markdown: bundle.RenderMarkdown(in)}, nil
		}
	})
	pods := f.kind(resource.Pods)

	// Clipboard destination.
	res, err := f.run(IDIncidentBundle, target(pods, map[string]string{"destination": "clipboard"}, ref("payments", "api-1")))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Copy, "Incident Bundle: payments/api-1") || !strings.Contains(res.Output, "Secret-free export") {
		t.Fatalf("unexpected clipboard result: %+v", res)
	}

	// Markdown file destination.
	mdPath := filepath.Join(t.TempDir(), "inc.md")
	res, err = f.run(IDIncidentBundle, target(pods, map[string]string{"destination": "file-markdown", "path": mdPath}, ref("payments", "api-1")))
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, res.Message, mdPath)
	if data, err := os.ReadFile(mdPath); err != nil || !strings.Contains(string(data), "api-1") {
		t.Fatalf("markdown file read failed: %v %q", err, string(data))
	}

	// Tar.gz file destination.
	tgzPath := filepath.Join(t.TempDir(), "inc.tar.gz")
	res, err = f.run(IDIncidentBundle, target(pods, map[string]string{"destination": "file-targz", "path": tgzPath}, ref("payments", "api-1")))
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, res.Message, tgzPath)
	if st, err := os.Stat(tgzPath); err != nil || st.Size() == 0 {
		t.Fatalf("tar.gz file invalid: %v", err)
	}
}
