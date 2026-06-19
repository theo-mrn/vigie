package render

import (
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// none is what kubectl prints for an empty value.
const none = "<none>"

// lastApplied is the client-side apply annotation: huge, redundant with the
// object itself, and it holds Secret values in clear text.
const lastApplied = "kubectl.kubernetes.io/last-applied-configuration"

// asTyped returns obj as a *T. Typed objects are returned as is; unstructured
// objects (dynamic informers, plugins) are converted. ok is false when obj is
// neither.
func asTyped[T any](obj runtime.Object) (*T, bool) {
	if t, ok := any(obj).(*T); ok && t != nil {
		return t, true
	}
	u, ok := obj.(runtime.Unstructured)
	if !ok || u == nil {
		return nil, false
	}
	t := new(T)
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.UnstructuredContent(), t); err != nil {
		return nil, false
	}
	return t, true
}

// --- Columns -----------------------------------------------------------------

func column(id, title string, minWidth, flex int) Column {
	return Column{ID: id, Title: title, MinWidth: minWidth, Flex: flex, Source: contrib.Builtin}
}

// numColumn is a right-aligned fixed-width column (counts, ratios).
func numColumn(id, title string, minWidth int) Column {
	c := column(id, title, minWidth, 0)
	c.Align = AlignRight
	return c
}

func wideColumn(c Column) Column {
	c.Wide = true
	return c
}

func nameColumn() Column { return column("name", "NAME", 20, 3) }

func ageColumn() Column {
	c := numColumn("age", "AGE", 5)
	c.Type = ColumnAge
	return c
}

// sinceColumn is an age-like column computed from another timestamp than the
// creation time (LAST SEEN, LAST SCHEDULE): it is rendered as text.
func sinceColumn(id, title string) Column { return numColumn(id, title, 6) }

func containersColumns() []Column {
	return []Column{
		wideColumn(column("containers", "CONTAINERS", 10, 1)),
		wideColumn(column("images", "IMAGES", 15, 2)),
	}
}

func selectorColumn() Column { return wideColumn(column("selector", "SELECTOR", 15, 2)) }

// --- Cells -------------------------------------------------------------------

// noneCell is the muted "<none>" placeholder.
func noneCell() Cell { return Cell{Text: none, Attr: AttrMuted} }

// textOrNone returns a plain cell, or the "<none>" placeholder for "".
func textOrNone(s string) Cell {
	if s == "" {
		return noneCell()
	}
	return Cell{Text: s}
}

// codeCell marks a literal value (IP, image, selector); "<none>" stays muted.
func codeCell(s string) Cell {
	if s == "" || s == none {
		return noneCell()
	}
	return Cell{Text: s, Attr: AttrCode}
}

func intCell(i int) Cell { return Cell{Text: strconv.Itoa(i)} }

func int32Cell(i int32) Cell { return Cell{Text: strconv.FormatInt(int64(i), 10)} }

func ageCell(t, now time.Time) Cell { return Cell{Text: FormatAge(t, now)} }

// sinceCell formats an optional timestamp as an age, "<none>" when unset.
// The cell is time-relative (ADR 0004): the table keeps it fresh.
func sinceCell(t *metav1.Time, now time.Time) Cell {
	if t == nil || t.IsZero() {
		return noneCell()
	}
	return timeCell(t.Time, now)
}

// timeCell is a time-relative cell showing the age of t ("{age}").
func timeCell(t, now time.Time) Cell {
	if t.IsZero() {
		return Cell{Text: FormatAge(t, now)}
	}
	return Cell{Text: FormatAge(t, now), Time: t}
}

func ratio(a, b int) string { return strconv.Itoa(a) + "/" + strconv.Itoa(b) }

func ratio32(a, b int32) string {
	return strconv.FormatInt(int64(a), 10) + "/" + strconv.FormatInt(int64(b), 10)
}

func boolText(b bool) string {
	if b {
		return "True"
	}
	return "False"
}

func boolPtrText(b *bool) string {
	if b == nil {
		return "<unset>"
	}
	return boolText(*b)
}

func int32PtrValue(p *int32, def int32) int32 {
	if p == nil {
		return def
	}
	return *p
}

func strPtr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// baseRow fills the identity of a row from object metadata.
func baseRow(m metav1.Object, ncells int) Row {
	return Row{
		UID:             m.GetUID(),
		Namespace:       m.GetNamespace(),
		Name:            m.GetName(),
		ResourceVersion: m.GetResourceVersion(),
		Created:         m.GetCreationTimestamp().Time,
		Labels:          m.GetLabels(),
		Cells:           make([]Cell, 0, ncells),
	}
}

// fallbackRow is used when an object is not of the expected type: identity,
// NAME and AGE when the renderer has them, empty cells elsewhere. It keeps
// the cells/columns invariant so the table never breaks.
func fallbackRow(obj runtime.Object, cols []Column, now time.Time) Row {
	row := Row{Cells: make([]Cell, len(cols))}
	m, ok := accessor(obj)
	if !ok {
		return row
	}
	cells := row.Cells
	row = baseRow(m, 0)
	row.Cells = cells
	for i, c := range cols {
		switch {
		case c.ID == "name":
			row.Cells[i] = Text(m.GetName())
		case c.Type == ColumnAge:
			row.Cells[i] = ageCell(row.Created, now)
		}
	}
	return row
}

// containerNamesImages joins container names and images like kubectl's
// layoutContainerCells.
func containerNamesImages(containers []corev1.Container) (names, images string) {
	var n, i strings.Builder
	for idx := range containers {
		if idx > 0 {
			n.WriteByte(',')
			i.WriteByte(',')
		}
		n.WriteString(containers[idx].Name)
		i.WriteString(containers[idx].Image)
	}
	return n.String(), i.String()
}

func appendContainerCells(cells []Cell, containers []corev1.Container) []Cell {
	names, images := containerNamesImages(containers)
	return append(cells, textOrNone(names), codeCell(images))
}

func selectorCell(sel *metav1.LabelSelector) Cell {
	return codeCell(metav1.FormatLabelSelector(sel))
}

// --- Links -------------------------------------------------------------------

// ref builds a link to a related object.
func ref(kindID, namespace, name string) *resource.Ref {
	if name == "" {
		return nil
	}
	return &resource.Ref{Kind: kindID, Namespace: namespace, Name: name}
}

// kindIDFor maps an apiVersion/kind pair to a kind ID ("ReplicaSet" in
// "apps/v1" → "replicasets.apps"). Well-known kinds come from the resource
// table; others use the usual lower-case plural, which is what discovery
// gives for nearly every CRD.
func kindIDFor(apiVersion, kind string) string {
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		gv = schema.GroupVersion{}
	}
	for _, k := range resource.Builtins() {
		if k.GVK.Kind == kind && k.GVK.Group == gv.Group {
			return k.ID()
		}
	}
	plural := strings.ToLower(resource.Pluralize(kind))
	if gv.Group == "" {
		return plural
	}
	return plural + "." + gv.Group
}

// accessor returns object metadata, for typed and unstructured objects.
func accessor(obj runtime.Object) (metav1.Object, bool) {
	if obj == nil {
		return nil, false
	}
	if m, ok := obj.(metav1.Object); ok {
		return m, true
	}
	if mo, ok := obj.(metav1.ObjectMetaAccessor); ok {
		if m := mo.GetObjectMeta(); m != nil {
			return m, true
		}
	}
	return nil, false
}

// formatTime renders a timestamp for the details panel (no clock: absolute).
func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func formatMetaTime(t *metav1.Time) string {
	if t == nil {
		return ""
	}
	return formatTime(t.Time)
}
