package enginetest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

// Plugins of the seed (WithPlugins). Without that option the fake has no
// plugin at all: UIEvents is nil and every contribution list is empty, like
// an engine with no plugin installed.
const (
	PluginArgo   = "argo-helper"    // rpc, signed, running: column, action, tab, view, command, status segment
	PluginPolicy = "company-policy" // rpc, signed, stopped (lazy): findings, command, tab
	PluginDebug  = "pod-debugger"   // rpc, unsigned, needs grant: new dangerous permission
	PluginCost   = "cost-insights"  // rpc, signed, crashed: logs
)

// Contribution IDs of the seeded plugins.
const (
	ColumnArgoSync     = "argo.sync"
	ActionArgoRollback = "argo.rollback"
	ActionDebugAttach  = "debug.attach"
	CommandArgoRefresh = "argo.refresh-all"
	CommandArgoUI      = "argo.open-ui"
	CommandPolicyExp   = "policy.export"
	CommandDebugReport = "debug.report"
	TabArgoHistory     = "argo.history"
	TabPolicy          = "policy.report"
	ViewArgoApps       = "argo.apps"
	ViewCost           = "cost.namespaces"
	SegmentIncidents   = "argo.incidents"
	ColumnCostDaily    = "cost.daily"
	argoDashboardURL   = "https://argocd.internal/applications"
)

// errUnknownPlugin is returned for a name that is not installed.
var errUnknownPlugin = errors.New("unknown plugin")

// ConfirmAnswer is one RespondConfirm call recorded by the fake.
type ConfirmAnswer struct {
	ID string
	OK bool
}

// CommandRun is one RunCommand call recorded by the fake.
type CommandRun struct {
	ID     string
	Target action.Target
}

// CommandFunc replaces the default behaviour of RunCommand.
type CommandFunc func(ctx context.Context, id string, sel action.Target) (action.Result, error)

// pluginSet is the plugin side of the fake (guarded by Fake.mu).
type pluginSet struct {
	infos    []engine.PluginInfo
	commands []engine.Command
	tabs     []engine.TabInfo
	views    []engine.ViewInfo
	segments []engine.StatusSegment
	logs     map[string][]string
	events   chan engine.UIEvent
	nextEv   int
	answers  []ConfirmAnswer
	runs     []CommandRun
	cmdFn    CommandFunc
	delay    time.Duration // RenderTab / ViewRows latency
	tabErr   error
	// rowActions are the actions of the rows of plugin views, by pseudo-kind.
	rowActions map[string][]action.Descriptor
	resolved   bool // plugin columns computed (else Pending cells)
	timer      *time.Timer
}

// WithPlugins seeds the plugins of the demo (see the Plugin* constants).
// Plugin column cells start Pending and resolve after d (negative: never
// on their own, see ResolvePluginColumns).
func WithPlugins(d time.Duration) Option {
	return func(c *config) { c.plugins, c.pluginDelay = true, d }
}

func (f *Fake) seedPlugins(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.plug = newPluginSet()
	if d == 0 {
		f.plug.resolved = true
	} else if d > 0 {
		f.plug.timer = time.AfterFunc(d, f.ResolvePluginColumns)
	}
}

func newPluginSet() *pluginSet {
	argo, policy, debug, cost := contrib.Plugin(PluginArgo), contrib.Plugin(PluginPolicy), contrib.Plugin(PluginDebug), contrib.Plugin(PluginCost)
	p := func(raw, risk, summary string, granted bool) engine.PluginPermission {
		return engine.PluginPermission{Raw: raw, Risk: risk, Summary: summary, Granted: granted}
	}
	return &pluginSet{
		events: make(chan engine.UIEvent, 64),
		infos: []engine.PluginInfo{
			{
				Name: PluginArgo, Version: "1.2.0", Tier: "rpc", State: engine.PluginRunning,
				Description: "Argo CD sync status, history and rollback",
				Signed:      true, SignedBy: "https://github.com/jane/vigie-argo",
				Permissions: []engine.PluginPermission{
					p("k8s:read:applications.argoproj.io", "low", "Read Argo CD applications", true),
					p("k8s:read:pods", "low", "Read pods", true),
					p("k8s:write:applications.argoproj.io", "high", "Modify and delete Argo CD applications (rollback)", true),
					p("network:https://argocd.internal", "high", "Open pages under https://argocd.internal", true),
					p("ui:notify", "low", "Show notifications", true),
					p("ui:confirm", "low", "Ask you to confirm", true),
				},
				Contributions: map[string]int{"columns": 1, "actions": 2, "commands": 2, "detailTabs": 1, "views": 1, "statusSegments": 1},
			},
			{
				Name: PluginPolicy, Version: "2.0.3", Tier: "rpc", State: engine.PluginStopped,
				Description: "ACME internal compliance rules (cost-center, owners, data classes)",
				StateDetail: "not started yet: starts on first use",
				Signed:      true, SignedBy: "https://github.com/acme/vigie-policy",
				Permissions: []engine.PluginPermission{
					p("k8s:read:deployments.apps", "low", "Read deployments", true),
					p("k8s:read:namespaces", "low", "Read namespaces", true),
				},
				Contributions: map[string]int{"rules": 3, "commands": 1, "detailTabs": 1},
			},
			{
				Name: PluginDebug, Version: "0.4.0", Tier: "rpc", State: engine.PluginNeedsGrant,
				Description: "Attach ephemeral debug containers and collect diagnostics",
				StateDetail: "version 0.4.0 asks for 2 new permissions",
				Signed:      false,
				Permissions: []engine.PluginPermission{
					p("k8s:read:pods", "low", "Read pods", true),
					p("ui:notify", "low", "Show notifications", true),
					p("k8s:exec", "dangerous", "Run commands in any pod you can exec into", false),
					p("clipboard", "medium", "Write to your clipboard", false),
				},
				Contributions: map[string]int{"actions": 1, "commands": 1},
				Dev:           true,
			},
			{
				Name: PluginCost, Version: "0.9.1", Tier: "rpc", State: engine.PluginCrashed, Crashes: 3,
				Description: "Daily cost estimates per pod and namespace",
				StateDetail: "crashed 3 times in 5 minutes: disabled for this session",
				Signed:      true, SignedBy: "https://github.com/finops/vigie-cost",
				Permissions: []engine.PluginPermission{
					p("k8s:read:pods", "low", "Read pods", true),
					p("k8s:read:nodes", "low", "Read nodes", true),
					p("network:https://pricing.finops.example", "high", "Open pages under https://pricing.finops.example", true),
				},
				Contributions: map[string]int{"columns": 1, "views": 1},
			},
		},
		commands: []engine.Command{
			{ID: CommandArgoRefresh, Title: "Argo: refresh all applications", Source: argo},
			{ID: CommandArgoUI, Title: "Argo: open dashboard", Key: "A", Source: argo},
			{ID: CommandPolicyExp, Title: "Policy: export compliance report", Source: policy},
			{ID: CommandDebugReport, Title: "Debug: collect diagnostics", Source: debug},
		},
		tabs: []engine.TabInfo{
			{ID: TabArgoHistory, Title: "History", Kinds: []string{ApplicationKind.ID()}, Source: argo},
			{ID: TabPolicy, Title: "Policy", Kinds: []string{resource.Deployments.ID()}, Source: policy},
		},
		views: []engine.ViewInfo{
			{ID: ViewArgoApps, Title: "Argo: sync overview", Alias: "syncs", Source: argo},
			{ID: ViewCost, Title: "Cost by namespace", Source: cost},
		},
		segments: []engine.StatusSegment{
			{ID: SegmentIncidents, Text: "1 incident", Health: render.HealthBad, Source: argo},
		},
		logs: map[string][]string{
			PluginArgo: {"level=info msg=\"initialized\" protocol=1", "level=info msg=\"watching applications\" count=3"},
			PluginCost: {
				"level=info msg=\"fetching price list\" region=eu-west-1",
				"panic: runtime error: invalid memory address or nil pointer dereference",
				"[signal SIGSEGV: segmentation violation code=0x1 addr=0x18 pc=0x1029f4c]",
				"goroutine 17 [running]:",
				"main.(*pricer).daily(0x0, {0x14000112a80, 0x9})",
				"\t/src/cost/pricer.go:88 +0x2c",
				"exit status 2",
			},
		},
	}
}

// active reports whether a plugin's contributions are registered.
func (ps *pluginSet) active(src contrib.Source) bool {
	name := src.PluginName()
	if ps == nil || name == "" {
		return true
	}
	for _, in := range ps.infos {
		if in.Name == name {
			return in.State == engine.PluginRunning || in.State == engine.PluginStopped
		}
	}
	return true // not a seeded plugin (tests may use any source)
}

func (ps *pluginSet) info(name string) *engine.PluginInfo {
	for i := range ps.infos {
		if ps.infos[i].Name == name {
			return &ps.infos[i]
		}
	}
	return nil
}

// start marks a lazily started plugin as running (first use).
func (ps *pluginSet) start(src contrib.Source) {
	if in := ps.info(src.PluginName()); in != nil && in.State == engine.PluginStopped {
		in.State, in.StateDetail = engine.PluginRunning, ""
	}
}

// pluginColumns are the columns contributed to a kind by active plugins.
func (f *Fake) pluginColumnsLocked(kindID string) []render.Column {
	ps := f.plug
	if ps == nil {
		return nil
	}
	var out []render.Column
	switch kindID {
	case ApplicationKind.ID():
		if ps.active(contrib.Plugin(PluginArgo)) {
			out = append(out, render.Column{ID: ColumnArgoSync, Title: "LAST SYNC", MinWidth: 12, Source: contrib.Plugin(PluginArgo)})
		}
	case resource.Pods.ID():
		if ps.active(contrib.Plugin(PluginCost)) {
			out = append(out, render.Column{ID: ColumnCostDaily, Title: "COST/DAY", MinWidth: 8, Align: render.AlignRight, Wide: true, Source: contrib.Plugin(PluginCost)})
		}
	}
	return out
}

// pluginCellLocked is the value of a plugin column for a row.
func (f *Fake) pluginCellLocked(colID string, r render.Row) render.Cell {
	if !f.plug.resolved {
		return render.Cell{Pending: true}
	}
	switch colID {
	case ColumnArgoSync:
		switch r.Name {
		case "payments":
			return render.Cell{Text: "4m ago", Time: f.now.Add(-4 * minute), Template: "{age} ago", Health: render.HealthOK}
		case "checkout":
			return render.Cell{Text: "drift 5h", Time: f.now.Add(-5 * hour), Template: "drift {age}", Health: render.HealthWarn}
		default:
			return render.Cell{Text: "failed 12m ago", Time: f.now.Add(-12 * minute), Template: "failed {age} ago", Health: render.HealthBad}
		}
	case ColumnCostDaily:
		return render.Cell{Text: fmt.Sprintf("$%d.%02d", len(r.Name)%7, len(r.Name)*7%100)}
	}
	return render.Cell{Text: "?", Attr: render.AttrMuted}
}

// withPluginColumns adds the active plugin columns to a snapshot, before
// the age column (or at the end).
func (f *Fake) withPluginColumnsLocked(snap *engine.Snapshot, kindID string) {
	cols := f.pluginColumnsLocked(kindID)
	if len(cols) == 0 {
		return
	}
	at := slices.IndexFunc(snap.Columns, func(c render.Column) bool { return c.Type == render.ColumnAge })
	if at < 0 {
		at = len(snap.Columns)
	}
	snap.Columns = slices.Insert(slices.Clone(snap.Columns), at, cols...)
	for i := range snap.Rows {
		r := &snap.Rows[i]
		cells := make([]render.Cell, 0, len(cols))
		for _, c := range cols {
			cells = append(cells, f.pluginCellLocked(c.ID, *r))
		}
		if at <= len(r.Cells) {
			r.Cells = slices.Insert(slices.Clone(r.Cells), at, cells...)
		}
	}
}

// pluginActionsLocked are the actions contributed by active plugins.
func (f *Fake) pluginActionsLocked(kindID string) []action.Descriptor {
	ps := f.plug
	if ps == nil {
		return nil
	}
	var out []action.Descriptor
	for _, d := range ps.rowActions[kindID] {
		if ps.active(d.Source) {
			out = append(out, d)
		}
	}
	switch kindID {
	case ApplicationKind.ID():
		if ps.active(contrib.Plugin(PluginArgo)) {
			out = append(out, action.Descriptor{ID: ActionArgoRollback, Title: "Argo: rollback", Key: "R",
				Destructive: true, Writes: true, Source: contrib.Plugin(PluginArgo)})
		}
	case resource.Pods.ID():
		if ps.active(contrib.Plugin(PluginDebug)) {
			out = append(out, action.Descriptor{ID: ActionDebugAttach, Title: "Debug: attach container", Key: "B",
				Audit: true, Source: contrib.Plugin(PluginDebug)})
		}
	}
	return out
}

// pluginFindingsLocked are the findings of the company-policy plugin.
func (f *Fake) pluginFindingsLocked(ref resource.Ref) []security.Finding {
	if f.plug == nil || !f.plug.active(contrib.Plugin(PluginPolicy)) || ref.Kind != resource.Deployments.ID() {
		return nil
	}
	if ref.Namespace != "payments" && ref.Namespace != "checkout" {
		return nil
	}
	fd := finding(ref.Kind, ref.Namespace, ref.Name, "ACME-COST-001", security.SeverityLow,
		"Missing cost-center label",
		"ACME policy: every workload carries a cost-center label so that its spending can be charged back.",
		"metadata:\n  labels:\n    acme.io/cost-center: \"CC-1042\"")
	fd.Source = PluginPolicy
	return []security.Finding{fd}
}

// ---- engine.Contributions --------------------------------------------------

// Commands implements engine.Engine.
func (f *Fake) Commands() []engine.Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plug == nil {
		return nil
	}
	var out []engine.Command
	for _, c := range f.plug.commands {
		if f.plug.active(c.Source) {
			out = append(out, c)
		}
	}
	return out
}

// RunCommand implements engine.Engine. The default commands: argo.refresh-all
// returns a message, argo.open-ui asks the UI to open a URL (UIEvents),
// policy.export returns an output; anything else fails.
func (f *Fake) RunCommand(ctx context.Context, id string, sel action.Target) (action.Result, error) {
	if err := ctx.Err(); err != nil {
		return action.Result{}, err
	}
	f.mu.Lock()
	ps := f.plug
	if ps == nil {
		f.mu.Unlock()
		return action.Result{}, fmt.Errorf("command %s: no such command", id)
	}
	var cmd *engine.Command
	for i := range ps.commands {
		if ps.commands[i].ID == id && ps.active(ps.commands[i].Source) {
			cmd = &ps.commands[i]
		}
	}
	if cmd == nil {
		f.mu.Unlock()
		return action.Result{}, fmt.Errorf("command %s: no such command", id)
	}
	ps.start(cmd.Source)
	ps.runs = append(ps.runs, CommandRun{ID: id, Target: sel})
	fn, src := ps.cmdFn, cmd.Source
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, id, sel)
	}
	switch id {
	case CommandArgoRefresh:
		return action.Result{Message: "Refreshed 3 applications"}, nil
	case CommandArgoUI:
		f.OpenURL(src, argoDashboardURL)
		return action.Result{}, nil
	case CommandPolicyExp:
		return action.Result{Message: "Compliance report ready", Output: policyReport()}, nil
	}
	return action.Result{}, fmt.Errorf("command %s: plugin returned no result", id)
}

func policyReport() string {
	return strings.Join([]string{
		"ACME compliance report",
		"",
		"RULE           RESULT  OBJECTS",
		"ACME-COST-001  fail    payments/api, payments/worker, checkout/web",
		"ACME-OWN-002   pass    12",
		"ACME-DATA-003  pass    12",
		"",
		"Score: 92% (11 of 12 workloads compliant)",
	}, "\n")
}

// DetailTabs implements engine.Engine.
func (f *Fake) DetailTabs(k resource.Kind) []engine.TabInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plug == nil {
		return nil
	}
	var out []engine.TabInfo
	for _, t := range f.plug.tabs {
		if !f.plug.active(t.Source) {
			continue
		}
		if len(t.Kinds) == 0 || slices.Contains(t.Kinds, k.ID()) {
			out = append(out, t)
		}
	}
	return out
}

// RenderTab implements engine.Engine (honours SetPluginDelay and ctx).
func (f *Fake) RenderTab(ctx context.Context, tabID string, ref resource.Ref) (engine.TabContent, error) {
	f.mu.Lock()
	ps := f.plug
	if ps == nil {
		f.mu.Unlock()
		return engine.TabContent{}, fmt.Errorf("tab %s: no such tab", tabID)
	}
	var tab *engine.TabInfo
	for i := range ps.tabs {
		if ps.tabs[i].ID == tabID && ps.active(ps.tabs[i].Source) {
			tab = &ps.tabs[i]
		}
	}
	delay, terr := ps.delay, ps.tabErr
	if tab != nil {
		ps.start(tab.Source)
	}
	f.mu.Unlock()
	if tab == nil {
		return engine.TabContent{}, fmt.Errorf("tab %s: no such tab", tabID)
	}
	if err := wait(ctx, delay); err != nil {
		return engine.TabContent{}, err
	}
	if terr != nil {
		return engine.TabContent{}, terr
	}
	switch tabID {
	case TabArgoHistory:
		return argoHistory(f.now, ref), nil
	case TabPolicy:
		return policyTab(ref), nil
	case TabReleaseInfo:
		return releaseTab(ref), nil
	}
	return engine.TabContent{}, nil
}

func wait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func argoHistory(now time.Time, ref resource.Ref) engine.TabContent {
	span := func(text string, h render.Health, a render.Attr) render.Cell {
		return render.Cell{Text: text, Health: h, Attr: a}
	}
	ago := func(d time.Duration) render.Cell {
		return render.Cell{Text: render.FormatAge(now.Add(-d), now), Time: now.Add(-d), Template: "{age} ago", Attr: render.AttrMuted}
	}
	line := func(spans ...render.Cell) engine.TextLine { return engine.TextLine{Spans: spans} }
	return engine.TabContent{Lines: []engine.TextLine{
		line(span("Sync history of ", 0, 0), span(ref.Name, 0, render.AttrEmphasis)),
		line(),
		line(span("● ", render.HealthOK, 0), span("4f2a9c1", 0, render.AttrCode), span("  Synced     ", render.HealthOK, 0), ago(4*minute)),
		line(span("  ", 0, 0), span("deployed by jane · chart 3.4.1", 0, render.AttrMuted)),
		line(span("● ", render.HealthOK, 0), span("9b1e77d", 0, render.AttrCode), span("  Synced     ", render.HealthOK, 0), ago(26*hour)),
		line(span("  ", 0, 0), span("deployed by ci-bot · chart 3.4.0", 0, render.AttrMuted)),
		line(span("✗ ", render.HealthBad, 0), span("1c0ffee", 0, render.AttrCode), span("  Failed     ", render.HealthBad, 0), ago(50*hour)),
		line(span("  ", 0, 0), span("ComparisonError: rpc error: code = Unknown", render.HealthBad, 0)),
		line(),
		line(span("Rollback with ", 0, render.AttrMuted), span("R", 0, render.AttrEmphasis), span(" (asks for confirmation)", 0, render.AttrMuted)),
	}}
}

func policyTab(ref resource.Ref) engine.TabContent {
	fail := ref.Namespace == "payments" || ref.Namespace == "checkout"
	cost := render.Field{Key: "ACME-COST-001", Value: "pass", Health: render.HealthOK}
	if fail {
		cost = render.Field{Key: "ACME-COST-001", Value: "fail · missing acme.io/cost-center", Health: render.HealthWarn}
	}
	return engine.TabContent{Details: render.Details{Sections: []render.Section{
		{Title: "Compliance", Fields: []render.Field{
			cost,
			{Key: "ACME-OWN-002", Value: "pass · owner team-" + ref.Name, Health: render.HealthOK},
			{Key: "ACME-DATA-003", Value: "pass · data class internal", Health: render.HealthOK},
		}},
		{Title: "Owner", Fields: []render.Field{
			{Key: "Team", Value: "team-" + ref.Name},
			{Key: "Namespace", Value: ref.Namespace, Link: &resource.Ref{Kind: resource.Namespaces.ID(), Name: ref.Namespace}},
		}},
	}}}
}

// Views implements engine.Engine.
func (f *Fake) Views() []engine.ViewInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plug == nil {
		return nil
	}
	var out []engine.ViewInfo
	for _, v := range f.plug.views {
		if f.plug.active(v.Source) {
			out = append(out, v)
		}
	}
	return out
}

// ViewRows implements engine.Engine (honours SetPluginDelay and ctx).
func (f *Fake) ViewRows(ctx context.Context, viewID string) (engine.Snapshot, error) {
	f.mu.Lock()
	ps := f.plug
	var view *engine.ViewInfo
	if ps != nil {
		for i := range ps.views {
			if ps.views[i].ID == viewID && ps.active(ps.views[i].Source) {
				view = &ps.views[i]
			}
		}
	}
	if view == nil {
		f.mu.Unlock()
		return engine.Snapshot{}, fmt.Errorf("view %s: no such view", viewID)
	}
	delay, sid, now := ps.delay, f.sessionID, f.now
	f.mu.Unlock()
	if err := wait(ctx, delay); err != nil {
		return engine.Snapshot{}, err
	}
	if viewID == ViewReleases {
		return releaseRows(sid), nil
	}
	if viewID != ViewArgoApps {
		return engine.Snapshot{SessionID: sid, Synced: true}, nil
	}
	cols := []render.Column{
		{ID: "name", Title: "APPLICATION", MinWidth: 14, Flex: 2},
		{ID: "project", Title: "PROJECT", MinWidth: 9},
		{ID: "sync", Title: "SYNC", MinWidth: 10},
		{ID: "health", Title: "HEALTH", MinWidth: 11},
		{ID: "dest", Title: "DESTINATION", MinWidth: 16, Flex: 2},
		{ID: "last", Title: "LAST SYNC", MinWidth: 10},
	}
	row := func(name, project, sync string, sh render.Health, health string, hh render.Health, dest string, ago time.Duration) render.Row {
		return render.Row{
			UID: uidFor("argo-view", name), Namespace: "argocd", Name: name, Health: hh,
			Cells: []render.Cell{
				{Text: name, Attr: render.AttrEmphasis}, {Text: project, Attr: render.AttrMuted},
				{Text: sync, Health: sh}, {Text: health, Health: hh}, {Text: dest, Attr: render.AttrCode},
				{Text: render.FormatAge(now.Add(-ago), now), Time: now.Add(-ago), Template: "{age} ago"},
			},
		}
	}
	return engine.Snapshot{
		SessionID: sid, Kind: ApplicationKind, Namespace: "argocd", Synced: true, Columns: cols,
		Rows: []render.Row{
			row("payments", "shop", "Synced", render.HealthOK, "Healthy", render.HealthOK, "in-cluster/payments", 4*minute),
			row("checkout", "shop", "OutOfSync", render.HealthWarn, "Progressing", render.HealthWarn, "in-cluster/checkout", 5*hour),
			row("monitoring", "platform", "Synced", render.HealthOK, "Degraded", render.HealthBad, "in-cluster/monitoring", 12*minute),
		},
	}, nil
}

// StatusSegments implements engine.Engine.
func (f *Fake) StatusSegments() []engine.StatusSegment {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plug == nil {
		return nil
	}
	var out []engine.StatusSegment
	for _, s := range f.plug.segments {
		if f.plug.active(s.Source) {
			out = append(out, s)
		}
	}
	return out
}

// UIEvents implements engine.Engine: nil when no plugin is seeded.
func (f *Fake) UIEvents() <-chan engine.UIEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plug == nil {
		return nil
	}
	return f.plug.events
}

// RespondConfirm implements engine.Engine: answers are recorded.
func (f *Fake) RespondConfirm(id string, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plug == nil {
		return
	}
	f.plug.answers = append(f.plug.answers, ConfirmAnswer{ID: id, OK: ok})
}

// Plugins implements engine.Engine.
func (f *Fake) Plugins() []engine.PluginInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plug == nil {
		return nil
	}
	out := make([]engine.PluginInfo, len(f.plug.infos))
	for i, in := range f.plug.infos {
		in.Permissions = slices.Clone(in.Permissions)
		cs := make(map[string]int, len(in.Contributions))
		for k, v := range in.Contributions {
			cs[k] = v
		}
		in.Contributions = cs
		out[i] = in
	}
	return out
}

// SetPluginEnabled implements engine.Engine. Disabling removes the plugin's
// contributions; enabling puts it back to Stopped (lazy) or NeedsGrant when
// some permission is not granted.
func (f *Fake) SetPluginEnabled(name string, enabled bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plug == nil {
		return fmt.Errorf("plugin %s: %w", name, errUnknownPlugin)
	}
	in := f.plug.info(name)
	if in == nil {
		return fmt.Errorf("plugin %s: %w", name, errUnknownPlugin)
	}
	switch {
	case !enabled:
		in.State, in.StateDetail = engine.PluginDisabled, "disabled by you"
	case in.State == engine.PluginInvalid:
		return fmt.Errorf("plugin %s: invalid manifest", name)
	case slices.ContainsFunc(in.Permissions, func(p engine.PluginPermission) bool { return !p.Granted }):
		in.State, in.StateDetail = engine.PluginNeedsGrant, "permissions need your approval"
	default:
		in.State, in.StateDetail = engine.PluginStopped, "not started yet: starts on first use"
	}
	f.notifyPluginKindsLocked()
	return nil
}

// GrantPlugin implements engine.Engine: every permission becomes granted
// and a plugin waiting for consent becomes Stopped (started on first use).
func (f *Fake) GrantPlugin(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plug == nil {
		return fmt.Errorf("plugin %s: %w", name, errUnknownPlugin)
	}
	in := f.plug.info(name)
	if in == nil {
		return fmt.Errorf("plugin %s: %w", name, errUnknownPlugin)
	}
	for i := range in.Permissions {
		in.Permissions[i].Granted = true
	}
	if in.State == engine.PluginNeedsGrant {
		in.State, in.StateDetail = engine.PluginStopped, "not started yet: starts on first use"
	}
	f.notifyPluginKindsLocked()
	return nil
}

// PluginLogs implements engine.Engine.
func (f *Fake) PluginLogs(name string, n int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plug == nil {
		return nil
	}
	l := f.plug.logs[name]
	if n > 0 && len(l) > n {
		l = l[len(l)-n:]
	}
	return slices.Clone(l)
}

func (f *Fake) notifyPluginKindsLocked() {
	f.notifyLocked(ApplicationKind.ID())
	f.notifyLocked(resource.Pods.ID())
}

// ---- test helpers -------------------------------------------------------------

// ResolvePluginColumns computes the pending plugin column cells and
// notifies.
func (f *Fake) ResolvePluginColumns() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plug == nil {
		return
	}
	f.plug.resolved = true
	f.notifyPluginKindsLocked()
}

// SetPluginDelay sets how long RenderTab and ViewRows take (honouring
// cancellation).
func (f *Fake) SetPluginDelay(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plug != nil {
		f.plug.delay = d
	}
}

// SetRenderTabError makes RenderTab fail (nil clears).
func (f *Fake) SetRenderTabError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plug != nil {
		f.plug.tabErr = err
	}
}

// SetCommandFunc replaces the default RunCommand behaviour (nil restores it).
func (f *Fake) SetCommandFunc(fn CommandFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plug != nil {
		f.plug.cmdFn = fn
	}
}

// CommandRuns returns the RunCommand calls so far.
func (f *Fake) CommandRuns() []CommandRun {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plug == nil {
		return nil
	}
	return slices.Clone(f.plug.runs)
}

// ConfirmAnswers returns the RespondConfirm calls so far.
func (f *Fake) ConfirmAnswers() []ConfirmAnswer {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plug == nil {
		return nil
	}
	return slices.Clone(f.plug.answers)
}

// SetStatusSegments replaces the status segments.
func (f *Fake) SetStatusSegments(segs []engine.StatusSegment) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plug != nil {
		f.plug.segments = slices.Clone(segs)
	}
}

// SetPluginState forces the state of a seeded plugin.
func (f *Fake) SetPluginState(name string, st engine.PluginState, detail string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plug == nil {
		return
	}
	if in := f.plug.info(name); in != nil {
		in.State, in.StateDetail = st, detail
		f.notifyPluginKindsLocked()
	}
}

// AppendPluginLog adds a stderr line to a plugin's log.
func (f *Fake) AppendPluginLog(name, line string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plug != nil {
		f.plug.logs[name] = append(f.plug.logs[name], line)
	}
}

// EmitUIEvent sends an event on UIEvents (dropped when the buffer is full,
// like the engine). It fills a missing ID and returns it.
func (f *Fake) EmitUIEvent(ev engine.UIEvent) string {
	f.mu.Lock()
	ps := f.plug
	if ps == nil {
		f.mu.Unlock()
		return ""
	}
	if ev.ID == "" {
		ps.nextEv++
		ev.ID = fmt.Sprintf("ev-%d", ps.nextEv)
	}
	ch := ps.events
	f.mu.Unlock()
	select {
	case ch <- ev:
	default:
	}
	return ev.ID
}

// Notify emits a notification (level info|success|warn|error).
func (f *Fake) Notify(src contrib.Source, level, message string) {
	f.EmitUIEvent(engine.UIEvent{Kind: engine.EventNotify, Source: src, Level: level, Message: message})
}

// RequestConfirm emits a confirmation request and returns its ID. plan may
// be nil (plain yes/no); a zero deadline means 5 minutes from the fake's now.
func (f *Fake) RequestConfirm(src contrib.Source, title, message string, plan *action.Plan, deadline time.Time) string {
	if deadline.IsZero() {
		deadline = f.now.Add(5 * time.Minute)
	}
	return f.EmitUIEvent(engine.UIEvent{Kind: engine.EventConfirm, Source: src, Title: title, Message: message, Plan: plan, Deadline: deadline})
}

// OpenURL emits a request to open a URL.
func (f *Fake) OpenURL(src contrib.Source, url string) {
	f.EmitUIEvent(engine.UIEvent{Kind: engine.EventOpenURL, Source: src, URL: url})
}

// WriteClipboard emits a clipboard write.
func (f *Fake) WriteClipboard(src contrib.Source, text string) {
	f.EmitUIEvent(engine.UIEvent{Kind: engine.EventClipboard, Source: src, Text: text})
}

// RollbackPlan is a plugin write plan to confirm (argo rollback of an app),
// with a diff, as the host builds it for k8s/patch.
func RollbackPlan(app string, protected bool) action.Plan {
	p := action.Plan{
		Action: action.Descriptor{ID: ActionArgoRollback, Title: "Argo: rollback", Destructive: true, Writes: true, Source: contrib.Plugin(PluginArgo)},
		Target: action.Target{Kind: ApplicationKind, Refs: []resource.Ref{{Kind: ApplicationKind.ID(), Namespace: "argocd", Name: app}}},
		Preview: action.Preview{
			Summary: "Roll application argocd/" + app + " back to revision 9b1e77d (deployed 26h ago).",
			Diff: strings.Join([]string{
				"--- argocd/" + app + " (live)",
				"+++ argocd/" + app + " (after rollback)",
				"@@ spec.source @@",
				"-  targetRevision: 4f2a9c1",
				"+  targetRevision: 9b1e77d",
				"   repoURL: https://git.example/shop",
			}, "\n"),
		},
		Confirm: action.ConfirmYesNo,
	}
	if protected {
		p.Confirm, p.ConfirmText = action.ConfirmTypeName, app
	}
	return p
}
