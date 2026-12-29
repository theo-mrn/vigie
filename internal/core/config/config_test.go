package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDefaultIsValid(t *testing.T) {
	if errs := validate(Default(), "", map[string]position{}); len(errs) > 0 {
		t.Fatalf("Default() is invalid: %v", errs)
	}
}

func TestExampleLoadsAsDefaults(t *testing.T) {
	p := writeFile(t, t.TempDir(), "config.yaml", Example())
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load(Example()): %v", err)
	}
	if !reflect.DeepEqual(cfg, Default()) {
		t.Fatalf("Example() does not match Default():\n got %+v\nwant %+v", cfg, Default())
	}
}

func TestLoadMissingFileGivesDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "nope", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg, Default()) {
		t.Fatalf("got %+v", cfg)
	}
}

func TestLoadEmptyAndNullFiles(t *testing.T) {
	for _, content := range []string{"", "# only a comment\n", "---\n", "null\n", "~\n"} {
		cfg, err := Parse([]byte(content), "c.yaml")
		if err != nil {
			t.Fatalf("%q: %v", content, err)
		}
		if !reflect.DeepEqual(cfg, Default()) {
			t.Fatalf("%q: got %+v", content, cfg)
		}
	}
}

const fullConfig = `
ui:
  theme: high-contrast
  icons: ascii
  refreshMs: 250
  wide: true
contexts:
  prod-eu:
    protected: true
    readonly: false
    labels: { env: prod }
  "kind-*":
    labels: { env: dev }
cache:
  idleTTL: 2m
  sessionIdleTTL: 1h
logs:
  bufferLines: 5000
debug:
  defaultImage: ghcr.io/myorg/netshoot:v1
  nodeImage: ghcr.io/myorg/node-debug:v1
  targetProfile: restricted
  nodeNamespace: ops-debug
security:
  allowedRegistries: [ "ghcr.io/myorg", "registry.internal" ]
  customRules:
    - id: TEAM-001
      title: Require owner label
      severity: high
      kinds: [deployments]
      expression: "has(object.metadata.labels) && has(object.metadata.labels.owner)"
      message: "Missing owner label"
  ruleFiles: [ "rules/*.yaml" ]
  trivy: { enabled: true, cacheTTL: 12h }
keys:
  delete: ["d", "ctrl+d"]
aliases:
  dp: deployments
plugins:
  requireSigned: true
  commands:
    - id: stern
      title: "Logs avec stern"
      appliesTo: [pods, deployments]
      key: "L"
      command: stern
      args: ["-n", "{{.Namespace}}", "{{.Name}}", "--context", "{{.Context}}"]
      mode: foreground
      confirm: false
    - id: my.tool-2
      appliesTo: ["*"]
      command: /usr/local/bin/tool
      destructive: true
      mode: output
  disabled: [argo]
`

func TestLoadFullConfig(t *testing.T) {
	p := writeFile(t, t.TempDir(), "config.yaml", fullConfig)
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	yes, no := true, false
	want := &Config{
		UI: UI{Theme: ThemeHighContrast, Icons: IconsASCII, RefreshMs: 250, Wide: true, MetricsInterval: 15 * time.Second},
		Contexts: map[string]ContextConfig{
			"prod-eu": {Protected: &yes, ReadOnly: &no, Labels: map[string]string{"env": "prod"}},
			"kind-*":  {Labels: map[string]string{"env": "dev"}},
		},
		Kubeconfig: Kubeconfig{Discover: true},
		Cache:      Cache{IdleTTL: 2 * time.Minute, SessionIdleTTL: time.Hour},
		Logs:       Logs{BufferLines: 5000},
		Debug: DebugConfig{
			DefaultImage:  "ghcr.io/myorg/netshoot:v1",
			NodeImage:     "ghcr.io/myorg/node-debug:v1",
			TargetProfile: "restricted",
			NodeNamespace: "ops-debug",
		},
		Security: Security{
			AllowedRegistries: []string{"ghcr.io/myorg", "registry.internal"},
			CustomRules: []CustomRule{{
				ID:         "TEAM-001",
				Title:      "Require owner label",
				Severity:   "high",
				Kinds:      []string{"deployments"},
				Expression: "has(object.metadata.labels) && has(object.metadata.labels.owner)",
				Message:    "Missing owner label",
			}},
			RuleFiles: []string{filepath.Join(filepath.Dir(p), "rules/*.yaml")},
			Trivy:     Trivy{Enabled: TrivyEnabled, CacheTTL: 12 * time.Hour},
		},
		Keys:    map[string][]string{"delete": {"d", "ctrl+d"}},
		Aliases: map[string]string{"dp": "deployments"},
		Plugins: Plugins{
			RequireSigned: true,
			Commands: []CommandPlugin{
				{
					ID: "stern", Title: "Logs avec stern", AppliesTo: []string{"pods", "deployments"}, Key: "L",
					Command: "stern", Args: []string{"-n", "{{.Namespace}}", "{{.Name}}", "--context", "{{.Context}}"},
					Mode: ModeForeground,
				},
				{ID: "my.tool-2", AppliesTo: []string{"*"}, Command: "/usr/local/bin/tool", Destructive: true, Mode: ModeOutput},
			},
			Disabled: []string{"argo"},
			Settings: map[string]map[string]any{},
		},
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("got  %+v\nwant %+v", cfg, want)
	}
	if !cfg.Plugins.Commands[1].Audited() || cfg.Plugins.Commands[0].Audited() {
		t.Fatal("Audited() mismatch")
	}
	if cfg.UI.Refresh() != 250*time.Millisecond {
		t.Fatal("Refresh()")
	}
}

func TestPartialConfigKeepsDefaults(t *testing.T) {
	cfg, err := Parse([]byte("ui:\n  wide: true\nlogs:\n  bufferLines: 42\n"), "c.yaml")
	if err != nil {
		t.Fatal(err)
	}
	want := Default()
	want.UI.Wide = true
	want.Logs.BufferLines = 42
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("got %+v", cfg)
	}
}

// problem is an expected config error: its key, line and a message fragment.
type problem struct {
	key  string
	line int
	msg  string
}

func checkProblems(t *testing.T, err error, want []problem) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected errors %v, got nil", want)
	}
	var list ErrorList
	if !errors.As(err, &list) {
		t.Fatalf("error is not an ErrorList: %T %v", err, err)
	}
	if len(list) != len(want) {
		t.Fatalf("got %d problems, want %d:\n%v", len(list), len(want), err)
	}
	for i, w := range want {
		g := list[i]
		if g.Key != w.key || g.Line != w.line || !strings.Contains(g.Msg, w.msg) {
			t.Errorf("problem %d = {key %q line %d msg %q}, want {key %q line %d msg ~%q}", i, g.Key, g.Line, g.Msg, w.key, w.line, w.msg)
		}
	}
}

func TestDecodeErrors(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []problem
	}{
		{
			name: "unknown keys aggregated",
			in:   "ui:\n  them: dark\n  refreshms: 10\nfoo: 1\n",
			want: []problem{
				{"ui.them", 2, "unknown key (known keys: theme, icons, refreshMs, wide, metricsInterval, pinnedContexts)"},
				{"ui.refreshms", 3, `did you mean "refreshMs"?`},
				{"foo", 4, "unknown key"},
			},
		},
		{
			name: "unknown nested keys",
			in:   "contexts:\n  prod:\n    protect: true\nplugins:\n  commands:\n    - id: a\n      cmd: x\n",
			want: []problem{
				{"contexts.prod.protect", 3, "unknown key"},
				{"plugins.commands[0].cmd", 7, "unknown key"},
			},
		},
		{
			name: "type errors",
			in:   "ui:\n  refreshMs: fast\n  wide: maybe\n  theme: [a]\ncache:\n  idleTTL: 5\nkeys: d\n",
			want: []problem{
				{"ui.refreshMs", 2, "expected an integer"},
				{"ui.wide", 3, "expected true or false"},
				{"ui.theme", 4, "expected a string, got a list"},
				{"cache.idleTTL", 6, "invalid duration"},
				{"keys", 7, "expected a mapping"},
			},
		},
		{
			name: "top level not a mapping",
			in:   "- a\n- b\n",
			want: []problem{{"", 1, "top level must be a mapping"}},
		},
		{
			name: "syntax error has a line",
			in:   "ui:\n  theme: dark\n bad: [\n",
			want: []problem{{"", 2, "syntax error"}},
		},
		{
			name: "multiple documents",
			in:   "ui: {}\n---\nui: {}\n",
			want: []problem{{"", 2, "single YAML document"}},
		},
		{
			name: "merge keys rejected",
			in:   "ui:\n  <<: { wide: true }\n",
			want: []problem{{"ui", 2, "merge keys"}},
		},
		{
			name: "list instead of string in list",
			in:   "plugins:\n  disabled: [[x]]\n",
			want: []problem{{"plugins.disabled[0]", 2, "expected a string"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.in), "c.yaml")
			checkProblems(t, err, tt.want)
		})
	}
}

func TestAliasesAreResolved(t *testing.T) {
	in := "contexts:\n  a: &p { protected: true }\n  b: *p\n"
	cfg, err := Parse([]byte(in), "c.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Context("b").Protected {
		t.Fatal("alias not resolved")
	}
}

func TestValidationErrors(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []problem
	}{
		{
			name: "enums and ranges",
			in:   "ui:\n  icons: emoji\n  refreshMs: 1\nlogs:\n  bufferLines: 0\nsecurity:\n  trivy: { enabled: yes-please }\n",
			want: []problem{
				{"ui.icons", 2, "must be auto, nerd or ascii"},
				{"ui.refreshMs", 3, "between 10 and 5000"},
				{"logs.bufferLines", 5, "between 1 and"},
				{"security.trivy.enabled", 7, "must be auto, true or false"},
			},
		},
		{
			name: "negative durations",
			in:   "cache:\n  idleTTL: -1s\n  sessionIdleTTL: -5m\nsecurity:\n  trivy:\n    cacheTTL: -1h\n",
			want: []problem{
				{"cache.idleTTL", 2, "must not be negative"},
				{"cache.sessionIdleTTL", 3, "must not be negative"},
				{"security.trivy.cacheTTL", 6, "must not be negative"},
			},
		},
		{
			name: "metrics interval",
			in:   "ui:\n  metricsInterval: 1s\n",
			want: []problem{{"ui.metricsInterval", 2, "between 5s and 5m0s"}},
		},
		{
			name: "unknown theme",
			in:   "ui:\n  theme: drak\n",
			want: []problem{{"ui.theme", 2, "neither a built-in theme"}},
		},
		{
			name: "empty theme",
			in:   "ui:\n  theme: \"\"\n",
			want: []problem{{"ui.theme", 2, "must be dark, light, high-contrast"}},
		},
		{
			name: "bad context glob and empty label key",
			in:   "contexts:\n  \"kind-[\":\n    readonly: true\n  prod:\n    labels: { \"\": x }\n",
			want: []problem{
				{`contexts["kind-["]`, 2, "invalid glob pattern"},
				{"contexts.prod.labels", 5, "label keys must not be empty"},
			},
		},
		{
			name: "aliases and keys",
			in:   "aliases:\n  \"d p\": deployments\n  sv: \"\"\nkeys:\n  delete: [\"\"]\n",
			want: []problem{
				{`aliases["d p"]`, 2, "must not contain spaces"},
				{"aliases.sv", 3, "target kind must not be empty"},
				{"keys.delete[0]", 5, "key must not be empty"},
			},
		},
		{
			name: "debug settings",
			in:   "debug:\n  defaultImage: \"\"\n  nodeImage: \"bad image\"\n  targetProfile: superadmin\n  nodeNamespace: \"ops debug\"\n",
			want: []problem{
				{"debug.defaultImage", 2, "must not be empty"},
				{"debug.nodeImage", 3, "must not contain whitespace"},
				{"debug.targetProfile", 4, "must be legacy, general, baseline, netadmin, restricted or sysadmin"},
				{"debug.nodeNamespace", 5, "must not contain whitespace"},
			},
		},
		{
			name: "debug whitespace defaultImage and empty namespace",
			in:   "debug:\n  defaultImage: \"my img:latest\"\n  nodeNamespace: \" \"\n",
			want: []problem{
				{"debug.defaultImage", 2, "must not contain whitespace"},
				{"debug.nodeNamespace", 3, "must not be empty"},
			},
		},
		{
			name: "empty list entries",
			in:   "security:\n  allowedRegistries: [\"\"]\nplugins:\n  disabled: [\" \"]\n",
			want: []problem{
				{"security.allowedRegistries[0]", 2, "registry must not be empty"},
				{"plugins.disabled[0]", 4, "plugin name must not be empty"},
			},
		},
		{
			name: "command plugins",
			in: `plugins:
  commands:
    - id: Stern
      appliesTo: [pods]
      command: stern
    - id: ok
      appliesTo: [pods]
      command: ""
      mode: tmux
    - id: ok
      appliesTo: []
      command: x
      args: ["{{.Secret}}", "{{.Name", "{{range .Selection}}{{.Name}}{{end}}", "{{index .Labels \"app\"}}"]
    - title: no id
      appliesTo: [pods]
      command: x
`,
			want: []problem{
				{"plugins.commands[0].id", 3, "invalid id"},
				{"plugins.commands[1].command", 8, "command is required"},
				{"plugins.commands[1].mode", 9, "must be foreground, background or output"},
				{"plugins.commands[2].id", 10, `duplicate id "ok"`},
				{"plugins.commands[2].appliesTo", 11, "at least one kind"},
				{"plugins.commands[2].args[0]", 13, "unknown variable .Secret"},
				{"plugins.commands[2].args[1]", 13, "invalid template"},
				{"plugins.commands[3].id", 14, "id is required"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.in), filepath.Join(t.TempDir(), "c.yaml"))
			checkProblems(t, err, tt.want)
		})
	}
}

func TestErrorMessageFormat(t *testing.T) {
	_, err := Parse([]byte("ui:\n  icons: emoji\n"), "/home/me/.config/vigie/config.yaml")
	want := `invalid config: /home/me/.config/vigie/config.yaml:line 2:3: ui.icons: must be auto, nerd or ascii, got "emoji"`
	if err == nil || err.Error() != want {
		t.Fatalf("got  %v\nwant %s", err, want)
	}
	_, err = Parse([]byte("ui:\n  icons: emoji\n  refreshMs: 0\n"), "c.yaml")
	if err == nil || !strings.HasPrefix(err.Error(), "invalid config (2 problems):\n  c.yaml:line 2:3: ui.icons") {
		t.Fatalf("got %v", err)
	}
	var e *Error
	if !errors.As(err, &e) || e.Key != "ui.icons" {
		t.Fatalf("errors.As(*Error) = %v", e)
	}
}

func TestThemeFile(t *testing.T) {
	dir := t.TempDir()
	themePath := writeFile(t, dir, "mytheme.yaml", "name: mine\n")
	cfgPath := writeFile(t, dir, "config.yaml", "ui:\n  theme: mytheme.yaml\n")
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.UI.Theme != themePath || cfg.UI.IsBuiltinTheme() {
		t.Fatalf("theme = %q, want %q", cfg.UI.Theme, themePath)
	}
	cfgPath = writeFile(t, dir, "config.yaml", "ui:\n  theme: "+dir+"\n")
	if _, err := Load(cfgPath); err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("directory theme: %v", err)
	}
}

func TestLoadRejectsHugeFile(t *testing.T) {
	p := writeFile(t, t.TempDir(), "config.yaml", "#"+strings.Repeat("x", MaxFileSize))
	if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("got %v", err)
	}
}

func TestPathUsesXDG(t *testing.T) {
	if !strings.HasSuffix(Path(), filepath.Join("vigie", "config.yaml")) {
		t.Fatalf("Path() = %q", Path())
	}
}

func TestKubeconfigSection(t *testing.T) {
	cfg, err := Parse([]byte("kubeconfig:\n  paths: [\"~/clusters/*.yaml\"]\n"), "config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Kubeconfig.DiscoverGlobs(); len(got) != 1 || got[0] != "~/clusters/*.yaml" {
		t.Fatalf("DiscoverGlobs = %q", got)
	}
	cfg, err = Parse([]byte("kubeconfig:\n  discover: false\n  paths: [\"~/x/*\"]\n"), "config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Kubeconfig.DiscoverGlobs(); got == nil || len(got) != 0 {
		t.Fatalf("discover off = %#v, want an empty non-nil slice", got)
	}
	if got := Default().Kubeconfig.DiscoverGlobs(); got != nil {
		t.Fatalf("default = %#v, want nil (the built-in globs)", got)
	}
	_, err = Parse([]byte("kubeconfig:\n  paths: [\"[bad\"]\n"), "config.yaml")
	if err == nil || !strings.Contains(err.Error(), "kubeconfig.paths[0]") {
		t.Fatalf("bad glob: %v", err)
	}
}

func TestPortForwardProfilesConfig(t *testing.T) {
	raw := `
contexts:
  "kind-*":
    portForwardProfiles:
      dev-stack:
        - namespace: pay
          kind: service
          name: api
          localPort: 8080
          remotePort: http
        - namespace: pay
          name: db
          localPort: 5432
          remotePort: 5432
  kind-local:
    portForwardProfiles:
      dev-stack:
        - namespace: pay
          kind: pod
          name: api-0
          localPort: 9090
          remotePort: 8080
`
	cfg, err := Parse([]byte(raw), "config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cs := cfg.Context("kind-local")
	if len(cs.PortForwardProfiles["dev-stack"]) != 1 || cs.PortForwardProfiles["dev-stack"][0].LocalPort != 9090 {
		t.Fatalf("exact match must override glob profile, got %+v", cs.PortForwardProfiles)
	}
	// Duplicate localPort rejected.
	bad := `
contexts:
  dev:
    portForwardProfiles:
      dup:
        - { name: a, localPort: 8080, remotePort: 8080 }
        - { name: b, localPort: 8080, remotePort: 8080 }
`
	if _, err := Parse([]byte(bad), "config.yaml"); err == nil || !strings.Contains(err.Error(), "duplicate local port") {
		t.Fatalf("expected duplicate local port error, got %v", err)
	}
}

func TestCustomRuleValidation(t *testing.T) {
	bad := `
security:
  customRules:
    - id: TEAM-1
      title: Ok
      severity: critical
      kinds: [pods]
      expression: "object.metadata.("
    - id: TEAM-1
      title: ""
      severity: bogus
      kinds: []
      expression: "true"
`
	_, err := Parse([]byte(bad), "config.yaml")
	if err == nil {
		t.Fatal("expected validation errors for invalid customRules")
	}
	msg := err.Error()
	for _, want := range []string{"invalid CEL expression", "duplicate rule ID", "title must not be empty", "must be info, low, medium, high or critical", "at least one kind"} {
		if !strings.Contains(msg, want) {
			t.Errorf("expected error containing %q, got:\n%s", want, msg)
		}
	}
}

func TestRuleFilesRelativeToConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	abs := filepath.Join(dir, "elsewhere", "r.yaml") // "/abs" is not absolute on Windows
	if err := os.WriteFile(path, []byte("security:\n  ruleFiles: [ rules/*.yaml, ~/r.yaml, '"+abs+"' ]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(dir, "rules/*.yaml"), "~/r.yaml", abs}
	if !slices.Equal(cfg.Security.RuleFiles, want) {
		t.Fatalf("ruleFiles = %q, want %q", cfg.Security.RuleFiles, want)
	}
}

func TestPluginIndex(t *testing.T) {
	dir := t.TempDir()
	for in, want := range map[string]string{
		"https://example.com/i.yaml": "https://example.com/i.yaml",
		"plugins/index.yaml":         filepath.Join(dir, "plugins", "index.yaml"),
	} {
		cfg, err := Load(writeFile(t, dir, "config.yaml", "plugins:\n  index: "+in+"\n"))
		if err != nil || cfg.Plugins.Index != want {
			t.Errorf("%s: %q, %v", in, cfg.Plugins.Index, err)
		}
	}
	if _, err := Load(writeFile(t, dir, "config.yaml", "plugins:\n  index: http://example.com/i.yaml\n")); err == nil {
		t.Error("an index over plain http must be refused")
	}
}

func TestPluginSettings(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(writeFile(t, dir, "config.yaml", "plugins:\n  settings:\n    cost: {currency: EUR, cpuHour: 0.03, nodes: {big: 1}}\n    cnpg: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Plugins.SettingsJSON()
	if len(got) != 1 || string(got["cost"]) != `{"cpuHour":0.03,"currency":"EUR","nodes":{"big":1}}` {
		t.Errorf("got %s", got)
	}
	for _, bad := range []string{"cost: [a]", "cost: {a: {2: b}}", `"": {a: b}`} {
		if _, err := Load(writeFile(t, dir, "config.yaml", "plugins:\n  settings:\n    "+bad+"\n")); err == nil {
			t.Errorf("%s: want an error", bad)
		}
	}
}
