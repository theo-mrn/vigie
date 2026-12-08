package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/pmezard/go-difflib/difflib"

	"github.com/theo-mrn/vigie/internal/core/plugin/install"
	"github.com/theo-mrn/vigie/internal/core/plugin/store"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
)

// Regenerate with: VIGIE_UPDATE_GOLDEN=1 go test ./cmd/vigie -run TestPlugin
func assertGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "plugin", name+".golden")
	if os.Getenv("VIGIE_UPDATE_GOLDEN") != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (regenerate with VIGIE_UPDATE_GOLDEN=1)", err)
	}
	if string(want) != got {
		diff, _ := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{A: difflib.SplitLines(string(want)), B: difflib.SplitLines(got), FromFile: "want", ToFile: "got", Context: 3})
		t.Errorf("%s differs:\n%s", path, diff)
	}
}

const pluginSigner = "https://github.com/acme/vigie-demo/.github/workflows/release.yml@refs/tags/v1.0.0"

// cliFetcher fetches local directories for real and fakes remote sources
// by staging a fixture with a given verification result.
type cliFetcher struct {
	dir string
	v   install.Verification
}

func (f *cliFetcher) Fetch(ctx context.Context, req install.Request) (*install.Package, error) {
	if req.Source.Kind == install.KindDir {
		return install.NewFetcher(install.Options{}).Fetch(ctx, req)
	}
	if f.v.Err != nil {
		return &install.Package{Verification: f.v}, nil
	}
	dst := filepath.Join(req.StagingDir, "pkg")
	if err := install.CopyDir(f.dir, dst, install.Limits{}); err != nil {
		return nil, err
	}
	m, err := manifest.Load(filepath.Join(dst, manifest.FileName))
	if err != nil {
		return nil, err
	}
	src := req.Source
	if src.Kind == install.KindGitHub && src.Tag == "" {
		src.Tag = "v" + m.Version
	}
	return &install.Package{Dir: dst, ManifestPath: filepath.Join(dst, manifest.FileName), Manifest: m, Verification: f.v, Source: src}, nil
}

type pluginCLI struct {
	t      *testing.T
	base   string
	config string
	fetch  *cliFetcher
}

func newPluginCLI(t *testing.T) *pluginCLI {
	t.Helper()
	base := t.TempDir()
	c := &pluginCLI{t: t, base: base, config: filepath.Join(base, "config", "vigie", "config.yaml"), fetch: &cliFetcher{}}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	orig := newPluginStore
	t.Cleanup(func() { newPluginStore = orig })
	newPluginStore = func(o store.Options) (store.Store, error) {
		o.Now = func() time.Time { return time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC) }
		o.VigieVersion = "1.0.0"
		o.GOOS, o.GOARCH = "linux", "amd64"
		o.Fetcher = c.fetch
		return store.Open(o)
	}
	return c
}

// run runs `vigie --config <tmp> plugin args…` and normalizes temp paths.
func (c *pluginCLI) run(stdin string, args ...string) (string, error) {
	c.t.Helper()
	out, err := runCLI(c.t, stdin, append([]string{"--config", c.config, "plugin"}, args...)...)
	out = strings.ReplaceAll(out, c.base, "$TMP")
	// Goldens use forward slashes; Windows prints $TMP\a\b.
	out = tmpPath.ReplaceAllStringFunc(out, filepath.ToSlash)
	return out, err
}

var tmpPath = regexp.MustCompile(`\$TMP[^\s]*`)

// fixture writes a plugin directory.
func (c *pluginCLI) fixture(name, version string, perms ...string) string {
	c.t.Helper()
	dir := filepath.Join(c.base, "src", name+"-"+version)
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		c.t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("apiVersion: vigie.dev/v1\nname: " + name + "\nversion: " + version + "\n")
	b.WriteString("description: Demo plugin for the tests.\nauthor: Jane Doe <jane@example.com>\nhomepage: https://github.com/acme/vigie-demo\nlicense: Apache-2.0\n")
	b.WriteString("vigie: \">=0.6.0\"\nprotocol: 1\nruntime:\n  type: rpc\n  entrypoint: ./bin/" + name + "\n")
	if len(perms) > 0 {
		b.WriteString("permissions:\n")
		for _, p := range perms {
			b.WriteString("  - " + p + "\n")
		}
	}
	b.WriteString("contributes:\n  columns:\n    - {id: " + name + ".phase, kind: pods, title: PHASE}\n")
	b.WriteString("  actions:\n    - {id: " + name + ".restart, title: Restart, kinds: [deployments.apps], writes: true}\n")
	b.WriteString("  commands:\n    - {id: " + name + ".hello, title: Hello}\n")
	if err := os.WriteFile(filepath.Join(dir, manifest.FileName), []byte(b.String()), 0o644); err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", name), []byte("#!/bin/sh\n# "+version+"\n"), 0o755); err != nil {
		c.t.Fatal(err)
	}
	return dir
}

func (c *pluginCLI) signed(dir string) {
	c.fetch.dir = dir
	c.fetch.v = install.Verification{Signed: true, Identity: pluginSigner, Issuer: install.GitHubActionsIssuer}
}

var demoPerms = []string{"k8s:read:pods", "k8s:write:deployments.apps", "ui:notify", "kubeconfig", "network:https://grafana.example.com/d/"}

func TestPluginInstallSignedConsent(t *testing.T) {
	c := newPluginCLI(t)
	c.signed(c.fixture("demo", "1.0.0", demoPerms...))
	out, err := c.run("y\n", "install", "github.com/acme/vigie-demo@v1.0.0")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	assertGolden(t, "install_signed", out)

	// Declined: nothing installed.
	c2 := newPluginCLI(t)
	c2.signed(c2.fixture("demo", "1.0.0", demoPerms...))
	if _, err := c2.run("n\n", "install", "github.com/acme/vigie-demo@v1.0.0"); !errors.Is(err, store.ErrConsentDenied) {
		t.Fatalf("err = %v", err)
	}
	if out, _ := c2.run("", "list"); !strings.Contains(out, "No plugins installed") {
		t.Fatalf("list after refusal:\n%s", out)
	}
}

func TestPluginInstallUnsignedNeedsTypedName(t *testing.T) {
	c := newPluginCLI(t)
	dir := c.fixture("demo", "1.0.0", "ui:notify")
	if _, err := c.run("y\n", "install", dir); !errors.Is(err, store.ErrConsentDenied) {
		t.Fatalf("a plain 'y' installed an unsigned plugin: %v", err)
	}
	out, err := c.run("demo\n", "install", dir)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	assertGolden(t, "install_unsigned", out)
}

func TestPluginInstallYesPolicy(t *testing.T) {
	c := newPluginCLI(t)
	dir := c.fixture("demo", "1.0.0", "ui:notify", "k8s:read:pods")
	if _, err := c.run("", "install", dir, "--yes", "--allow", "ui:notify,k8s:read:pods"); err == nil || !strings.Contains(err.Error(), "unsigned") {
		t.Fatalf("unsigned --yes: %v", err)
	}
	if _, err := c.run("", "install", dir, "--dev", "--yes"); err == nil {
		t.Fatal("--dev --yes accepted")
	}
	c.signed(dir)
	if _, err := c.run("", "install", "github.com/acme/vigie-demo@v1.0.0", "--yes", "--allow", "ui:notify"); err == nil ||
		!strings.Contains(err.Error(), "not covered by --allow: k8s:read:pods") {
		t.Fatalf("partial --allow: %v", err)
	}
	out, err := c.run("", "install", "github.com/acme/vigie-demo@v1.0.0", "--yes", "--allow", "ui:notify", "--allow", "k8s:read:pods")
	if err != nil || !strings.Contains(out, "Approved non-interactively") {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestPluginInstallYesAcceptsPermissionsPinnedInLock(t *testing.T) {
	c := newPluginCLI(t)
	c.signed(c.fixture("demo", "1.0.0", "ui:notify", "k8s:read:pods"))
	if _, err := c.run("y\n", "install", "github.com/acme/vigie-demo@v1.0.0"); err != nil {
		t.Fatal(err)
	}
	// A teammate with the committed lock but no files: --yes needs no --allow.
	lockData, err := os.ReadFile(filepath.Join(c.base, "config", "vigie", "plugins.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(c.base, "data")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.base, "config", "vigie", "plugins.lock"), lockData, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := c.run("", "install", "github.com/acme/vigie-demo@v1.0.0", "--yes"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestPluginInstallRequireSignedFromConfig(t *testing.T) {
	c := newPluginCLI(t)
	if err := os.MkdirAll(filepath.Dir(c.config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.config, []byte("plugins:\n  requireSigned: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := c.fixture("demo", "1.0.0")
	if _, err := c.run("demo\n", "install", dir); !errors.Is(err, store.ErrUnsigned) {
		t.Fatalf("err = %v", err)
	}
	c.fetch.dir, c.fetch.v = dir, install.Verification{Err: errors.New("certificate identity mismatch")}
	if _, err := c.run("y\n", "install", "github.com/acme/vigie-demo@v1.0.0"); !errors.Is(err, store.ErrSignature) {
		t.Fatalf("err = %v", err)
	}
}

// installed sets up: demo (signed, enabled), dev (linked), off (disabled),
// tampered (hash mismatch).
func (c *pluginCLI) installed() {
	c.t.Helper()
	c.signed(c.fixture("demo", "1.0.0", demoPerms...))
	mustRun(c, "y\n", "install", "github.com/acme/vigie-demo@v1.0.0")
	mustRun(c, "devp\n", "install", c.fixture("devp", "0.1.0", "ui:notify"), "--dev")
	c.signed(c.fixture("off", "2.0.0"))
	mustRun(c, "y\n", "install", "github.com/acme/off@v2.0.0")
	mustRun(c, "", "disable", "off")
	c.signed(c.fixture("tampered", "1.1.0", "ui:notify"))
	mustRun(c, "y\n", "install", "github.com/acme/tampered@v1.1.0")
	bin := filepath.Join(c.base, "data", "vigie", "plugins", "tampered", "1.1.0", "bin", "tampered")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n# evil\n"), 0o700); err != nil {
		c.t.Fatal(err)
	}
}

func mustRun(c *pluginCLI, stdin string, args ...string) string {
	c.t.Helper()
	out, err := c.run(stdin, args...)
	if err != nil {
		c.t.Fatalf("vigie plugin %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func TestPluginListAndInfo(t *testing.T) {
	c := newPluginCLI(t)
	c.installed()
	assertGolden(t, "list", mustRun(c, "", "list"))
	assertGolden(t, "info", mustRun(c, "", "info", "demo"))
	if _, err := c.run("", "info", "nope"); !errors.Is(err, store.ErrNotInstalled) {
		t.Fatalf("err = %v", err)
	}
}

func TestPluginUpdateShowsOnlyNewPermissions(t *testing.T) {
	c := newPluginCLI(t)
	c.signed(c.fixture("demo", "1.0.0", "ui:notify"))
	mustRun(c, "y\n", "install", "github.com/acme/vigie-demo@v1.0.0")
	c.signed(c.fixture("demo", "1.1.0", "ui:notify", "k8s:secrets", "k8s:read:secrets"))
	out, err := c.run("n\n", "update", "demo")
	if !errors.Is(err, store.ErrConsentDenied) {
		t.Fatalf("err = %v\n%s", err, out)
	}
	assertGolden(t, "update_new_permissions", out)
	out = mustRun(c, "y\n", "update", "demo")
	if !strings.Contains(out, "Updated demo: 1.0.0 → 1.1.0") {
		t.Fatalf("output:\n%s", out)
	}
	if out = mustRun(c, "", "update", "--all"); !strings.Contains(out, "demo is up to date (1.1.0)") {
		t.Fatalf("output:\n%s", out)
	}
	if _, err := c.run("", "update"); err == nil {
		t.Fatal("update without name nor --all")
	}
}

func TestPluginGrantAfterHashMismatch(t *testing.T) {
	c := newPluginCLI(t)
	c.installed()
	if _, err := c.run("y\n", "grant", "tampered"); err == nil {
		t.Fatal("hash mismatch granted with a plain 'y'")
	}
	out := mustRun(c, "tampered\n", "grant", "tampered")
	assertGolden(t, "grant_hash_mismatch", out)
	if out := mustRun(c, "", "info", "tampered"); !strings.Contains(out, "Status:           OK — enabled") || !strings.Contains(out, "UNSIGNED") {
		t.Fatalf("info after grant:\n%s", out)
	}
}

func TestPluginEnableDisableRemove(t *testing.T) {
	c := newPluginCLI(t)
	c.installed()
	if out := mustRun(c, "", "enable", "tampered"); !strings.Contains(out, "is not loaded until this is fixed") {
		t.Fatalf("output:\n%s", out)
	}
	mustRun(c, "", "disable", "demo")
	if out := mustRun(c, "", "info", "demo"); !strings.Contains(out, "OK — disabled") {
		t.Fatalf("info:\n%s", out)
	}
	if _, err := c.run("n\n", "remove", "demo"); err == nil {
		t.Fatal("removed without confirmation")
	}
	out := mustRun(c, "y\n", "remove", "devp")
	if !strings.Contains(out, "your directory is kept") || !strings.Contains(out, "Removed devp.") {
		t.Fatalf("output:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(c.base, "src", "devp-0.1.0", manifest.FileName)); err != nil {
		t.Fatal("dev directory deleted")
	}
	mustRun(c, "", "remove", "demo", "--yes")
	if out := mustRun(c, "", "list"); strings.Contains(out, "demo") {
		t.Fatalf("list:\n%s", out)
	}
}

func TestPluginNew(t *testing.T) {
	c := newPluginCLI(t)
	dir := filepath.Join(c.base, "proj")
	out := mustRun(c, "", "new", "hello", "--dir", dir, "--module", "github.com/acme/vigie-hello")
	assertGolden(t, "new", out)
	if _, err := manifest.Load(filepath.Join(dir, manifest.FileName)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.run("", "new", "hello", "--dir", dir); err == nil {
		t.Fatal("overwrote a project")
	}
}
