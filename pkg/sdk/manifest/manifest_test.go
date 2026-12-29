package manifest

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

var update = flag.Bool("update", false, "regenerate docs/plugin-manifest.schema.json")

const schemaPath = "../../../docs/plugin-manifest.schema.json"

// TestSchemaFileIsGenerated keeps the published schema in sync with the Go
// rules it is generated from.
func TestSchemaFileIsGenerated(t *testing.T) {
	want := Schema()
	if *update {
		if err := os.WriteFile(schemaPath, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("%v (run go test ./pkg/sdk/manifest -update)", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("docs/plugin-manifest.schema.json is stale: run go test ./pkg/sdk/manifest -update")
	}
}

func compileSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	f, err := os.Open(schemaPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	doc, err := jsonschema.UnmarshalJSON(f)
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	if err := c.AddResource(SchemaID, doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile(SchemaID)
	if err != nil {
		t.Fatalf("the published schema does not compile: %v", err)
	}
	return s
}

const baseManifest = `apiVersion: vigie.dev/v1
name: argo-helper
version: 1.2.0
description: Argo CD sync status and rollback
author: Jane Doe <jane@example.com>
homepage: https://github.com/jane/vigie-argo
license: Apache-2.0
vigie: ">=0.6.0"
protocol: 1
runtime:
  type: rpc
  entrypoint: ./argo-helper
  platforms:
    linux/amd64: ./bin/argo-helper-linux-amd64
    darwin/arm64: ./bin/argo-helper-darwin-arm64
permissions:
  - k8s:read:applications.argoproj.io
  - k8s:read:pods
  - k8s:write:applications.argoproj.io
  - network:https://argocd.internal
  - ui:notify
contributes:
  columns:
    - id: argo.sync
      kind: applications.argoproj.io
      title: SYNC
      minWidth: 10
  actions:
    - id: argo.rollback
      title: "Argo: rollback"
      kinds: [applications.argoproj.io]
      key: "R"
      destructive: true
      params:
        - name: revision
          prompt: Revision
          choices: ["41", "40"]
          default: "41"
  commands:
    - id: argo.open-ui
      title: "Argo: open in the browser"
  detailTabs:
    - id: argo.history
      title: History
      kinds: [applications.argoproj.io]
  rules:
    - id: argo.auto-sync
      title: Applications must enable auto-sync
      severity: medium
      kinds: [applications.argoproj.io]
  findingsProviders:
    - id: argo.alerts
      title: Argo notifications
  views:
    - id: argo.apps
      title: Argo applications
      alias: argo
      columns:
        - {id: name, title: NAME, flex: 1}
        - {id: sync, title: SYNC, align: right}
  statusSegments:
    - id: argo.incident
      title: Incident
      refreshSeconds: 60
`

// corpus lists manifests as edits of baseManifest. structural is the
// verdict of the JSON Schema (and of the Go structural rules); valid is the
// verdict of Parse (structure + semantic checks).
var corpus = []struct {
	name       string
	yaml       string
	structural bool
	valid      bool
}{
	{"base", baseManifest, true, true},
	{"minimal", "apiVersion: vigie.dev/v1\nname: x\nversion: 0.0.1\nprotocol: 1\nruntime: {type: rpc, entrypoint: x}\n", true, true},
	{"row contributions", repl("      kinds: [applications.argoproj.io]\n      key", "      views: [argo.apps]\n      key"), true, true},
	{"row action of an unknown view", repl("      kinds: [applications.argoproj.io]\n      key", "      views: [other.apps]\n      key"), true, false},
	{"problem detector", repl("  views:\n", "  problemDetectors:\n    - {id: argo.drift, title: Drift}\n  views:\n"), true, true},
	{"duplicate detector", repl("  views:\n", "  problemDetectors:\n    - {id: argo.drift, title: Drift}\n    - {id: argo.drift, title: Again}\n  views:\n"), true, false},
	{"wasm with the kubeconfig", "apiVersion: vigie.dev/v1\nname: x\nversion: 0.0.1\nprotocol: 1\nruntime: {type: wasm, entrypoint: x.wasm}\npermissions: [kubeconfig]\n", true, false},
	{"scoped secrets", repl("  - ui:notify\n", "  - ui:notify\n  - k8s:secrets:type=helm.sh/release.v1\n"), true, true},
	{"empty secret type", repl("  - ui:notify\n", "  - ui:notify\n  - \"k8s:secrets:type=\"\n"), false, false},
	{"json syntax", `{"apiVersion":"vigie.dev/v1","name":"x","version":"1.0.0","protocol":1,"runtime":{"type":"wasm","entrypoint":"x.wasm"}}`, true, true},
	{"platforms only", repl("  entrypoint: ./argo-helper\n", ""), true, true},
	{"unknown field next to empty string", repl("vigie: \">=0.6.0\"", "vigie: \"\"\nhomepage2: x"), false, false},
	{"empty vigie", repl(`vigie: ">=0.6.0"`, `vigie: ""`), true, true},
	{"vigie star", repl(`vigie: ">=0.6.0"`, `vigie: "*"`), true, true},
	{"vigie range", repl(`vigie: ">=0.6.0"`, `vigie: ">=0.6.0, <1.0.0"`), true, true},
	{"vigie space range", repl(`vigie: ">=0.6.0"`, `vigie: ">=0.6.0 <1.0.0-0"`), true, true},
	{"vigie caret", repl(`vigie: ">=0.6.0"`, `vigie: "^v0.6.1"`), true, true},
	{"vigie partial", repl(`vigie: ">=0.6.0"`, `vigie: ">=0.6"`), false, false},
	{"vigie spaced op", repl(`vigie: ">=0.6.0"`, `vigie: ">= 0.6.0"`), false, false},
	{"vigie garbage", repl(`vigie: ">=0.6.0"`, `vigie: "latest"`), false, false},
	{"empty key", repl(`key: "R"`, `key: ""`), true, true},
	{"ctrl key", repl(`key: "R"`, `key: "ctrl+g"`), true, true},
	{"bad key", repl(`key: "R"`, `key: "RR"`), false, false},
	{"wrong apiVersion", repl("vigie.dev/v1", "vigie.dev/v2"), false, false},
	{"missing apiVersion", repl("apiVersion: vigie.dev/v1\n", ""), false, false},
	{"missing name", repl("name: argo-helper\n", ""), false, false},
	{"uppercase name", repl("name: argo-helper", "name: Argo"), false, false},
	{"name trailing dash", repl("name: argo-helper", "name: argo-"), false, false},
	{"name too long", repl("name: argo-helper", "name: "+strings.Repeat("a", 65)), false, false},
	{"name 64", repl("name: argo-helper", "name: "+strings.Repeat("a", 64)), true, true},
	{"version not semver", repl("version: 1.2.0", `version: "1.2"`), false, false},
	{"version leading zero", repl("version: 1.2.0", "version: 01.2.0"), false, false},
	{"version prerelease build", repl("version: 1.2.0", "version: 1.2.0-rc.1+git.abc"), true, true},
	{"version as number", repl("version: 1.2.0", "version: 1.2"), false, false},
	{"protocol zero", repl("protocol: 1", "protocol: 0"), false, false},
	{"protocol string", repl("protocol: 1", `protocol: "1"`), false, false},
	{"protocol float integral", repl("protocol: 1", "protocol: 1.0"), true, true},
	{"protocol fractional", repl("protocol: 1", "protocol: 1.5"), false, false},
	{"protocol huge", repl("protocol: 1", "protocol: 99999999999999999999"), false, false},
	{"unknown top-level field", baseManifest + "extra: 1\n", false, false},
	{"null permissions", repl("permissions:\n  - k8s:read:applications.argoproj.io\n  - k8s:read:pods\n  - k8s:write:applications.argoproj.io\n  - network:https://argocd.internal\n  - ui:notify\n", "permissions:\n"), false, false},
	{"empty permissions", repl("permissions:\n  - k8s:read:applications.argoproj.io\n  - k8s:read:pods\n  - k8s:write:applications.argoproj.io\n  - network:https://argocd.internal\n  - ui:notify\n", "permissions: []\n"), true, true},
	{"bad permission", repl("  - ui:notify\n", "  - ui:toast\n"), false, false},
	{"group/resource permission", repl("  - k8s:read:pods\n", "  - k8s:read:argoproj.io/applications\n"), false, false},
	{"duplicate permission", repl("  - ui:notify\n", "  - ui:notify\n  - ui:notify\n"), false, false},
	{"runtime missing", repl("runtime:\n  type: rpc\n  entrypoint: ./argo-helper\n  platforms:\n    linux/amd64: ./bin/argo-helper-linux-amd64\n    darwin/arm64: ./bin/argo-helper-darwin-arm64\n", ""), false, false},
	{"runtime no entrypoint", repl("  entrypoint: ./argo-helper\n  platforms:\n    linux/amd64: ./bin/argo-helper-linux-amd64\n    darwin/arm64: ./bin/argo-helper-darwin-arm64\n", ""), false, false},
	{"runtime empty platforms", repl("  platforms:\n    linux/amd64: ./bin/argo-helper-linux-amd64\n    darwin/arm64: ./bin/argo-helper-darwin-arm64\n", "  platforms: {}\n"), false, false},
	{"runtime bad type", repl("type: rpc", "type: grpc"), false, false},
	{"absolute entrypoint", repl("entrypoint: ./argo-helper", "entrypoint: /usr/bin/argo"), false, false},
	{"escaping entrypoint", repl("entrypoint: ./argo-helper", "entrypoint: ../argo"), false, false},
	{"dot-dot segment", repl("entrypoint: ./argo-helper", "entrypoint: bin/../../x"), false, false},
	{"bad platform key", repl("linux/amd64:", "linux-amd64:"), false, false},
	{"args on rpc", repl("  entrypoint: ./argo-helper\n", "  entrypoint: ./argo-helper\n  args: [x]\n"), true, false},
	{"command runtime with column", repl("type: rpc", "type: command"), true, false},
	{"command runtime", "apiVersion: vigie.dev/v1\nname: stern\nversion: 1.0.0\nprotocol: 1\nruntime: {type: command, entrypoint: stern, args: ['-n', '{{.Namespace}}'], mode: foreground}\ncontributes:\n  actions:\n    - {id: stern.logs, title: Logs, kinds: [pods, deployments.apps]}\n", true, true},
	{"bad mode", "apiVersion: vigie.dev/v1\nname: s\nversion: 1.0.0\nprotocol: 1\nruntime: {type: command, entrypoint: s, mode: tmux}\n", false, false},
	{"column missing kind", repl("      kind: applications.argoproj.io\n      title: SYNC\n", "      title: SYNC\n"), false, false},
	{"column wildcard kind", repl("      kind: applications.argoproj.io\n      title: SYNC\n", "      kind: \"*\"\n      title: SYNC\n"), false, false},
	{"column versioned kind", repl("      kind: applications.argoproj.io\n      title: SYNC\n", "      kind: applications.v1alpha1.argoproj.io/x\n      title: SYNC\n"), false, false},
	{"column width negative", repl("minWidth: 10", "minWidth: -1"), false, false},
	{"column width zero", repl("minWidth: 10", "minWidth: 0"), true, true},
	{"column unknown field", repl("minWidth: 10", "minWidth: 10\n      color: red"), false, false},
	{"column title control char", repl("title: SYNC", "title: \"SY\\x1bNC\""), false, false},
	{"column empty title", repl("title: SYNC", `title: ""`), false, false},
	{"bad id", repl("id: argo.sync", "id: Argo.Sync"), false, false},
	{"id double dot", repl("id: argo.sync", "id: argo..sync"), false, false},
	{"duplicate column id", repl("      minWidth: 10\n", "      minWidth: 10\n    - id: argo.sync\n      kind: pods\n      title: X\n"), true, false},
	{"action no kinds", repl("      kinds: [applications.argoproj.io]\n      key:", "      kinds: []\n      key:"), false, false},
	{"action wildcard kinds", repl("      kinds: [applications.argoproj.io]\n      key:", "      kinds: [\"*\"]\n      key:"), true, true},
	{"action duplicate kinds", repl("      kinds: [applications.argoproj.io]\n      key:", "      kinds: [pods, pods]\n      key:"), false, false},
	{"destructive not writes", repl("destructive: true", "destructive: true\n      writes: false"), true, true},
	{"destructive as string", repl("destructive: true", `destructive: "yes"`), false, false},
	{"param bad name", repl("name: revision", "name: 1revision"), false, false},
	{"param default not in choices", repl(`default: "41"`, `default: "39"`), true, false},
	{"param duplicate choices", repl(`choices: ["41", "40"]`, `choices: ["41", "41"]`), false, false},
	{"duplicate params", repl("          default: \"41\"\n", "          default: \"41\"\n        - name: revision\n"), true, false},
	{"rule bad severity", repl("severity: medium", "severity: urgent"), false, false},
	{"rule missing severity", repl("      severity: medium\n", ""), false, false},
	{"view no columns", repl("      columns:\n        - {id: name, title: NAME, flex: 1}\n        - {id: sync, title: SYNC, align: right}\n", "      columns: []\n"), false, false},
	{"view bad align", repl("align: right", "align: center"), false, false},
	{"view duplicate column", repl("{id: sync, title: SYNC", "{id: name, title: SYNC"), true, false},
	{"view bad alias", repl("alias: argo", "alias: Argo!"), false, false},
	{"segment refresh too small", repl("refreshSeconds: 60", "refreshSeconds: 2"), false, false},
	{"segment refresh zero", repl("refreshSeconds: 60", "refreshSeconds: 0"), true, true},
	{"flex too big", repl("flex: 1}", "flex: 11}"), false, false},
	{"homepage not url", repl("homepage: https://github.com/jane/vigie-argo", "homepage: github.com/jane"), false, false},
	{"contributes unknown", repl("contributes:\n", "contributes:\n  widgets: []\n"), false, false},
	{"contributes list", "apiVersion: vigie.dev/v1\nname: x\nversion: 0.0.1\nprotocol: 1\nruntime: {type: rpc, entrypoint: x}\ncontributes: []\n", false, false},
	{"timestamp as version", repl("version: 1.2.0", "version: 2024-01-01"), false, false},
	{"description multiline", repl("description: Argo CD sync status and rollback", "description: |\n  line one\n  line two"), true, true},
}

func repl(old, repl string) string {
	if !strings.Contains(baseManifest, old) {
		panic("corpus: " + old + " not in base manifest")
	}
	return strings.Replace(baseManifest, old, repl, 1)
}

// TestSchemaAndGoAgree validates every corpus entry with an independent
// JSON Schema implementation and with the Go rules, and requires the same
// verdict.
func TestSchemaAndGoAgree(t *testing.T) {
	schema := compileSchema(t)
	for _, tc := range corpus {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := toDocument([]byte(tc.yaml))
			if err != nil {
				t.Fatalf("toDocument: %v", err)
			}
			schemaErr := schema.Validate(doc)
			goProblems := validateStructure(doc)
			if (schemaErr == nil) != (len(goProblems) == 0) {
				t.Fatalf("disagreement: schema=%v go=%v", schemaErr, goProblems)
			}
			if (schemaErr == nil) != tc.structural {
				t.Fatalf("structural verdict %v, want %v (schema: %v)", schemaErr == nil, tc.structural, schemaErr)
			}
			_, err = Parse([]byte(tc.yaml))
			if (err == nil) != tc.valid {
				t.Fatalf("Parse verdict %v, want %v: %v", err == nil, tc.valid, err)
			}
			if err != nil && !IsValidationError(err) {
				t.Fatalf("want a *ValidationError, got %T %v", err, err)
			}
		})
	}
}

func TestParseRejectsUnsafeYAML(t *testing.T) {
	for name, in := range map[string]string{
		"alias":      "a: &x [1]\nb: *x\n",
		"merge":      "base: &b {x: 1}\nother:\n  <<: *b\n",
		"int key":    "1: x\n",
		"two docs":   "a: 1\n---\nb: 2\n",
		"bad yaml":   "a: [\n",
		"dup key":    "a: 1\na: 2\n",
		"inf":        "a: .inf\n",
		"deep":       strings.Repeat("[", 40) + strings.Repeat("]", 40),
		"too large":  "a: " + strings.Repeat("x", MaxSize) + "\n",
		"empty":      "",
		"bool key":   "true: 1\n",
		"null key":   "~: 1\n",
		"scalar doc": "hello\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(in)); err == nil {
				t.Fatal("want an error")
			}
		})
	}
}

func TestParseResult(t *testing.T) {
	m, err := Parse([]byte(baseManifest))
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "argo-helper" || m.Protocol != 1 || len(m.Permissions) != 5 || m.Contributes.Columns[0].MinWidth != 10 {
		t.Fatalf("%+v", m)
	}
	a, ok := m.Action("argo.rollback")
	if !ok || !a.WritesCluster() || a.Params[0].Choices[1] != "40" {
		t.Fatalf("action: %+v", a)
	}
	if _, ok := m.Action("nope"); ok {
		t.Fatal("unknown action")
	}
	if p, ok := m.Entrypoint("linux", "amd64"); !ok || p != "./bin/argo-helper-linux-amd64" {
		t.Fatal(p)
	}
	if p, ok := m.Entrypoint("windows", "amd64"); !ok || p != "./argo-helper" {
		t.Fatal(p)
	}
	if ok, err := m.CheckVigie("0.6.1"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, _ := m.CheckVigie("0.5.9"); ok {
		t.Fatal("0.5.9 < 0.6.0")
	}
	set, err := m.PermissionSet()
	if err != nil || !set.CanRead("pods") {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("Validate round trip: %v", err)
	}
	m.Name = "Bad"
	if err := m.Validate(); err == nil {
		t.Fatal("Validate must re-check")
	}
}

func TestWarnings(t *testing.T) {
	m, err := Parse([]byte(strings.Replace(baseManifest, "  - k8s:write:applications.argoproj.io\n", "  - kubeconfig\n", 1)))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, w := range m.Warnings() {
		got = append(got, w.String())
	}
	joined := strings.Join(got, "\n")
	for _, want := range []string{"writes applications.argoproj.io without a k8s:write", "kubeconfig is dangerous"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing warning %q in:\n%s", want, joined)
		}
	}
	m, _ = Parse([]byte("apiVersion: vigie.dev/v1\nname: x\nversion: 0.0.1\nprotocol: 1\nruntime: {type: rpc, entrypoint: x}\ncontributes:\n  columns: [{id: c, kind: pods, title: C}]\n"))
	if ws := m.Warnings(); len(ws) != 1 || !strings.Contains(ws[0].Message, "no k8s:read permission for pods") {
		t.Fatalf("got %v", ws)
	}
	m, _ = Parse([]byte("apiVersion: vigie.dev/v1\nname: x\nversion: 0.0.1\nprotocol: 1\nruntime: {type: rpc, entrypoint: x}\n"))
	if ws := m.Warnings(); len(ws) != 1 || !strings.Contains(ws[0].Message, "contributes nothing") {
		t.Fatalf("got %v", ws)
	}
}

func TestValidationErrorListsEveryProblem(t *testing.T) {
	_, err := Parse([]byte("apiVersion: v0\nname: X\nversion: one\nprotocol: 0\nruntime: {type: rpc}\nbogus: 1\n"))
	var verr *ValidationError
	if !asValidation(err, &verr) {
		t.Fatalf("got %v", err)
	}
	paths := []string{}
	for _, p := range verr.Problems {
		paths = append(paths, p.Path)
	}
	for _, want := range []string{"apiVersion", "name", "version", "protocol", "runtime", "bogus"} {
		if !slices.Contains(paths, want) {
			t.Errorf("no problem reported for %s: %v", want, err)
		}
	}
}

func asValidation(err error, target **ValidationError) bool {
	v, ok := err.(*ValidationError) //nolint:errorlint // Parse returns it unwrapped
	*target = v
	return ok
}

func TestCapabilitiesIntersect(t *testing.T) {
	m, err := Parse([]byte(baseManifest))
	if err != nil {
		t.Fatal(err)
	}
	eff, undeclared := m.Capabilities().Intersect(protocol.Capabilities{
		Columns: []string{"argo.sync", "argo.sync", "argo.extra"}, Actions: []string{"argo.rollback"}, ContextChanged: true,
	})
	if !slices.Equal(eff.Columns, []string{"argo.sync"}) || !slices.Equal(eff.Actions, []string{"argo.rollback"}) ||
		len(eff.Commands) != 0 || !eff.ContextChanged {
		t.Fatalf("effective: %+v", eff)
	}
	if !slices.Equal(undeclared, []string{"columns/argo.extra"}) {
		t.Fatalf("undeclared: %v", undeclared)
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	if err := os.WriteFile(path, []byte(baseManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(filepath.Join(dir, "missing.yaml")); err == nil {
		t.Fatal("missing file")
	}
	big := filepath.Join(dir, "big.yaml")
	if err := os.WriteFile(big, bytes.Repeat([]byte("#"), MaxSize+10), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(big); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("big: %v", err)
	}
}
