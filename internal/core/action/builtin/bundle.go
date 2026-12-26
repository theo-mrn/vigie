package builtin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/bundle"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

type incidentBundleAction struct {
	env    *env
	export BundleExporter
}

func (a *incidentBundleAction) Descriptor() action.Descriptor {
	return descriptor(action.Descriptor{
		ID:     IDIncidentBundle,
		Title:  "Export incident bundle",
		Key:    "E",
		Writes: false,
		Audit:  false,
		Params: []action.Param{
			{
				Name:    "destination",
				Prompt:  "Export destination",
				Default: "clipboard",
				Choices: []string{"clipboard", "file-markdown", "file-targz"},
			},
			{
				Name:     "path",
				Prompt:   "Output file path (blank = default)",
				Optional: true,
			},
		},
	})
}

func (a *incidentBundleAction) Applies(k resource.Kind) bool {
	return isAPIKind(k)
}

func (a *incidentBundleAction) Preview(_ context.Context, t action.Target) (action.Preview, error) {
	if len(t.Refs) == 0 {
		return action.Preview{}, errNoTarget(IDIncidentBundle)
	}
	return action.Preview{
		Summary: fmt.Sprintf("Export secret-free incident bundle for %s %s (%s).\nIncludes sanitized YAML, active problems, security findings, events and bounded container logs.",
			kindLabel(t.Kind), refLabel(t.Refs[0]), t.Params["destination"]),
	}, nil
}

func (a *incidentBundleAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	if len(t.Refs) == 0 {
		return action.Result{}, errNoTarget(IDIncidentBundle)
	}
	res, err := a.export(ctx, t.Context, t.Refs[0])
	if err != nil {
		return action.Result{}, err
	}
	dest := t.Params["destination"]
	if dest == "" || dest == "clipboard" {
		return action.Result{
			Copy:    res.Markdown,
			Output:  res.Markdown,
			Message: fmt.Sprintf("Incident bundle ready for %s (copied to clipboard)", refLabel(t.Refs[0])),
		}, nil
	}
	rawPath := strings.TrimSpace(t.Params["path"])
	if rawPath == "" {
		ext := ".md"
		if dest == "file-targz" {
			ext = ".tar.gz"
		}
		home, _ := os.UserHomeDir()
		ts := a.env.Now().UTC().Format("20060102-150405")
		name := fmt.Sprintf("vigie-incident-%s-%s%s", safeFileName(t.Refs[0].Name), ts, ext)
		if home != "" {
			rawPath = filepath.Join(home, name)
		} else {
			rawPath = name
		}
	} else {
		rawPath = expandHome(rawPath)
	}
	if err := bundle.WriteFile(rawPath, res.Markdown, res.Input); err != nil {
		return action.Result{}, err
	}
	return action.Result{Message: "Saved incident bundle to " + rawPath}, nil
}
