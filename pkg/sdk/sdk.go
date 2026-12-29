// Package sdk is the official Go SDK for writing Vigie plugins.
//
// A plugin is a small program that Vigie starts on demand and talks to over
// JSON-RPC on stdin/stdout (docs/plugin-protocol.md). The SDK hides the
// protocol: register handlers for the contributions declared in your
// vigie-plugin.yaml, then call [Plugin.Serve].
//
//	func main() {
//		p := sdk.New("argo-helper")
//		p.Column("argo.sync", func(ctx sdk.Context, objs []sdk.Object) (map[string]sdk.Cell, error) {
//			out := map[string]sdk.Cell{}
//			for _, o := range objs {
//				status := o.Field("status.sync.status")
//				out[o.UID] = sdk.Cell{Text: status, Health: healthOf(status)}
//			}
//			return out, nil
//		})
//		if err := p.Serve(); err != nil {
//			os.Exit(1)
//		}
//	}
//
// Handlers receive a [Context]: a context.Context cancelled when Vigie
// cancels the request or its deadline expires, which also gives access to
// the host API ([Context.Host]): Kubernetes reads and writes (always
// checked against the permissions the user granted, and, for writes,
// previewed, confirmed and audited by Vigie), notifications, prompts,
// browser, clipboard and private storage.
//
// Rendering is semantic: cells carry text plus a [Health] and [Attr]s, never
// colors or ANSI sequences. Logs go to stderr (Vigie stores them in its log
// file); use [Context.Logger] or [Plugin.Logger].
//
// Test plugins without Vigie with package
// github.com/theo-mrn/vigie/pkg/sdk/sdktest.
package sdk

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// Wire types, re-exported so plugins only import this package.
type (
	// Cell is one value of a column, a view or a status segment.
	Cell = protocol.Cell
	// Health is the semantic state of a cell, field or row.
	Health = protocol.Health
	// Attr is a semantic text attribute.
	Attr = protocol.Attr
	// Details is the content of a detail tab.
	Details = protocol.Details
	// Section is a titled group of a detail tab.
	Section = protocol.Section
	// Field is a key/value line of a section.
	Field = protocol.Field
	// Ref points at a Kubernetes object.
	Ref = protocol.Ref
	// Finding is the result of a security check on one object.
	Finding = protocol.Finding
	// Severity is the severity of a finding.
	Severity = protocol.Severity
	// Problem is an object that needs attention.
	Problem = protocol.Problem
	// ProblemSeverity is the severity of a problem.
	ProblemSeverity = protocol.ProblemSeverity
	// Preview tells the user what an action is about to do.
	Preview = protocol.Preview
	// Result is the outcome of an action or a command.
	Result = protocol.RunResult
	// Row is a row of a plugin view.
	Row = protocol.Row
	// Session describes the active Kubernetes context.
	Session = protocol.SessionInfo
	// Theme describes the user's theme.
	Theme = protocol.ThemeInfo
	// Limits are the limits Vigie enforces on the plugin.
	Limits = protocol.Limits
)

// Health values.
const (
	HealthUnknown = protocol.HealthUnknown
	HealthOK      = protocol.HealthOK
	HealthWarn    = protocol.HealthWarn
	HealthBad     = protocol.HealthBad
	HealthDone    = protocol.HealthDone
)

// Text attributes.
const (
	Emphasis = protocol.AttrEmphasis
	Muted    = protocol.AttrMuted
	Code     = protocol.AttrCode
)

// Severities.
const (
	SeverityInfo     = protocol.SeverityInfo
	SeverityLow      = protocol.SeverityLow
	SeverityMedium   = protocol.SeverityMedium
	SeverityHigh     = protocol.SeverityHigh
	SeverityCritical = protocol.SeverityCritical
)

// Problem severities.
const (
	ProblemWarning  = protocol.ProblemWarning
	ProblemCritical = protocol.ProblemCritical
)

// Handler signatures, one per contribution type.
type (
	// ColumnFunc computes a column's cells for a batch of objects, keyed by
	// object UID. Objects without a cell show an empty cell.
	ColumnFunc func(ctx Context, objs []Object) (map[string]Cell, error)
	// CommandFunc runs a palette command.
	CommandFunc func(ctx Context, inv Invocation) (Result, error)
	// RuleFunc checks a batch of objects. Findings without a RuleID get the
	// rule's ID.
	RuleFunc func(ctx Context, objs []Object) ([]Finding, error)
	// FindingsFunc returns a findings provider's current findings.
	FindingsFunc func(ctx Context, req FindingsRequest) ([]Finding, error)
	// ProblemsFunc returns what a problem detector currently finds.
	ProblemsFunc func(ctx Context, req ProblemsRequest) ([]Problem, error)
	// DetailTabFunc renders a detail tab for one object.
	DetailTabFunc func(ctx Context, obj Object) (Details, error)
	// RowTabFunc renders a detail tab for one row of a plugin view.
	RowTabFunc func(ctx Context, row ViewRow) (Details, error)
	// ViewFunc returns the rows of a plugin view.
	ViewFunc func(ctx Context, req ViewRequest) ([]Row, error)
	// StatusFunc renders a status bar segment; an empty text hides it.
	StatusFunc func(ctx Context) (Cell, error)
	// ContextChangedFunc is told about context and namespace switches.
	ContextChangedFunc func(ctx Context, s Session)
)

// ActionFuncs implements an action.
type ActionFuncs struct {
	// Preview describes what Run will do; Vigie shows it in the
	// confirmation. Optional: without it the confirmation shows the
	// action's title and targets.
	Preview func(ctx Context, t Target) (Preview, error)
	// Run performs the action once the user confirmed it. Writes made
	// through ctx.Host() on the confirmed targets are covered by that
	// confirmation; Vigie confirms other writes separately.
	Run func(ctx Context, t Target) (Result, error)
}

// Target is what an action runs on: objects, or rows of a plugin view.
type Target struct {
	// Kind is the kind ID of the objects ("" for rows whose objects are of
	// several kinds).
	Kind string
	// Objects are the selected objects (one, or several for multi
	// actions). For rows, they are the objects behind the rows that have a
	// Ref: the writes the user's confirmation covers.
	Objects []Object
	// View and Rows are set when the action runs on rows of a view.
	View string
	Rows []Row
	// Params are the values the user entered for the action's params.
	Params map[string]string
}

// Invocation describes where a command was run from.
type Invocation struct {
	// Namespace is the active namespace ("" for all).
	Namespace string
	// Kind is the kind ID of the current list, if any.
	Kind string
	// Selection is the current selection, if any.
	Selection []Object
}

// FindingsRequest is a findings provider's request.
type FindingsRequest struct {
	// Namespace is the active namespace ("" for all).
	Namespace string
}

// ProblemsRequest is a problem detector's request.
type ProblemsRequest struct {
	// Namespace restricts the search ("" for the whole cluster).
	Namespace string
}

// ViewRow is the row of a plugin view a detail tab is shown for.
type ViewRow struct {
	// View is the view ID.
	View string
	// Row is the row as the view returned it.
	Row Row
	// Object is the object behind the row (its Ref), zero when it has
	// none.
	Object Object
}

// ViewRequest is a view's request.
type ViewRequest struct {
	// Namespace is the active namespace ("" for all).
	Namespace string
}

// Plugin is a Vigie plugin under construction: register handlers, then
// call [Plugin.Serve]. Registration methods must be called before Serve.
type Plugin struct {
	name    string
	version string
	log     *slog.Logger

	columns   map[string]columnReg
	actions   map[string]ActionFuncs
	commands  map[string]CommandFunc
	rules     map[string]RuleFunc
	providers map[string]FindingsFunc
	detectors map[string]ProblemsFunc
	tabs      map[string]DetailTabFunc
	rowTabs   map[string]RowTabFunc
	views     map[string]ViewFunc
	segments  map[string]StatusFunc
	onContext []ContextChangedFunc
	regErrs   []error

	host *Host

	mu      sync.Mutex
	serving bool
	state   *session
}

type columnReg struct {
	fn     ColumnFunc
	maxAge time.Duration
}

// Option configures a [Plugin].
type Option func(*Plugin)

// WithVersion sets the version reported to Vigie (informational; the
// manifest's version is authoritative).
func WithVersion(v string) Option { return func(p *Plugin) { p.version = v } }

// WithLogger replaces the default logger (JSON lines on stderr, level
// from the VIGIE_PLUGIN_LOG_LEVEL environment variable).
func WithLogger(l *slog.Logger) Option { return func(p *Plugin) { p.log = l } }

// New returns a plugin named name (the manifest's name).
func New(name string, opts ...Option) *Plugin {
	p := &Plugin{
		name:      name,
		version:   "0.0.0",
		columns:   map[string]columnReg{},
		actions:   map[string]ActionFuncs{},
		commands:  map[string]CommandFunc{},
		rules:     map[string]RuleFunc{},
		providers: map[string]FindingsFunc{},
		detectors: map[string]ProblemsFunc{},
		tabs:      map[string]DetailTabFunc{},
		rowTabs:   map[string]RowTabFunc{},
		views:     map[string]ViewFunc{},
		segments:  map[string]StatusFunc{},
	}
	for _, o := range opts {
		o(p)
	}
	if p.log == nil {
		p.log = defaultLogger()
	}
	p.log = p.log.With("plugin", name)
	p.host = &Host{p: p}
	return p
}

// Name returns the plugin name.
func (p *Plugin) Name() string { return p.name }

// Host returns the host API. Outside of hooks, calls target the active
// Kubernetes context; they fail with [ErrNotServing] when the plugin is not
// connected.
func (p *Plugin) Host() *Host { return p.host }

// Logger returns the plugin's logger (stderr, collected by Vigie).
func (p *Plugin) Logger() *slog.Logger { return p.log }

// ColumnOption configures a column.
type ColumnOption func(*columnReg)

// MaxAge makes Vigie recompute the column's cells after d even if the
// objects did not change: for values that depend on time or on other
// objects. Without it, cells are cached until the object changes.
func MaxAge(d time.Duration) ColumnOption { return func(c *columnReg) { c.maxAge = d } }

// Column registers the handler of a column declared in the manifest.
func (p *Plugin) Column(id string, fn ColumnFunc, opts ...ColumnOption) {
	reg := columnReg{fn: fn}
	for _, o := range opts {
		o(&reg)
	}
	register(p, p.columns, "column", id, fn == nil, reg)
}

// Action registers the handlers of an action declared in the manifest.
func (p *Plugin) Action(id string, fns ActionFuncs) {
	register(p, p.actions, "action", id, fns.Run == nil, fns)
}

// Command registers the handler of a palette command.
func (p *Plugin) Command(id string, fn CommandFunc) {
	register(p, p.commands, "command", id, fn == nil, fn)
}

// Rule registers the handler of a security rule.
func (p *Plugin) Rule(id string, fn RuleFunc) {
	register(p, p.rules, "rule", id, fn == nil, fn)
}

// FindingsProvider registers the handler of a findings provider.
func (p *Plugin) FindingsProvider(id string, fn FindingsFunc) {
	register(p, p.providers, "findings provider", id, fn == nil, fn)
}

// ProblemDetector registers the handler of a problem detector.
func (p *Plugin) ProblemDetector(id string, fn ProblemsFunc) {
	register(p, p.detectors, "problem detector", id, fn == nil, fn)
}

// DetailTab registers the handler of a detail tab shown for objects (the
// "kinds" of the manifest).
func (p *Plugin) DetailTab(id string, fn DetailTabFunc) {
	register(p, p.tabs, "detail tab", id, fn == nil, fn)
}

// RowTab registers the handler of a detail tab shown for rows of the
// plugin's views (the "views" of the manifest). A tab declared for both
// kinds and views has both handlers.
func (p *Plugin) RowTab(id string, fn RowTabFunc) {
	register(p, p.rowTabs, "row tab", id, fn == nil, fn)
}

// View registers the handler of a plugin view.
func (p *Plugin) View(id string, fn ViewFunc) {
	register(p, p.views, "view", id, fn == nil, fn)
}

// StatusSegment registers the handler of a status bar segment.
func (p *Plugin) StatusSegment(id string, fn StatusFunc) {
	register(p, p.segments, "status segment", id, fn == nil, fn)
}

// OnContextChanged registers a function told about context and namespace
// switches (drop per-context caches there).
func (p *Plugin) OnContextChanged(fn ContextChangedFunc) {
	if fn == nil {
		p.regErrs = append(p.regErrs, errors.New("sdk: nil context-changed handler"))
		return
	}
	p.onContext = append(p.onContext, fn)
}

// register adds a handler, recording registration mistakes for Serve to
// report.
func register[V any](p *Plugin, m map[string]V, what, id string, missing bool, v V) {
	_, dup := m[id]
	switch {
	case id == "":
		p.regErrs = append(p.regErrs, fmt.Errorf("sdk: %s with an empty ID", what))
	case missing:
		p.regErrs = append(p.regErrs, fmt.Errorf("sdk: %s %q has no handler", what, id))
	case dup:
		p.regErrs = append(p.regErrs, fmt.Errorf("sdk: %s %q registered twice", what, id))
	default:
		m[id] = v
	}
}

// capabilities lists the registered contributions.
func (p *Plugin) capabilities() protocol.Capabilities {
	tabs := sortedKeys(p.tabs)
	for _, id := range sortedKeys(p.rowTabs) {
		if _, both := p.tabs[id]; !both {
			tabs = append(tabs, id)
		}
	}
	slices.Sort(tabs)
	return protocol.Capabilities{
		Columns:           sortedKeys(p.columns),
		Actions:           sortedKeys(p.actions),
		DetailTabs:        tabs,
		Rules:             sortedKeys(p.rules),
		FindingsProviders: sortedKeys(p.providers),
		ProblemDetectors:  sortedKeys(p.detectors),
		Commands:          sortedKeys(p.commands),
		Views:             sortedKeys(p.views),
		StatusSegments:    sortedKeys(p.segments),
		ContextChanged:    len(p.onContext) > 0,
	}
}
