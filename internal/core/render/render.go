// Package render turns Kubernetes objects into display data.
//
// Renderers are pure functions (object → Row / Details): no I/O, no clock
// except the `now` they are given, no styling. They describe meaning with
// semantic attributes (Health, Attr); the UI picks colors from its theme
// (ARCHITECTURE.md §5.4 and §9.11 #4).
package render

import (
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Health is the semantic state of a row or a cell.
// Color is never the only signal: the status is always written as text too.
type Health int

const (
	HealthUnknown Health = iota // no opinion: default text color
	HealthOK                    // green: Running, Ready, Bound…
	HealthWarn                  // yellow: transient (Pending, ContainerCreating, progressing)
	HealthBad                   // red: CrashLoopBackOff, Failed, NotReady…
	HealthDone                  // grey: Completed, Succeeded
)

// String implements fmt.Stringer ("ok", "warn", "bad", "done", "unknown"),
// the same words plugins use on the wire.
func (h Health) String() string {
	switch h {
	case HealthOK:
		return "ok"
	case HealthWarn:
		return "warn"
	case HealthBad:
		return "bad"
	case HealthDone:
		return "done"
	default:
		return "unknown"
	}
}

// ParseHealth is the inverse of Health.String; unknown words give HealthUnknown.
func ParseHealth(s string) Health {
	switch s {
	case "ok":
		return HealthOK
	case "warn":
		return HealthWarn
	case "bad":
		return HealthBad
	case "done":
		return HealthDone
	default:
		return HealthUnknown
	}
}

// Attr is a set of semantic text attributes, combined with |.
type Attr uint8

const (
	AttrEmphasis Attr = 1 << iota // stands out (bold)
	AttrMuted                     // secondary information (dim)
	AttrCode                      // literal value: image, IP, selector
)

// Has reports whether every attribute in a is set.
func (s Attr) Has(a Attr) bool { return s&a == a }

// Cell is one value of a row.
type Cell struct {
	Text   string
	Health Health
	Attr   Attr
	// Pending marks an asynchronous value not computed yet (plugin column):
	// the table shows a placeholder and never blocks (§9.11 #3).
	Pending bool
	// Time, when non-zero, makes the cell time-relative: the table re-renders
	// it at display time (visible rows only) by replacing "{age}" in Template
	// with FormatAge(Time, now). Text still holds the value rendered at
	// render time (filtering, fallback). See ADR 0004.
	Time time.Time
	// Template is the display pattern of a time-relative cell, e.g.
	// "14 ({age} ago)"; "" means "{age}".
	Template string
}

// AgePlaceholder is replaced by the formatted age in Cell.Template.
const AgePlaceholder = "{age}"

// Text is a shorthand for a plain cell.
func Text(s string) Cell { return Cell{Text: s} }

// Align is the horizontal alignment of a column.
type Align int

const (
	AlignLeft Align = iota
	AlignRight
)

// ColumnType tells the table how to compute a cell at display time.
type ColumnType int

const (
	// ColumnText cells are displayed as rendered.
	ColumnText ColumnType = iota
	// ColumnAge cells are recomputed from Row.Created at display time, so the
	// one-second tick only re-formats visible rows instead of re-rendering
	// every object.
	ColumnAge
)

// Column describes one column of a list.
type Column struct {
	ID       string // stable: "name", "status", "argo.sync"
	Title    string // "NAME", "STATUS"
	MinWidth int
	Flex     int  // share of the remaining width; 0 = fixed at MinWidth
	Wide     bool // only shown in wide mode
	Align    Align
	Type     ColumnType
	Source   contrib.Source
}

// Row is one object, ready for display.
type Row struct {
	UID             types.UID
	Namespace       string
	Name            string
	ResourceVersion string
	Created         time.Time
	Labels          map[string]string // for the l:key=value filter
	Cells           []Cell            // one per Column, same order
	Health          Health            // overall health of the row
}

// Ref returns a reference to the row's object for the given kind.
func (r Row) Ref(k resource.Kind) resource.Ref {
	return resource.Ref{Kind: k.ID(), Namespace: r.Namespace, Name: r.Name, UID: r.UID}
}

// Details is the content of the right-hand panel for one object.
type Details struct {
	Sections []Section
	// RefreshAfter > 0 asks to render again after that delay while shown.
	RefreshAfter time.Duration
}

// Section is a titled group of fields ("Metadata", "Containers", "Conditions").
type Section struct {
	Title  string
	Fields []Field
}

// Field is one key/value line of a section.
type Field struct {
	Key    string
	Value  string
	Health Health
	Attr   Attr
	// Link optionally points at a related object the UI can navigate to
	// (a pod's ServiceAccount, owner, node…). RBAC users and groups use the
	// pseudo-kinds resource.SubjectUser / resource.SubjectGroup.
	Link *resource.Ref
	// SecretKey marks a masked Secret value: Key is the data key, which the
	// UI may reveal or copy on explicit request (§7.4).
	SecretKey bool
}

// Renderer turns objects of one kind into display data.
type Renderer interface {
	Columns() []Column
	Row(obj runtime.Object, now time.Time) Row
	Details(obj runtime.Object) Details
}

// Registry maps kinds to renderers. Kinds without a dedicated renderer get
// the generic one (CRDs: additionalPrinterColumns).
type Registry interface {
	For(k resource.Kind) Renderer
	Register(kindID string, r Renderer)
	// HasDedicated reports whether kindID has a built-in dedicated renderer
	// (distinct from dynamically registered CRD printer-column renderers).
	HasDedicated(kindID string) bool
}
