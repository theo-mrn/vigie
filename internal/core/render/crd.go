package render

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/jsonpath"
)

// PrinterColumn mirrors a CRD's additionalPrinterColumns entry
// (apiextensions.k8s.io/v1 CustomResourceColumnDefinition).
type PrinterColumn struct {
	Name        string
	Type        string // integer, number, string, boolean, date
	Format      string
	Description string
	JSONPath    string // ".status.phase"
	Priority    int32  // > 0: only in wide mode
}

const creationTimestampPath = ".metadata.creationTimestamp"

// crdColumn is a printer column ready to evaluate.
type crdColumn struct {
	def PrinterColumn
	// paths holds parsed *jsonpath.JSONPath values: a JSONPath keeps
	// evaluation state, so each goroutine takes its own from the pool.
	paths *sync.Pool // nil when the JSONPath does not parse
	// statusLike columns get a health from their value (READY, STATUS…).
	statusLike bool
}

// crdRenderer renders custom resources from their printer columns, like the
// API server's table convertor used by `kubectl get`.
type crdRenderer struct {
	columns []Column // NAME, printer columns, AGE
	defs    []crdColumn
	ageIdx  int // index in columns of the AGE column appended by us, -1 if none
}

// NewCRDRenderer builds a renderer for a custom resource from its printer
// columns, giving the same columns as `kubectl get`. Objects are
// *unstructured.Unstructured. With no printer column it shows NAME and AGE.
//
// NAME always comes first; AGE is appended last unless a column already
// shows .metadata.creationTimestamp (that column is then a ColumnAge).
// Columns with Priority > 0 are Wide. A column whose JSONPath does not parse
// renders empty cells instead of failing the whole renderer.
func NewCRDRenderer(columns []PrinterColumn) Renderer {
	r := &crdRenderer{
		columns: make([]Column, 0, len(columns)+2),
		defs:    make([]crdColumn, 0, len(columns)),
		ageIdx:  -1,
	}
	used := map[string]bool{"name": true}
	r.columns = append(r.columns, nameColumn())
	hasAge := false
	for _, pc := range columns {
		c := Column{Title: strings.ToUpper(pc.Name), MinWidth: max(len(pc.Name), 5), Flex: 1, Wide: pc.Priority > 0}
		switch pc.Type {
		case "integer", "number":
			c.Align, c.Flex = AlignRight, 0
		case "date":
			c.Align, c.Flex = AlignRight, 0
			if strings.TrimSpace(pc.JSONPath) == creationTimestampPath && !hasAge {
				c.Type = ColumnAge
				hasAge = true
			}
		}
		c.ID = uniqueID(columnID(pc.Name), used)
		r.columns = append(r.columns, c)
		r.defs = append(r.defs, crdColumn{def: pc, paths: newPathPool(pc.Name, pc.JSONPath), statusLike: isStatusLike(c.Title)})
	}
	if !hasAge {
		age := ageColumn()
		age.ID = uniqueID("age", used)
		r.ageIdx = len(r.columns)
		r.columns = append(r.columns, age)
	}
	return r
}

func columnID(name string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '.', c == '_':
			b.WriteRune(c)
		default:
			b.WriteByte('-')
		}
	}
	if b.Len() == 0 {
		return "column"
	}
	return b.String()
}

func uniqueID(id string, used map[string]bool) string {
	out := id
	for n := 2; used[out]; n++ {
		out = id + "-" + strconv.Itoa(n)
	}
	used[out] = true
	return out
}

func isStatusLike(title string) bool {
	switch title {
	case "READY", "STATUS", "PHASE", "STATE", "HEALTH", "SYNCED", "AVAILABLE", "SYNC STATUS",
		"HEALTH STATUS", "HEALTHY", "CONDITION", "RESULT":
		return true
	}
	return false
}

// newPathPool validates the JSONPath once and returns a pool of parsed
// copies, or nil when it does not parse.
func newPathPool(name, path string) *sync.Pool {
	tmpl := "{" + strings.TrimSpace(path) + "}"
	parse := func() *jsonpath.JSONPath {
		j := jsonpath.New(name).AllowMissingKeys(true)
		if err := j.Parse(tmpl); err != nil {
			return nil
		}
		return j
	}
	if parse() == nil {
		return nil
	}
	return &sync.Pool{New: func() any { return parse() }}
}

// Columns implements Renderer.
func (r *crdRenderer) Columns() []Column {
	out := make([]Column, len(r.columns))
	copy(out, r.columns)
	return out
}

// Row implements Renderer.
func (r *crdRenderer) Row(obj runtime.Object, now time.Time) Row {
	content, ok := unstructuredContent(obj)
	m, okm := accessor(obj)
	if !ok || !okm {
		return fallbackRow(obj, r.columns, now)
	}
	row := baseRow(m, len(r.columns))
	row.Cells = append(row.Cells, Text(m.GetName()))
	for i := range r.defs {
		row.Cells = append(row.Cells, r.defs[i].cell(content, now))
	}
	if r.ageIdx >= 0 {
		row.Cells = append(row.Cells, ageCell(row.Created, now))
	}
	row.Health = unstructuredHealth(content)
	return row
}

// value evaluates the column; ok is false when the path finds nothing.
func (c *crdColumn) value(content map[string]any) (any, bool) {
	if c.paths == nil {
		return nil, false
	}
	j, _ := c.paths.Get().(*jsonpath.JSONPath)
	if j == nil {
		return nil, false
	}
	defer c.paths.Put(j)
	results, err := j.FindResults(content)
	if err != nil || len(results) == 0 || len(results[0]) == 0 {
		return nil, false
	}
	v := results[0][0]
	if !v.IsValid() || !v.CanInterface() {
		return nil, false
	}
	return v.Interface(), true
}

// text formats the column value like the API server table convertor and
// kubectl: dates are absolute here (asAge=false) or ages.
func (c *crdColumn) text(content map[string]any, now time.Time, asAge bool) string {
	v, ok := c.value(content)
	if !ok || v == nil {
		return ""
	}
	switch c.def.Type {
	case "integer":
		switch t := v.(type) {
		case int64:
			return strconv.FormatInt(t, 10)
		case int:
			return strconv.Itoa(t)
		case int32:
			return strconv.FormatInt(int64(t), 10)
		case float64:
			return strconv.FormatInt(int64(t), 10)
		case json.Number:
			if i, err := t.Int64(); err == nil {
				return strconv.FormatInt(i, 10)
			}
		}
		return ""
	case "number":
		switch t := v.(type) {
		case int64:
			return strconv.FormatFloat(float64(t), 'g', -1, 64)
		case int:
			return strconv.FormatFloat(float64(t), 'g', -1, 64)
		case float64:
			return strconv.FormatFloat(t, 'g', -1, 64)
		case json.Number:
			if f, err := t.Float64(); err == nil {
				return strconv.FormatFloat(f, 'g', -1, 64)
			}
		}
		return ""
	case "boolean":
		if b, ok := v.(bool); ok {
			return strconv.FormatBool(b)
		}
		return ""
	case "date":
		s, ok := v.(string)
		if !ok {
			return ""
		}
		var ts metav1.Time
		if err := ts.UnmarshalQueryParameter(s); err != nil {
			return "<invalid>"
		}
		if !asAge {
			return formatTime(ts.Time)
		}
		return FormatAge(ts.Time, now)
	default: // "string" and unknown types: jsonpath text output
		if s, ok := v.(string); ok {
			return s
		}
		j, _ := c.paths.Get().(*jsonpath.JSONPath)
		if j == nil {
			return ""
		}
		defer c.paths.Put(j)
		var b strings.Builder
		if err := j.PrintResults(&b, []reflect.Value{reflect.ValueOf(v)}); err != nil {
			return ""
		}
		return b.String()
	}
}

func (c *crdColumn) cell(content map[string]any, now time.Time) Cell {
	cell := Cell{Text: c.text(content, now, true)}
	if c.def.Type == "date" {
		// Time-relative (ADR 0004): the age is recomputed at display time.
		if t, ok := c.date(content); ok {
			cell.Time = t
		}
	}
	if c.statusLike {
		cell.Health = phaseHealth(cell.Text)
	}
	return cell
}

// date parses a "date" column value; ok is false when absent or invalid.
func (c *crdColumn) date(content map[string]any) (time.Time, bool) {
	v, ok := c.value(content)
	if !ok {
		return time.Time{}, false
	}
	s, ok := v.(string)
	if !ok {
		return time.Time{}, false
	}
	var ts metav1.Time
	if err := ts.UnmarshalQueryParameter(s); err != nil || ts.IsZero() {
		return time.Time{}, false
	}
	return ts.Time, true
}

// Details implements Renderer: metadata, printer column values, status.
func (r *crdRenderer) Details(obj runtime.Object) Details {
	d := genericDetails(obj)
	content, ok := unstructuredContent(obj)
	if !ok || len(r.defs) == 0 {
		return d
	}
	var f fields
	for i := range r.defs {
		c := &r.defs[i]
		v := c.text(content, time.Time{}, false)
		fl := Field{Key: c.def.Name, Value: v}
		if c.statusLike {
			fl.Health = phaseHealth(v)
		}
		if v != "" {
			f.addField(fl)
		}
	}
	if len(f) == 0 {
		return d
	}
	// Columns go right after Metadata/Labels/Annotations.
	at := 0
	for at < len(d.Sections) && isMetaSection(d.Sections[at].Title) {
		at++
	}
	secs := make([]Section, 0, len(d.Sections)+1)
	secs = append(secs, d.Sections[:at]...)
	secs = append(secs, Section{Title: "Columns", Fields: f})
	secs = append(secs, d.Sections[at:]...)
	return Details{Sections: secs}
}

func isMetaSection(t string) bool { return t == "Metadata" || t == "Labels" || t == "Annotations" }

// unstructuredContent returns the object as a JSON-like map, converting typed
// objects when needed.
func unstructuredContent(obj runtime.Object) (map[string]any, bool) {
	if obj == nil {
		return nil, false
	}
	if u, ok := obj.(runtime.Unstructured); ok {
		return u.UnstructuredContent(), true
	}
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, false
	}
	return m, true
}

// unstructuredHealth is the health heuristic for objects without a dedicated
// renderer: a Ready (or Available) condition, then status.health.status
// (Argo CD style), then status.phase.
func unstructuredHealth(obj map[string]any) Health {
	if ts, found, _ := unstructured.NestedString(obj, "metadata", "deletionTimestamp"); found && ts != "" {
		return HealthWarn
	}
	conds, _, _ := unstructured.NestedSlice(obj, "status", "conditions")
	for _, want := range [...]string{"Ready", "Available"} {
		for _, c := range conds {
			cm, ok := c.(map[string]any)
			if !ok || cm["type"] != want {
				continue
			}
			switch cm["status"] {
			case "True":
				return HealthOK
			case "False":
				return HealthBad
			default:
				return HealthWarn
			}
		}
	}
	if s, found, _ := unstructured.NestedString(obj, "status", "health", "status"); found && s != "" {
		if h := phaseHealth(s); h != HealthUnknown {
			return h
		}
	}
	if p, found, _ := unstructured.NestedString(obj, "status", "phase"); found {
		return phaseHealth(p)
	}
	return HealthUnknown
}

// phaseHealth classifies common phase/status words used by operators.
func phaseHealth(s string) Health {
	switch strings.ToLower(s) {
	case "running", "active", "bound", "ready", "healthy", "available", "true", "synced",
		"established", "deployed", "ok", "success", "valid", "issued", "online", "up":
		return HealthOK
	case "succeeded", "completed", "complete", "done", "finished":
		return HealthDone
	case "pending", "progressing", "provisioning", "creating", "terminating", "unknown",
		"waiting", "updating", "reconciling", "initializing", "outofsync", "suspended",
		"missing", "deleting", "starting", "scaling", "in progress", "inprogress":
		return HealthWarn
	case "failed", "error", "degraded", "crashloopbackoff", "false", "invalid", "unhealthy",
		"lost", "rejected", "errored", "failure", "down", "offline":
		return HealthBad
	}
	return HealthUnknown
}

// unstructuredStatusSections lists scalar spec and status fields and status
// conditions of an unstructured object.
func unstructuredStatusSections(obj map[string]any) []Section {
	var out []Section
	if spec, ok := obj["spec"].(map[string]any); ok {
		if f := scalarFields(spec); len(f) > 0 {
			out = append(out, Section{Title: "Spec", Fields: f})
		}
	}
	status, ok := obj["status"].(map[string]any)
	if !ok {
		return out
	}
	f := scalarFields(status)
	if hs, found, _ := unstructured.NestedString(status, "health", "status"); found {
		f = append(f, Field{Key: "health.status", Value: hs, Health: phaseHealth(hs)})
	}
	if ss, found, _ := unstructured.NestedString(status, "sync", "status"); found {
		f = append(f, Field{Key: "sync.status", Value: ss, Health: phaseHealth(ss)})
	}
	if len(f) > 0 {
		out = append(out, Section{Title: "Status", Fields: f})
	}
	list, _ := status["conditions"].([]any)
	conds := make([]cond, 0, len(list))
	for _, c := range list {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		str := func(k string) string { s, _ := cm[k].(string); return s }
		if str("type") == "" {
			continue
		}
		conds = append(conds, cond{str("type"), str("status"), str("reason"), str("message")})
	}
	if s := conditionsSection(conds); len(s.Fields) > 0 {
		out = append(out, s)
	}
	return out
}

// scalarFields lists the top-level scalar values of a map, sorted by key.
func scalarFields(m map[string]any) fields {
	var f fields
	for _, k := range sortedKeys(m) {
		var v string
		switch t := m[k].(type) {
		case string:
			v = t
		case bool:
			v = strconv.FormatBool(t)
		case int64:
			v = strconv.FormatInt(t, 10)
		case float64:
			v = strconv.FormatFloat(t, 'g', -1, 64)
		case int:
			v = strconv.Itoa(t)
		default:
			continue
		}
		fl := Field{Key: k, Value: v}
		if k == "phase" || k == "state" || k == "status" {
			fl.Health = phaseHealth(v)
		}
		if v != "" {
			f.addField(fl)
		}
	}
	return f
}

// PrinterColumnsFromCRD reads the additionalPrinterColumns of one version of
// a CustomResourceDefinition given as an unstructured object (what the
// dynamic client returns). An empty version selects the storage version.
// It returns nil when the version is unknown or has no printer column.
func PrinterColumnsFromCRD(crd map[string]any, version string) []PrinterColumn {
	versions, _, _ := unstructured.NestedSlice(crd, "spec", "versions")
	for _, v := range versions {
		vm, ok := v.(map[string]any)
		if !ok {
			continue
		}
		name, _ := vm["name"].(string)
		storage, _ := vm["storage"].(bool)
		if (version != "" && name != version) || (version == "" && !storage) {
			continue
		}
		cols, _ := vm["additionalPrinterColumns"].([]any)
		out := make([]PrinterColumn, 0, len(cols))
		for _, c := range cols {
			cm, ok := c.(map[string]any)
			if !ok {
				continue
			}
			pc := PrinterColumn{}
			pc.Name, _ = cm["name"].(string)
			pc.Type, _ = cm["type"].(string)
			pc.Format, _ = cm["format"].(string)
			pc.Description, _ = cm["description"].(string)
			pc.JSONPath, _ = cm["jsonPath"].(string)
			if p, ok := cm["priority"].(int64); ok && p > 0 && p <= 1<<30 {
				pc.Priority = int32(p)
			}
			if pc.Name != "" && pc.JSONPath != "" {
				out = append(out, pc)
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	return nil
}
