// Package scaffold generates the skeleton of a Vigie plugin project
// (`vigie plugin new`, ARCHITECTURE.md §9.7): manifest, main.go and a
// handler file using pkg/sdk, tests using pkg/sdk/sdktest, a Makefile, and
// a GoReleaser configuration with a GitHub Actions workflow producing the
// signed release layout `vigie plugin install` expects.
package scaffold

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/template"

	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
)

//go:embed all:templates
var templates embed.FS

// GoVersion is the go directive of generated modules: the one of the
// Vigie module, which the SDK requires.
const GoVersion = "1.26.12"

// SDKModule is the Go module of the SDK, and SDKVersion the version this
// Vigie is built with (the requirement of its own go.mod).
const (
	SDKModule  = "github.com/theo-mrn/vigie/pkg/sdk"
	SDKVersion = "v0.5.0"
)

// Options configures Generate.
type Options struct {
	// Name is the plugin name (manifest grammar: [a-z0-9-]).
	Name string
	// Dir is the output directory; it must not exist or be empty.
	Dir string
	// Module is the Go module path (default github.com/your-org/vigie-<name>).
	Module string
	// SDKVersion is the required version of SDKModule ("v0.5.0"); empty
	// leaves the requirement to `go get`.
	SDKVersion string
	// Replace is a local Vigie checkout to take the SDK from (SDK
	// development and tests).
	Replace string
	// Runtime is manifest.RuntimeRPC (default) or manifest.RuntimeWASM.
	Runtime string
}

var (
	nameRE   = regexp.MustCompile(manifest.NamePattern)
	moduleRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._~-]*(/[A-Za-z0-9._~-]+)*$`)
)

// outputName maps a template path to the generated file path.
func outputName(p string) string {
	p = strings.TrimSuffix(p, ".tmpl")
	if p == "gitignore" {
		return ".gitignore"
	}
	return p
}

type data struct {
	Name, Module, Homepage, GoVersion, SDKVersion, Replace string
	WASM                                                   bool
}

// Generate writes the project and returns the generated paths, relative
// to Dir, sorted.
func Generate(o Options) ([]string, error) {
	if !nameRE.MatchString(o.Name) {
		return nil, fmt.Errorf("invalid plugin name %q: lower-case letters, digits and dashes (max 64)", o.Name)
	}
	if o.Dir == "" {
		o.Dir = o.Name
	}
	if o.Module == "" {
		o.Module = "github.com/your-org/vigie-" + o.Name
	}
	if !moduleRE.MatchString(o.Module) {
		return nil, fmt.Errorf("invalid Go module path %q", o.Module)
	}
	if o.SDKVersion != "" && !strings.HasPrefix(o.SDKVersion, "v") {
		o.SDKVersion = "v" + o.SDKVersion
	}
	switch o.Runtime {
	case "", manifest.RuntimeRPC, manifest.RuntimeWASM:
	default:
		return nil, fmt.Errorf("invalid runtime %q: rpc or wasm", o.Runtime)
	}
	if entries, err := os.ReadDir(o.Dir); err == nil && len(entries) > 0 {
		return nil, fmt.Errorf("%s already exists and is not empty", o.Dir)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	d := data{Name: o.Name, Module: o.Module, GoVersion: GoVersion, SDKVersion: o.SDKVersion, Replace: o.Replace, WASM: o.Runtime == manifest.RuntimeWASM}
	if strings.HasPrefix(o.Module, "github.com/") && strings.Count(o.Module, "/") >= 2 {
		d.Homepage = "https://" + o.Module
	}

	var files []string
	err := fs.WalkDir(templates, "templates", func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		raw, err := templates.ReadFile(p)
		if err != nil {
			return err
		}
		tpl, err := template.New(p).Delims("[[", "]]").Option("missingkey=error").Parse(string(raw))
		if err != nil {
			return fmt.Errorf("template %s: %w", p, err)
		}
		var buf bytes.Buffer
		if err := tpl.Execute(&buf, d); err != nil {
			return fmt.Errorf("template %s: %w", p, err)
		}
		rel := outputName(strings.TrimPrefix(p, "templates/"))
		out := filepath.Join(o.Dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil { //nolint:gosec // project directories, not secrets
			return err
		}
		if err := os.WriteFile(out, buf.Bytes(), 0o644); err != nil { //nolint:gosec // project sources, not secrets
			return err
		}
		files = append(files, path.Clean(rel))
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(files)
	return files, nil
}
