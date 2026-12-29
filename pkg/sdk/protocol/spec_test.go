package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The specification, docs/plugin-protocol.md, is checked against this
// package: its method table must equal Methods(), and every JSON example
// marked <!-- params: m --> or <!-- result: m --> must decode into the Go
// type of that method without unknown fields.

const specPath = "../../../docs/plugin-protocol.md"

func readSpec(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSpecMethodTable(t *testing.T) {
	spec := readSpec(t)
	begin := strings.Index(spec, "<!-- methods:begin -->")
	end := strings.Index(spec, "<!-- methods:end -->")
	if begin < 0 || end < begin {
		t.Fatal("method table markers not found")
	}
	var rows [][]string
	for _, line := range strings.Split(spec[begin:end], "\n") {
		if !strings.HasPrefix(line, "| ") || strings.HasPrefix(line, "| Direction") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "| "), " | ")
		if len(cells) != 5 {
			t.Fatalf("malformed row %q", line)
		}
		rows = append(rows, cells)
	}
	methods := Methods()
	if len(rows) != len(methods) {
		t.Fatalf("spec lists %d methods, the code %d", len(rows), len(methods))
	}
	dirs := map[string]Direction{"host → plugin": HostToPlugin, "plugin → host": PluginToHost, "both": BothWays}
	for i, m := range methods {
		r := rows[i]
		name := strings.Trim(r[1], "`")
		if name != m.Name {
			t.Errorf("row %d: spec has %q, code has %q (same order expected)", i, name, m.Name)
			continue
		}
		if d, ok := dirs[r[0]]; !ok || d != m.Direction {
			t.Errorf("%s: direction %q", m.Name, r[0])
		}
		if kind := map[bool]string{true: "notification", false: "request"}[m.Notification]; r[2] != kind {
			t.Errorf("%s: kind %q, want %q", m.Name, r[2], kind)
		}
		perm := strings.Trim(r[3], "`")
		if perm == "—" {
			perm = ""
		}
		if perm != m.Permission {
			t.Errorf("%s: permission %q, code %q", m.Name, perm, m.Permission)
		}
		work, wait, err := parseSpecTimeout(r[4])
		if err != nil {
			t.Errorf("%s: %v", m.Name, err)
		} else if work != m.Timeout || wait != m.UserWait {
			t.Errorf("%s: timeout %v + %v, code %v + %v", m.Name, work, wait, m.Timeout, m.UserWait)
		}
	}
}

// parseSpecTimeout parses "500 ms", "60 s + 5 min" or "—".
func parseSpecTimeout(s string) (work, wait time.Duration, err error) {
	if s == "—" {
		return 0, 0, nil
	}
	parts := strings.Split(s, " + ")
	if len(parts) > 2 {
		return 0, 0, fmt.Errorf("bad timeout %q", s)
	}
	var out [2]time.Duration
	for i, p := range parts {
		num, unit, ok := strings.Cut(p, " ")
		n, convErr := strconv.Atoi(num)
		if !ok || convErr != nil {
			return 0, 0, fmt.Errorf("bad timeout %q", s)
		}
		switch unit {
		case "ms":
			out[i] = time.Duration(n) * time.Millisecond
		case "s":
			out[i] = time.Duration(n) * time.Second
		case "min":
			out[i] = time.Duration(n) * time.Minute
		default:
			return 0, 0, fmt.Errorf("bad unit in %q", s)
		}
	}
	return out[0], out[1], nil
}

// specTypes maps each method to the Go types of its params and result
// (nil: none).
var specTypes = map[string][2]any{
	MethodInitialize:       {&InitializeParams{}, &InitializeResult{}},
	MethodCancelRequest:    {&CancelParams{}, nil},
	MethodColumnsCompute:   {&ColumnsComputeParams{}, &ColumnsComputeResult{}},
	MethodDetailsRender:    {&DetailsRenderParams{}, &Details{}},
	MethodActionPreview:    {&ActionParams{}, &Preview{}},
	MethodActionRun:        {&ActionParams{}, &RunResult{}},
	MethodCommandRun:       {&CommandRunParams{}, &RunResult{}},
	MethodSecurityCheck:    {&SecurityCheckParams{}, &FindingsResult{}},
	MethodSecurityFindings: {&SecurityFindingsParams{}, &FindingsResult{}},
	MethodProblemsDetect:   {&ProblemsDetectParams{}, &ProblemsDetectResult{}},
	MethodViewRows:         {&ViewRowsParams{}, &ViewRowsResult{}},
	MethodStatusRender:     {&StatusRenderParams{}, &StatusRenderResult{}},
	MethodContextChanged:   {&ContextChangedParams{}, nil},
	MethodK8sChanged:       {&K8sChangedParams{}, nil},
	MethodK8sList:          {&K8sListParams{}, &K8sListResult{}},
	MethodK8sGet:           {&K8sGetParams{}, &K8sGetResult{}},
	MethodK8sWatch:         {&K8sWatchParams{}, &K8sWatchResult{}},
	MethodK8sUnwatch:       {&K8sUnwatchParams{}, nil},
	MethodK8sApply:         {&K8sApplyParams{}, &WriteResult{}},
	MethodK8sPatch:         {&K8sPatchParams{}, &WriteResult{}},
	MethodK8sDelete:        {&K8sDeleteParams{}, &WriteResult{}},
	MethodK8sExec:          {&K8sExecParams{}, &K8sExecResult{}},
	MethodK8sLogs:          {&K8sLogsParams{}, &K8sLogsResult{}},
	MethodK8sProxy:         {&K8sProxyParams{}, &K8sProxyResult{}},
	MethodUINotify:         {&UINotifyParams{}, nil},
	MethodUIConfirm:        {&UIConfirmParams{}, &UIConfirmResult{}},
	MethodUIOpenURL:        {&UIOpenURLParams{}, nil},
	MethodNetFetch:         {&NetFetchParams{}, &NetFetchResult{}},
	MethodSigstoreVerify:   {&SigstoreVerifyParams{}, &SigstoreVerifyResult{}},
	MethodClipboardWrite:   {&ClipboardWriteParams{}, nil},
	MethodStorageGet:       {&StorageGetParams{}, &StorageGetResult{}},
	MethodStorageSet:       {&StorageSetParams{}, nil},
	MethodStorageDelete:    {&StorageDeleteParams{}, nil},
}

var exampleRE = regexp.MustCompile("(?s)<!-- (params|result): ([^ ]+) -->\n```json\n(.*?)\n```")

func TestSpecExamples(t *testing.T) {
	spec := readSpec(t)
	matches := exampleRE.FindAllStringSubmatch(spec, -1)
	if len(matches) < 40 {
		t.Fatalf("only %d examples found", len(matches))
	}
	seen := map[string]bool{}
	for _, m := range matches {
		which, method, body := m[1], m[2], m[3]
		seen[which+":"+method] = true
		types, ok := specTypes[method]
		if !ok {
			t.Errorf("example for unknown method %q", method)
			continue
		}
		target := types[0]
		if which == "result" {
			target = types[1]
		}
		if target == nil {
			t.Errorf("%s %s: the method has no %s", which, method, which)
			continue
		}
		dec := json.NewDecoder(bytes.NewReader([]byte(body)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(target); err != nil {
			t.Errorf("%s %s: %v", which, method, err)
			continue
		}
		if v, ok := target.(interface{ Validate() error }); ok {
			if err := v.Validate(); err != nil {
				t.Errorf("%s %s: invalid: %v", which, method, err)
			}
		}
		checkRendering(t, which+" "+method, target)
		checkPermissions(t, which+" "+method, target)
	}
	// Every method with params has a params example, every method with a
	// non-null result a result example.
	for _, m := range Methods() {
		types, ok := specTypes[m.Name]
		if !ok {
			continue // lifecycle methods without payload
		}
		if types[0] != nil && !seen["params:"+m.Name] {
			// Methods sharing a result type are documented once.
			t.Errorf("no params example for %s", m.Name)
		}
		if types[1] != nil && !seen["result:"+m.Name] && !sharesResultExample(m.Name, seen) {
			t.Errorf("no result example for %s", m.Name)
		}
	}
	for name := range specTypes {
		if _, ok := Lookup(name); !ok {
			t.Errorf("specTypes lists unknown method %s", name)
		}
	}
}

// k8s/apply and k8s/delete share k8s/patch's documented WriteResult.
func sharesResultExample(method string, seen map[string]bool) bool {
	return slices.Contains([]string{MethodK8sApply, MethodK8sDelete}, method) && seen["result:"+MethodK8sPatch]
}

// checkRendering validates the cells embedded in results.
func checkRendering(t *testing.T, where string, v any) {
	t.Helper()
	var cells []Cell
	switch r := v.(type) {
	case *ColumnsComputeResult:
		for _, c := range r.Values {
			cells = append(cells, c)
		}
	case *ViewRowsResult:
		for _, row := range r.Rows {
			if err := row.Validate(); err != nil {
				t.Errorf("%s: %v", where, err)
			}
		}
	case *StatusRenderResult:
		cells = append(cells, r.Cell)
	case *ProblemsDetectResult:
		for _, p := range r.Problems {
			if err := p.Validate(); err != nil {
				t.Errorf("%s: %v", where, err)
			}
		}
	case *FindingsResult:
		for _, f := range r.Findings {
			if err := f.Validate(); err != nil {
				t.Errorf("%s: %v", where, err)
			}
		}
	}
	for _, c := range cells {
		if err := c.Validate(); err != nil {
			t.Errorf("%s: %v", where, err)
		}
	}
}

func checkPermissions(t *testing.T, where string, v any) {
	t.Helper()
	if p, ok := v.(*InitializeParams); ok {
		if _, err := ParsePermissions(p.GrantedPermissions); err != nil {
			t.Errorf("%s: %v", where, err)
		}
	}
}

func TestSpecErrorCodes(t *testing.T) {
	spec := readSpec(t)
	for _, c := range Codes() {
		row := fmt.Sprintf("| %d ", int(c))
		name := fmt.Sprintf("`%s`", c)
		i := strings.Index(spec, row)
		if i < 0 || !strings.Contains(spec[i:i+64], name) {
			t.Errorf("error code %d %s is not documented as %q", c, name, row+"| "+name)
		}
	}
}

func TestSpecConstants(t *testing.T) {
	spec := readSpec(t)
	for _, want := range []string{
		"version 1**", fmt.Sprintf("%d bytes", MaxHeaderSize), "4 194 304 bytes",
		"\"" + MaskedValue + "\"", LastAppliedAnnotation, StorageKeyPattern,
		"`" + AgePlaceholder + "`",
	} {
		if !strings.Contains(spec, want) {
			t.Errorf("spec does not mention %q", want)
		}
	}
	if DefaultMaxMessageSize != 4194304 || ProtocolVersion != 1 {
		t.Error("update the spec")
	}
}
