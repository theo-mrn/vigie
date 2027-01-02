package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/theo-mrn/vigie/internal/core/config"
)

// runCLI runs the root command with args and returns stdout and the error.
func runCLI(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	cmd := newRootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestConfigInitWritesExampleWithPrivateModes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "vigie", "config.yaml")
	out, err := runCLI(t, "", "config", "init", "--config", path)
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	if !strings.Contains(out, path) {
		t.Errorf("output %q does not name %s", out, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != config.Example() {
		t.Error("written file differs from config.Example()")
	}
	if runtime.GOOS != "windows" {
		assertMode(t, path, 0o600)
		assertMode(t, filepath.Dir(path), 0o700)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("written file does not load: %v", err)
	}
	if !reflect.DeepEqual(cfg, config.Default()) {
		t.Error("example config does not load to the defaults")
	}
}

func TestConfigInitRefusesOverwriteWithoutForce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("ui: {wide: true}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := runCLI(t, "", "config", "init", "--config", path)
	if !errors.Is(err, errConfigExists) {
		t.Fatalf("init over an existing file: err = %v, want errConfigExists", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "ui: {wide: true}\n" {
		t.Fatal("existing file was modified")
	}
	if _, err := runCLI(t, "", "config", "init", "--force", "--config", path); err != nil {
		t.Fatalf("init --force: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != config.Example() {
		t.Fatal("--force did not replace the file")
	}
	if runtime.GOOS != "windows" {
		assertMode(t, path, 0o600)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Errorf("temp files left behind: %v", entries)
	}
}

func TestConfigPathResolution(t *testing.T) {
	out, err := runCLI(t, "", "config", "path", "--config", "/explicit/vigie.yaml")
	if err != nil || strings.TrimSpace(out) != "/explicit/vigie.yaml" {
		t.Fatalf("--config: out=%q err=%v", out, err)
	}
	xdgHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdgHome)
	out, err = runCLI(t, "", "config", "path")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out); got != configPath("") {
		t.Errorf("config path = %q, want the TUI's resolution %q", got, configPath(""))
	}
}

func TestConfigValidate(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.yaml")
	if err := os.WriteFile(good, []byte(config.Example()), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "", "config", "validate", good)
	if err != nil || !strings.Contains(out, "OK") {
		t.Fatalf("valid file: out=%q err=%v", out, err)
	}

	bad := filepath.Join(dir, "bad.yaml")
	content := "ui:\n  theme: dark\n  refreshMs: 1\nlogs:\n  bufferLines: -3\n"
	if err := os.WriteFile(bad, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err = runCLI(t, "", "config", "validate", bad)
	if err == nil {
		t.Fatal("invalid file: want an error (non-zero exit)")
	}
	for _, want := range []string{"line 3", "ui.refreshMs", "line 5", "logs.bufferLines", "2 problem(s)"} {
		if !strings.Contains(out+err.Error(), want) {
			t.Errorf("output does not contain %q:\n%s", want, out)
		}
	}

	typo := filepath.Join(dir, "typo.yaml")
	if err := os.WriteFile(typo, []byte("ui:\n  theme: dark\n  colour: red\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err = runCLI(t, "", "config", "validate", typo)
	if err == nil || !strings.Contains(out, "line 3") || !strings.Contains(out, "ui.colour: unknown key") {
		t.Errorf("unknown key: out=%q err=%v", out, err)
	}

	// Defaults to the resolved config path; stdin with "-".
	if _, err := runCLI(t, "", "config", "validate", "--config", bad); err == nil {
		t.Error("validate --config bad.yaml: want an error")
	}
	out, err = runCLI(t, "ui: {theme: neon}\n", "config", "validate", "-")
	if err == nil || !strings.Contains(out, "<stdin>") || !strings.Contains(out, "ui.theme") {
		t.Errorf("stdin: out=%q err=%v", out, err)
	}
	if _, err := runCLI(t, "", "config", "validate", filepath.Join(dir, "missing.yaml")); err == nil {
		t.Error("missing file: want an error")
	}
}

func TestTeamExample(t *testing.T) {
	example := filepath.Join("..", "..", "examples", "team", "config.yaml")
	if out, err := runCLI(t, "", "config", "validate", example); err != nil || !strings.Contains(out, "OK") {
		t.Fatalf("the team example must be valid: out=%q err=%v", out, err)
	}
	dir := t.TempDir()
	data, err := os.ReadFile(example)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "rules"), 0o700); err != nil {
		t.Fatal(err)
	}
	broken := "rules:\n  - id: TEAM-001\n    title: x\n    severity: low\n    kinds: [pods]\n    expression: \"has(object.metadata\"\n"
	if err := os.WriteFile(filepath.Join(dir, "rules", "team.yaml"), []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLI(t, "", "config", "validate", filepath.Join(dir, "config.yaml")); err == nil || !strings.Contains(err.Error(), "security.ruleFiles") {
		t.Errorf("a broken rule file must be reported: %v", err)
	}
}

func TestConfigViewRoundTrips(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := `ui: {wide: true, refreshMs: 250}
contexts:
  "kind-*": {labels: {env: dev}}
  prod-eu: {protected: true}
cache: {idleTTL: 90s}
security: {disabledRules: [VIG-POD-009]}
plugins:
  commands:
    - id: stern
      appliesTo: [pods]
      command: stern
      args: ["-n", "{{.Namespace}}", "{{.Name}}"]
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "", "config", "view", "--config", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"idleTTL: 1m30s", "sessionIdleTTL: 30m0s", "refreshMs: 250", "VIG-POD-009", "protected: true"} {
		if !strings.Contains(out, want) {
			t.Errorf("view output lacks %q:\n%s", want, out)
		}
	}
	got, err := config.Parse([]byte(out), path)
	if err != nil {
		t.Fatalf("view output is not a valid config: %v\n%s", err, out)
	}
	want, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	// nil and empty collections both render as [] / {}: compare renderings.
	gotYAML, _ := marshalConfig(got)
	wantYAML, _ := marshalConfig(want)
	if string(gotYAML) != string(wantYAML) {
		t.Errorf("view does not round-trip:\n got %s\nwant %s", gotYAML, wantYAML)
	}

	// A missing file shows the defaults.
	out, err = runCLI(t, "", "config", "view", "--config", filepath.Join(t.TempDir(), "none.yaml"))
	if err != nil || !strings.Contains(out, "built-in defaults") || !strings.Contains(out, "theme: dark") {
		t.Errorf("missing file: out=%q err=%v", out, err)
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != want {
		t.Errorf("%s: mode %o, want %o", path, got, want)
	}
}
