package scaffold

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/theo-mrn/vigie/internal/core/plugin/store"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs("../../../..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err != nil {
		t.Fatalf("repository root not found: %v", err)
	}
	return dir
}

func TestGoVersionMatchesModule(t *testing.T) {
	f, err := os.Open(filepath.Join(repoRoot(t), "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "go "); ok {
			if v != GoVersion {
				t.Fatalf("scaffold.GoVersion = %s, go.mod says %s", GoVersion, v)
			}
			return
		}
	}
	t.Fatal("no go directive")
}

func TestSDKVersionMatchesModule(t *testing.T) {
	for file, want := range map[string]string{
		"go.mod":  "\t" + SDKModule + " " + SDKVersion + "\n",
		"go.work": "replace " + SDKModule + " " + SDKVersion + " => ./pkg/sdk\n",
	} {
		data, err := os.ReadFile(filepath.Join(repoRoot(t), file))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), want) {
			t.Errorf("%s does not have %q: scaffold.SDKVersion, go.mod and go.work must name the same SDK version", file, want)
		}
	}
}

func TestGenerateFilesAndValidation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "my-plugin")
	files, err := Generate(Options{Name: "my-plugin", Dir: dir, Module: "github.com/acme/vigie-my-plugin", SDKVersion: "0.6.0"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{".github/workflows/release.yml", ".gitignore", ".goreleaser.yml", "Makefile", "README.md",
		"go.mod", "main.go", "plugin.go", "plugin_test.go", "vigie-plugin.yaml"}
	if !slices.Equal(files, want) {
		t.Fatalf("files = %v", files)
	}
	m, err := manifest.Load(filepath.Join(dir, "vigie-plugin.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "my-plugin" || m.Homepage != "https://github.com/acme/vigie-my-plugin" {
		t.Fatalf("manifest = %+v", m)
	}
	if ws := m.Warnings(); len(ws) > 0 {
		t.Fatalf("warnings: %v", ws)
	}
	gomod, _ := os.ReadFile(filepath.Join(dir, "go.mod"))
	if !strings.Contains(string(gomod), "require github.com/theo-mrn/vigie/pkg/sdk v0.6.0") {
		t.Errorf("go.mod:\n%s", gomod)
	}
	for _, f := range []string{".goreleaser.yml", ".github/workflows/release.yml"} {
		data, _ := os.ReadFile(filepath.Join(dir, f))
		var v map[string]any
		if err := yaml.Unmarshal(data, &v); err != nil {
			t.Errorf("%s is not valid YAML: %v", f, err)
		}
		if strings.Contains(string(data), "[[") {
			t.Errorf("%s: unexpanded template", f)
		}
	}
	wf, _ := os.ReadFile(filepath.Join(dir, ".github/workflows/release.yml"))
	for _, s := range []string{"id-token: write", "${{ secrets.GITHUB_TOKEN }}", "tags: [\"v*\"]"} {
		if !strings.Contains(string(wf), s) {
			t.Errorf("release.yml lacks %q", s)
		}
	}
	gr, _ := os.ReadFile(filepath.Join(dir, ".goreleaser.yml"))
	for _, s := range []string{"binary: bin/my-plugin", `name_template: "{{ .ProjectName }}_{{ .Version }}_{{ .Os }}_{{ .Arch }}"`,
		"checksums.txt", `signature: "${artifact}.sigstore.json"`, "sign-blob"} {
		if !strings.Contains(string(gr), s) {
			t.Errorf(".goreleaser.yml lacks %q", s)
		}
	}

	if _, err := Generate(Options{Name: "my-plugin", Dir: dir}); err == nil {
		t.Error("overwrote a non-empty directory")
	}
	for _, bad := range []Options{{Name: "Bad_Name"}, {Name: "ok", Module: "bad module"}, {Name: "ok", Runtime: "command"}} {
		bad.Dir = t.TempDir()
		if _, err := Generate(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

// TestGeneratedProjectBuildsAndPasses generates a project pointing at this
// checkout, then runs go vet, test and build in it, and installs
// the result in a store in development mode.
func TestGeneratedProjectBuildsAndPasses(t *testing.T) {
	for _, rt := range []string{manifest.RuntimeRPC, manifest.RuntimeWASM} {
		t.Run(rt, func(t *testing.T) { testGeneratedProject(t, rt) })
	}
}

func testGeneratedProject(t *testing.T, rt string) {
	if testing.Short() {
		t.Skip("builds a Go project")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not in PATH")
	}
	dir := filepath.Join(t.TempDir(), "hello-vigie")
	if _, err := Generate(Options{Name: "hello-vigie", Dir: dir, Module: "example.com/hello-vigie", SDKVersion: "v0.0.0", Replace: repoRoot(t), Runtime: rt}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, goBin, args...)
		cmd.Dir = dir
		// Offline: everything comes from the module cache this checkout uses.
		cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod", "GOPROXY=off", "GOWORK=off", "GOTOOLCHAIN=local", "CGO_ENABLED=0")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	// Warm the module cache with the whole module graph of the SDK
	// (go.mod files of unpruned dependencies such as gopkg.in/yaml.v3 →
	// gopkg.in/check.v1), so the offline steps below can load it. Uses the
	// default GOPROXY; a no-op when the cache is already complete.
	warm := exec.CommandContext(ctx, goBin, "mod", "download", "-json", "all")
	warm.Dir = filepath.Join(repoRoot(t), "pkg", "sdk")
	warm.Env = append(os.Environ(), "GOWORK=off")
	if out, err := warm.CombinedOutput(); err != nil {
		t.Fatalf("cannot warm module cache: %v\n%s", err, out)
	}
	// The checkout's go.sum covers the SDK's dependencies: no network, no
	// checksum database lookups.
	sums, err := os.ReadFile(filepath.Join(repoRoot(t), "pkg", "sdk", "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.sum"), sums, 0o600); err != nil {
		t.Fatal(err)
	}
	run("vet", "./...")
	run("test", "./...")
	bin := filepath.Join("bin", "hello-vigie")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if rt == manifest.RuntimeWASM {
		t.Setenv("GOOS", "wasip1")
		t.Setenv("GOARCH", "wasm")
		bin = filepath.Join("bin", "hello-vigie.wasm")
	}
	run("build", "-trimpath", "-o", bin, ".")

	base := t.TempDir()
	s, err := store.Open(store.Options{DataDir: filepath.Join(base, "data"), LockPath: filepath.Join(base, "plugins.lock"), VigieVersion: strings.TrimPrefix(SDKVersion, "v")})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := s.Install(ctx, store.InstallOptions{Source: dir, Dev: true,
		Consent: func(*manifest.Manifest, store.Verification) (bool, error) { return true, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if inst.Status != store.StatusOK {
		t.Fatalf("status %d: %s", inst.Status, inst.Detail)
	}
}
