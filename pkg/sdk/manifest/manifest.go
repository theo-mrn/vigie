// Package manifest reads and validates Vigie plugin manifests
// (vigie-plugin.yaml), the static description of a plugin: identity,
// runtime, requested permissions and contributions.
//
// Validation is exactly the published JSON Schema
// (docs/plugin-manifest.schema.json, generated from this package, see
// [Schema]) plus a few semantic checks the schema cannot express, such as
// unique contribution IDs. Both Vigie and plugin authors use this package,
// so a manifest accepted by `go test` in a plugin repository is accepted
// by Vigie.
package manifest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// APIVersion is the only manifest format version.
const APIVersion = "vigie.dev/v1"

// FileName is the conventional manifest file name.
const FileName = "vigie-plugin.yaml"

// MaxSize bounds the size of a manifest file.
const MaxSize = 64 << 10

// Runtime types.
const (
	RuntimeCommand = "command"
	RuntimeRPC     = "rpc"
	RuntimeWASM    = "wasm"
)

// Manifest is a parsed, validated plugin manifest. Optional strings are
// empty when absent.
type Manifest struct {
	APIVersion  string `json:"apiVersion"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description,omitempty"`
	Author      string `json:"author,omitempty"`
	Homepage    string `json:"homepage,omitempty"`
	License     string `json:"license,omitempty"`
	// Vigie is the constraint on compatible Vigie versions; empty means any.
	Vigie string `json:"vigie,omitempty"`
	// Protocol is the plugin protocol version the plugin speaks.
	Protocol    int      `json:"protocol"`
	Runtime     Runtime  `json:"runtime"`
	Permissions []string `json:"permissions,omitempty"`
	// Activation limits the clusters the plugin works in; zero: all.
	Activation  Activation  `json:"activation,omitzero"`
	Contributes Contributes `json:"contributes,omitzero"`
}

// Activation says when a plugin is needed in a cluster.
type Activation struct {
	// Kinds: in a cluster that serves none of them, Vigie asks the plugin
	// for no column, finding or problem, so it does not start for that
	// cluster. Empty: every cluster.
	Kinds []string `json:"kinds,omitempty"`
	// OnDemand: the plugin keeps nothing in memory that is long to get
	// again (it may store it, or hold a watch to stay), so Vigie stops it
	// soon after each use rather than keeping it for its problem detectors,
	// findings providers and status segments.
	OnDemand bool `json:"onDemand,omitempty"`
}

// Runtime describes how Vigie runs the plugin.
type Runtime struct {
	// Type is "command", "rpc" or "wasm".
	Type string `json:"type"`
	// Entrypoint is the default executable or module, relative to the
	// plugin directory.
	Entrypoint string `json:"entrypoint,omitempty"`
	// Platforms maps "GOOS/GOARCH" to platform-specific entrypoints.
	Platforms map[string]string `json:"platforms,omitempty"`
	// Args are the arguments of a command runtime (Go templates).
	Args []string `json:"args,omitempty"`
	// Mode is how a command runtime runs: foreground, background, output.
	Mode string `json:"mode,omitempty"`
}

// Contributes lists what the plugin adds to Vigie.
type Contributes struct {
	Columns           []Column           `json:"columns,omitempty"`
	Actions           []Action           `json:"actions,omitempty"`
	DetailTabs        []DetailTab        `json:"detailTabs,omitempty"`
	Rules             []Rule             `json:"rules,omitempty"`
	FindingsProviders []FindingsProvider `json:"findingsProviders,omitempty"`
	ProblemDetectors  []ProblemDetector  `json:"problemDetectors,omitempty"`
	Commands          []Command          `json:"commands,omitempty"`
	Views             []View             `json:"views,omitempty"`
	StatusSegments    []StatusSegment    `json:"statusSegments,omitempty"`
}

// Column is a column added to the lists of one kind.
type Column struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Title       string `json:"title"`
	MinWidth    int    `json:"minWidth,omitempty"`
	Flex        int    `json:"flex,omitempty"`
	Align       string `json:"align,omitempty"`
	Wide        bool   `json:"wide,omitempty"`
	Description string `json:"description,omitempty"`
	// Fields are the paths of the objects the hook reads, see
	// [protocol.K8sListParams]: the others are not sent. Empty: the whole
	// objects.
	Fields []string `json:"fields,omitempty"`
}

// Action is an operation on objects, or on rows of the plugin's views.
type Action struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// Kinds are the kinds the action applies to; Views the IDs of the
	// plugin's views whose rows it applies to. At least one is set.
	Kinds       []string `json:"kinds,omitempty"`
	Views       []string `json:"views,omitempty"`
	Key         string   `json:"key,omitempty"`
	Destructive bool     `json:"destructive,omitempty"`
	Writes      bool     `json:"writes,omitempty"`
	Multi       bool     `json:"multi,omitempty"`
	Params      []Param  `json:"params,omitempty"`
	Description string   `json:"description,omitempty"`
}

// WritesCluster reports whether the action changes the cluster
// (destructive implies writes).
func (a Action) WritesCluster() bool { return a.Writes || a.Destructive }

// Param is an input an action asks for.
type Param struct {
	Name     string   `json:"name"`
	Prompt   string   `json:"prompt,omitempty"`
	Default  string   `json:"default,omitempty"`
	Choices  []string `json:"choices,omitempty"`
	Required bool     `json:"required,omitempty"`
}

// DetailTab is a tab of the detail panel, for objects or for rows of the
// plugin's views.
type DetailTab struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// Kinds and Views are as for [Action].
	Kinds       []string `json:"kinds,omitempty"`
	Views       []string `json:"views,omitempty"`
	Description string   `json:"description,omitempty"`
}

// Rule is a security rule.
type Rule struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Severity    string   `json:"severity"`
	Kinds       []string `json:"kinds"`
	Description string   `json:"description,omitempty"`
	Fields      []string `json:"fields,omitempty"` // see [Column]
}

// FindingsProvider is a source of findings.
type FindingsProvider struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Kinds       []string `json:"kinds,omitempty"`
	Description string   `json:"description,omitempty"`
}

// ProblemDetector adds problems to the Problems view.
type ProblemDetector struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Kinds       []string `json:"kinds,omitempty"`
	Description string   `json:"description,omitempty"`
}

// Command is a palette command.
type Command struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Key         string   `json:"key,omitempty"`
	Kinds       []string `json:"kinds,omitempty"`
	Description string   `json:"description,omitempty"`
}

// View is a complete view provided by the plugin.
type View struct {
	ID          string       `json:"id"`
	Title       string       `json:"title"`
	Alias       string       `json:"alias,omitempty"`
	Columns     []ViewColumn `json:"columns"`
	Description string       `json:"description,omitempty"`
}

// ViewColumn is a column of a view.
type ViewColumn struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	MinWidth int    `json:"minWidth,omitempty"`
	Flex     int    `json:"flex,omitempty"`
	Align    string `json:"align,omitempty"`
}

// StatusSegment is a status bar segment.
type StatusSegment struct {
	ID             string `json:"id"`
	Title          string `json:"title"`
	RefreshSeconds int    `json:"refreshSeconds,omitempty"`
	Description    string `json:"description,omitempty"`
}

// DefaultStatusRefreshSeconds is the refresh period of a status segment
// that declares none.
const DefaultStatusRefreshSeconds = 30

// Problem is one validation problem.
type Problem struct {
	// Path locates the problem ("contributes.actions[0].kinds").
	Path string
	// Message describes it.
	Message string
	// Semantic is true for checks the JSON Schema cannot express.
	Semantic bool
}

// String renders the problem as "path: message".
func (p Problem) String() string {
	if p.Path == "" {
		return p.Message
	}
	return p.Path + ": " + p.Message
}

// ValidationError lists every problem of an invalid manifest.
type ValidationError struct {
	Problems []Problem
}

// Error implements the error interface.
func (e *ValidationError) Error() string {
	parts := make([]string, len(e.Problems))
	for i, p := range e.Problems {
		parts[i] = p.String()
	}
	return "manifest: invalid: " + strings.Join(parts, "; ")
}

// Load reads and parses the manifest at path.
func Load(path string) (*Manifest, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxSize+1))
	if err != nil {
		return nil, fmt.Errorf("manifest: read %s: %w", path, err)
	}
	m, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return m, nil
}

// Parse parses and validates a manifest (YAML, or JSON). It returns a
// [*ValidationError] listing every problem when the manifest is invalid.
func Parse(data []byte) (*Manifest, error) {
	if len(data) > MaxSize {
		return nil, fmt.Errorf("manifest: larger than %d bytes", MaxSize)
	}
	doc, err := toDocument(data)
	if err != nil {
		return nil, err
	}
	if ps := validateStructure(doc); len(ps) > 0 {
		return nil, &ValidationError{Problems: ps}
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	var m Manifest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	if ps := m.semanticProblems(); len(ps) > 0 {
		return nil, &ValidationError{Problems: ps}
	}
	return &m, nil
}

// Validate re-checks a manifest built in Go (rather than parsed) against
// the same rules as Parse.
func (m *Manifest) Validate() error {
	raw, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("manifest: %w", err)
	}
	_, err = Parse(raw)
	return err
}

func (m *Manifest) semanticProblems() []Problem {
	var ps []Problem
	add := func(path, format string, args ...any) {
		ps = append(ps, Problem{Path: path, Message: fmt.Sprintf(format, args...), Semantic: true})
	}
	dups := func(section string, ids []string) {
		seen := map[string]bool{}
		for i, id := range ids {
			if seen[id] {
				add(fmt.Sprintf("contributes.%s[%d].id", section, i), "duplicate ID %q", id)
			}
			seen[id] = true
		}
	}
	c := m.Contributes
	dups("columns", ids(c.Columns, func(x Column) string { return x.ID }))
	dups("actions", ids(c.Actions, func(x Action) string { return x.ID }))
	dups("detailTabs", ids(c.DetailTabs, func(x DetailTab) string { return x.ID }))
	dups("rules", ids(c.Rules, func(x Rule) string { return x.ID }))
	dups("findingsProviders", ids(c.FindingsProviders, func(x FindingsProvider) string { return x.ID }))
	dups("problemDetectors", ids(c.ProblemDetectors, func(x ProblemDetector) string { return x.ID }))
	dups("commands", ids(c.Commands, func(x Command) string { return x.ID }))
	dups("views", ids(c.Views, func(x View) string { return x.ID }))
	dups("statusSegments", ids(c.StatusSegments, func(x StatusSegment) string { return x.ID }))

	for i, a := range c.Actions {
		seen := map[string]bool{}
		for j, p := range a.Params {
			path := fmt.Sprintf("contributes.actions[%d].params[%d]", i, j)
			if seen[p.Name] {
				add(path+".name", "duplicate parameter %q", p.Name)
			}
			seen[p.Name] = true
			if p.Default != "" && len(p.Choices) > 0 && !slices.Contains(p.Choices, p.Default) {
				add(path+".default", "default %q is not among the choices", p.Default)
			}
		}
	}
	views := ids(c.Views, func(x View) string { return x.ID })
	ownViews := func(section string, i int, vs []string) {
		for j, v := range vs {
			if !slices.Contains(views, v) {
				add(fmt.Sprintf("contributes.%s[%d].views[%d]", section, i, j), "view %q is not declared in contributes.views", v)
			}
		}
	}
	for i, a := range c.Actions {
		ownViews("actions", i, a.Views)
	}
	for i, t := range c.DetailTabs {
		ownViews("detailTabs", i, t.Views)
	}
	for i, v := range c.Views {
		seen := map[string]bool{}
		for j, col := range v.Columns {
			if seen[col.ID] {
				add(fmt.Sprintf("contributes.views[%d].columns[%d].id", i, j), "duplicate column %q", col.ID)
			}
			seen[col.ID] = true
		}
	}
	if m.Runtime.Type == RuntimeCommand {
		if len(c.Columns)+len(c.DetailTabs)+len(c.Rules)+len(c.FindingsProviders)+len(c.ProblemDetectors)+len(c.Commands)+len(c.Views)+len(c.StatusSegments) > 0 {
			add("contributes", "a command runtime can only contribute actions")
		}
	} else if len(m.Runtime.Args) > 0 || m.Runtime.Mode != "" {
		add("runtime", "args and mode only apply to a command runtime")
	}
	if m.Runtime.Type == RuntimeWASM {
		for i, p := range m.Permissions {
			if p == "kubeconfig" {
				add(fmt.Sprintf("permissions[%d]", i), "a wasm plugin has no access to the kubeconfig: use the k8s permissions")
			}
		}
	}
	return ps
}

func ids[T any](items []T, id func(T) string) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = id(it)
	}
	return out
}

// Warnings returns problems that do not make the manifest invalid but
// deserve attention: contributions on kinds the plugin cannot read (their
// hooks receive references without content), write actions without a
// matching write permission, dangerous permissions.
func (m *Manifest) Warnings() []Problem {
	var ws []Problem
	add := func(path, format string, args ...any) {
		ws = append(ws, Problem{Path: path, Message: fmt.Sprintf(format, args...)})
	}
	set, _ := protocol.ParsePermissions(m.Permissions)
	readable := func(kind string) bool { return kind == "*" || set.CanRead(kind) }
	for i, col := range m.Contributes.Columns {
		if !readable(col.Kind) {
			add(fmt.Sprintf("contributes.columns[%d].kind", i), "no k8s:read permission for %s: objects arrive without content", col.Kind)
		}
	}
	checkKinds := func(section string, i int, kinds []string) {
		for _, k := range kinds {
			if !readable(k) {
				add(fmt.Sprintf("contributes.%s[%d].kinds", section, i), "no k8s:read permission for %s: objects arrive without content", k)
			}
		}
	}
	for i, t := range m.Contributes.DetailTabs {
		checkKinds("detailTabs", i, t.Kinds)
	}
	for i, r := range m.Contributes.Rules {
		checkKinds("rules", i, r.Kinds)
	}
	for i, a := range m.Contributes.Actions {
		if !a.WritesCluster() {
			continue
		}
		for _, k := range a.Kinds {
			if k != "*" && !set.Allows(protocol.MethodK8sPatch, k) {
				add(fmt.Sprintf("contributes.actions[%d]", i), "writes %s without a k8s:write permission for it", k)
			}
		}
	}
	for i, p := range set.Permissions() {
		if p.Risk() == protocol.RiskDangerous {
			add(fmt.Sprintf("permissions[%d]", i), "%s is dangerous: it is shown in red at install time", p)
		}
	}
	if m.Capabilities().empty() {
		add("contributes", "the plugin contributes nothing")
	}
	return ws
}

// PermissionSet parses the requested permissions.
func (m *Manifest) PermissionSet() (protocol.PermissionSet, error) {
	return protocol.ParsePermissions(m.Permissions)
}

// Entrypoint returns the entrypoint for a platform: the platform-specific
// one if declared, else the default one. ok is false when neither exists.
// The path is relative to the plugin directory.
func (m *Manifest) Entrypoint(goos, goarch string) (path string, ok bool) {
	if p, ok := m.Runtime.Platforms[goos+"/"+goarch]; ok {
		return p, true
	}
	return m.Runtime.Entrypoint, m.Runtime.Entrypoint != ""
}

// CheckVigie reports whether the Vigie version satisfies the manifest's
// "vigie" constraint (always true when the constraint is empty).
func (m *Manifest) CheckVigie(vigieVersion string) (bool, error) {
	return CheckVigieVersion(m.Vigie, vigieVersion)
}

// Action returns the declared action with this ID.
func (m *Manifest) Action(id string) (Action, bool) {
	for _, a := range m.Contributes.Actions {
		if a.ID == id {
			return a, true
		}
	}
	return Action{}, false
}

// Capabilities returns every contribution ID the manifest declares, in the
// shape of an "initialize" result. The host intersects it with what the
// plugin reports.
func (m *Manifest) Capabilities() Capabilities {
	c := m.Contributes
	return Capabilities{
		Columns:           ids(c.Columns, func(x Column) string { return x.ID }),
		Actions:           ids(c.Actions, func(x Action) string { return x.ID }),
		DetailTabs:        ids(c.DetailTabs, func(x DetailTab) string { return x.ID }),
		Rules:             ids(c.Rules, func(x Rule) string { return x.ID }),
		FindingsProviders: ids(c.FindingsProviders, func(x FindingsProvider) string { return x.ID }),
		ProblemDetectors:  ids(c.ProblemDetectors, func(x ProblemDetector) string { return x.ID }),
		Commands:          ids(c.Commands, func(x Command) string { return x.ID }),
		Views:             ids(c.Views, func(x View) string { return x.ID }),
		StatusSegments:    ids(c.StatusSegments, func(x StatusSegment) string { return x.ID }),
	}
}

// Capabilities is [protocol.Capabilities] with set operations.
type Capabilities protocol.Capabilities

func (c Capabilities) empty() bool {
	return len(c.Columns)+len(c.Actions)+len(c.DetailTabs)+len(c.Rules)+len(c.FindingsProviders)+len(c.ProblemDetectors)+
		len(c.Commands)+len(c.Views)+len(c.StatusSegments) == 0
}

// Intersect keeps the IDs present in both c (the manifest) and reported
// (the plugin's "initialize" result), and returns the IDs the plugin
// reported but the manifest does not declare (to be logged and ignored).
func (c Capabilities) Intersect(reported protocol.Capabilities) (effective protocol.Capabilities, undeclared []string) {
	inter := func(section string, declared, got []string) []string {
		var out []string
		for _, id := range got {
			if slices.Contains(declared, id) {
				if !slices.Contains(out, id) {
					out = append(out, id)
				}
			} else {
				undeclared = append(undeclared, section+"/"+id)
			}
		}
		return out
	}
	effective = protocol.Capabilities{
		Columns:           inter("columns", c.Columns, reported.Columns),
		Actions:           inter("actions", c.Actions, reported.Actions),
		DetailTabs:        inter("detailTabs", c.DetailTabs, reported.DetailTabs),
		Rules:             inter("rules", c.Rules, reported.Rules),
		FindingsProviders: inter("findingsProviders", c.FindingsProviders, reported.FindingsProviders),
		ProblemDetectors:  inter("problemDetectors", c.ProblemDetectors, reported.ProblemDetectors),
		Commands:          inter("commands", c.Commands, reported.Commands),
		Views:             inter("views", c.Views, reported.Views),
		StatusSegments:    inter("statusSegments", c.StatusSegments, reported.StatusSegments),
		ContextChanged:    reported.ContextChanged,
	}
	return effective, undeclared
}

// IsValidationError reports whether err is (or wraps) a [*ValidationError].
func IsValidationError(err error) bool {
	var v *ValidationError
	return errors.As(err, &v)
}
