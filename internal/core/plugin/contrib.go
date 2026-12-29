package plugin

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
)

// Minimum and default refresh periods of status segments.
const (
	minSegmentRefresh = 5 * time.Second
)

// ColumnInfo is a plugin column accepted for a kind.
type ColumnInfo struct {
	ID       string
	Plugin   string
	Kind     string
	Title    string
	MinWidth int
	Flex     int
	Align    render.Align
	Wide     bool
}

// Column returns the render column.
func (c ColumnInfo) Column() render.Column {
	minWidth := c.MinWidth
	if minWidth <= 0 {
		minWidth = max(len([]rune(c.Title)), 4)
	}
	return render.Column{
		ID: c.ID, Title: c.Title, MinWidth: minWidth, Flex: c.Flex, Wide: c.Wide, Align: c.Align,
		Source: contrib.Plugin(c.Plugin),
	}
}

// TabInfo is an accepted plugin detail tab.
type TabInfo struct {
	ID, Plugin, Title string
	Kinds             []string
	Views             []string // views whose rows it is shown for
}

// CommandInfo is an accepted plugin palette command.
type CommandInfo struct {
	ID, Plugin, Title, Key string
	Kinds                  []string
}

// ViewInfo is an accepted plugin view.
type ViewInfo struct {
	ID, Plugin, Title, Alias string
	Columns                  []manifest.ViewColumn
}

// SegmentInfo is an accepted plugin status segment.
type SegmentInfo struct {
	ID, Plugin, Title string
	Refresh           time.Duration
}

type ruleInfo struct {
	plugin string
	def    manifest.Rule
}

type providerInfo struct {
	plugin string
	def    manifest.FindingsProvider
}

// contribSet is the set of accepted contributions, rebuilt after every
// change (ADR 0007 #5: built-in IDs reserved, first plugin in claim order
// wins).
type contribSet struct {
	columns   map[string][]ColumnInfo // by kind ID
	actions   map[string]*pluginAction
	rules     []ruleInfo
	providers []providerInfo
	detectors []DetectorInfo
	tabs      []TabInfo
	commands  []CommandInfo
	views     []ViewInfo
	segments  []SegmentInfo
	active    map[string]bool // active plugins
	// activation holds the kinds plugins need in a cluster (none: always).
	activation map[string][]string
	// onDemand holds the plugins that are stopped after each use.
	onDemand map[string]bool
}

// ttl is how long what a plugin answered in the background is served, given
// what it is for a plugin that keeps running.
func (s *contribSet) ttl(plugin string, d time.Duration) time.Duration {
	if s.onDemand[plugin] {
		return max(d, onDemandTTL)
	}
	return d
}

// claims tracks contribution IDs taken during a rebuild.
type claims map[string]string // "type\x00id" → plugin

func (c claims) take(typ, id, plugin string) (owner string, ok bool) {
	key := typ + "\x00" + id
	if o, taken := c[key]; taken {
		return o, false
	}
	c[key] = plugin
	return "", true
}

// rebuild recomputes the accepted contributions from the active plugins,
// synchronizes the action registry and tells the engine.
func (m *Manager) rebuild() {
	m.mu.Lock()
	if m.closed || m.backend == nil {
		m.mu.Unlock()
		return
	}
	b := m.backend
	prev := m.set
	set := &contribSet{columns: map[string][]ColumnInfo{}, actions: map[string]*pluginAction{}, active: map[string]bool{}}
	cl := claims{}
	for _, name := range m.orderLocked() {
		e := m.entries[name]
		e.warnings, e.counts = nil, map[string]int{}
		if e.kind != kindActive || e.manifest == nil {
			continue
		}
		set.active[name] = true
		if kinds := e.manifest.Activation.Kinds; len(kinds) > 0 {
			if set.activation == nil {
				set.activation = map[string][]string{}
			}
			set.activation[name] = kinds
		}
		if e.manifest.Activation.OnDemand {
			if set.onDemand == nil {
				set.onDemand = map[string]bool{}
			}
			set.onDemand[name] = true
		}
		warn := func(typ, id, why string) {
			e.warnings = append(e.warnings, fmt.Sprintf("%s %q refused: %s", singular(typ), id, why))
		}
		accept := func(typ, kindID, id string) bool {
			if m.reserved(typ, kindID, id) {
				warn(typ, id, "the ID is reserved by Vigie")
				return false
			}
			if owner, ok := cl.take(typ, id, name); !ok {
				warn(typ, id, "already provided by plugin "+owner)
				return false
			}
			e.counts[typ]++
			return true
		}
		c := e.manifest.Contributes
		for _, col := range c.Columns {
			if accept(ContribColumns, col.Kind, col.ID) {
				set.columns[col.Kind] = append(set.columns[col.Kind], columnInfo(name, col))
			}
		}
		for _, a := range c.Actions {
			if accept(ContribActions, "", a.ID) {
				pa := newPluginAction(m, name, a)
				if old := prev.actions[a.ID]; old != nil && old.plugin == name && old.fp == pa.fp {
					pa = old
				}
				set.actions[a.ID] = pa
			}
		}
		for _, r := range c.Rules {
			if accept(ContribRules, "", r.ID) {
				set.rules = append(set.rules, ruleInfo{plugin: name, def: r})
			}
		}
		for _, p := range c.FindingsProviders {
			if accept(ContribFindingsProviders, "", p.ID) {
				set.providers = append(set.providers, providerInfo{plugin: name, def: p})
			}
		}
		for _, d := range c.ProblemDetectors {
			if accept(ContribProblemDetectors, "", d.ID) {
				set.detectors = append(set.detectors, DetectorInfo{ID: d.ID, Plugin: name, Title: d.Title})
			}
		}
		for _, t := range c.DetailTabs {
			if accept(ContribDetailTabs, "", t.ID) {
				set.tabs = append(set.tabs, TabInfo{ID: t.ID, Plugin: name, Title: t.Title, Kinds: slices.Clone(t.Kinds), Views: slices.Clone(t.Views)})
			}
		}
		for _, cmd := range c.Commands {
			if accept(ContribCommands, "", cmd.ID) {
				set.commands = append(set.commands, CommandInfo{ID: cmd.ID, Plugin: name, Title: cmd.Title, Key: cmd.Key, Kinds: slices.Clone(cmd.Kinds)})
			}
		}
		for _, v := range c.Views {
			if accept(ContribViews, "", v.ID) {
				if v.Alias != "" && m.reserved(ContribViews, "", v.Alias) {
					warn(ContribViews, v.ID, "alias "+v.Alias+" is reserved by Vigie (the view is kept without it)")
					v.Alias = ""
				}
				set.views = append(set.views, ViewInfo{ID: v.ID, Plugin: name, Title: v.Title, Alias: v.Alias, Columns: slices.Clone(v.Columns)})
			}
		}
		for _, s := range c.StatusSegments {
			if accept(ContribStatusSegments, "", s.ID) {
				refresh := time.Duration(s.RefreshSeconds) * time.Second
				if s.RefreshSeconds <= 0 {
					refresh = manifest.DefaultStatusRefreshSeconds * time.Second
				}
				set.segments = append(set.segments, SegmentInfo{ID: s.ID, Plugin: name, Title: s.Title, Refresh: max(refresh, minSegmentRefresh)})
			}
		}
	}
	m.set = set
	shared := m.shared
	m.mu.Unlock()

	// Action registry: remove what is gone or changed, add what is new.
	if reg := m.opts.Actions; reg != nil {
		for id, old := range prev.actions {
			if cur := set.actions[id]; cur != old {
				reg.Unregister(id)
			}
		}
		for id, pa := range set.actions {
			if prev.actions[id] == pa {
				continue
			}
			if err := reg.Register(pa); err != nil {
				m.log.Warn("cannot register plugin action", "plugin", pa.plugin, "action", id, "err", err)
			}
		}
	}
	if shared != nil {
		for name := range prev.active {
			if !set.active[name] {
				shared.UnregisterActions(name)
			}
		}
		for name := range set.active {
			if err := shared.RegisterActions(name); err != nil {
				m.log.Warn("cannot register plugin write actions", "plugin", name, "err", err)
			}
		}
	}
	for name := range prev.active {
		if set.active[name] {
			continue
		}
		m.columns.dropPlugin(name)
		m.checks.dropPlugin(name)
		m.providers.dropPlugin(name)
		m.segments.dropPlugin(name)
		m.problems.dropPlugin(name)
	}
	for _, v := range prev.views {
		if !slices.ContainsFunc(set.views, func(x ViewInfo) bool { return x.ID == v.ID && x.Plugin == v.Plugin }) {
			m.rows.drop(v.ID)
		}
	}
	b.ContributionsChanged()
}

// reserved reports whether a built-in feature owns a contribution ID.
func (m *Manager) reserved(typ, kindID, id string) bool {
	if typ == ContribActions && m.opts.Actions != nil {
		if a, ok := m.opts.Actions.Get(id); ok && a.Descriptor().Source.PluginName() == "" {
			return true
		}
	}
	if strings.HasPrefix(id, "internal.") {
		return true
	}
	return m.backend != nil && m.backend.Reserved(typ, kindID, id)
}

func singular(typ string) string {
	switch typ {
	case ContribColumns:
		return "column"
	case ContribActions:
		return "action"
	case ContribDetailTabs:
		return "detail tab"
	case ContribRules:
		return "rule"
	case ContribFindingsProviders:
		return "findings provider"
	case ContribProblemDetectors:
		return "problem detector"
	case ContribCommands:
		return "command"
	case ContribViews:
		return "view"
	case ContribStatusSegments:
		return "status segment"
	}
	return typ
}

func columnInfo(plugin string, c manifest.Column) ColumnInfo {
	ci := ColumnInfo{ID: c.ID, Plugin: plugin, Kind: c.Kind, Title: c.Title, MinWidth: c.MinWidth, Flex: c.Flex, Wide: c.Wide}
	if c.Align == "right" {
		ci.Align = render.AlignRight
	}
	return ci
}

func (m *Manager) current() *contribSet {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.set
}

// Columns returns the plugin columns of a kind, in claim order.
func (m *Manager) Columns(kindID string) []ColumnInfo {
	return slices.Clone(m.current().columns[kindID])
}

// HasColumns reports whether plugins add columns to a kind (cheap).
func (m *Manager) HasColumns(kindID string) bool {
	return len(m.current().columns[kindID]) > 0
}

// ColumnKinds returns the kind IDs plugins add columns to.
func (m *Manager) ColumnKinds() []string {
	set := m.current()
	out := make([]string, 0, len(set.columns))
	for k := range set.columns {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// DetailTabs returns the plugin tabs applicable to a kind, or to the rows of
// a view (resource.ViewRowKind).
func (m *Manager) DetailTabs(kindID string) []TabInfo {
	set := m.current()
	var out []TabInfo
	for _, t := range set.tabs {
		if set.targets(t.Plugin, t.Kinds, t.Views, kindID) {
			out = append(out, t)
		}
	}
	return out
}

// targets reports whether a contribution of plugin, declared for kinds and
// for rows of views, applies to a kind ID. Rows only match the views of the
// same plugin ("*" means every Kubernetes kind, not rows).
func (s *contribSet) targets(plugin string, kinds, views []string, kindID string) bool {
	if viewID, ok := resource.ParseViewRowKind(kindID); ok {
		return slices.Contains(views, viewID) && slices.ContainsFunc(s.views, func(v ViewInfo) bool {
			return v.ID == viewID && v.Plugin == plugin
		})
	}
	return (len(kinds) > 0 || len(views) == 0) && appliesTo(kinds, kindID)
}

// rowTargets reports whether a plugin acts on the rows of its view (actions
// or detail tabs declared for them).
func (s *contribSet) rowTargets(v ViewInfo) bool {
	id := resource.ViewRowKind(v.ID).ID()
	for _, a := range s.actions {
		if s.targets(a.plugin, a.def.Kinds, a.def.Views, id) {
			return true
		}
	}
	return slices.ContainsFunc(s.tabs, func(t TabInfo) bool { return s.targets(t.Plugin, t.Kinds, t.Views, id) })
}

// Commands returns the plugin palette commands.
func (m *Manager) Commands() []CommandInfo { return slices.Clone(m.current().commands) }

// Views returns the plugin views.
func (m *Manager) Views() []ViewInfo { return slices.Clone(m.current().views) }

// Segments returns the plugin status segments.
func (m *Manager) Segments() []SegmentInfo { return slices.Clone(m.current().segments) }

// ActionIDs returns the IDs of the registered plugin actions.
func (m *Manager) ActionIDs() []string {
	set := m.current()
	ids := make([]string, 0, len(set.actions))
	for id := range set.actions {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// Sources returns the contribution sources of the active plugins.
func (m *Manager) Sources() []contrib.Source {
	set := m.current()
	out := make([]contrib.Source, 0, len(set.active))
	for name := range set.active {
		out = append(out, source(name))
	}
	slices.Sort(out)
	return out
}

// SecurityFor returns the rules and findings providers of the active
// plugins for one context (adapters bound to that context; they serve
// caches filled in the background, never blocking the evaluator).
func (m *Manager) SecurityFor(contextName string) ([]security.Rule, []security.Provider) {
	set := m.current()
	rules := make([]security.Rule, 0, len(set.rules))
	for _, r := range set.rules {
		rules = append(rules, &ruleAdapter{m: m, context: contextName, plugin: r.plugin, def: r.def, sev: security.ParseSeverity(r.def.Severity)})
	}
	provs := make([]security.Provider, 0, len(set.providers))
	for _, p := range set.providers {
		provs = append(provs, &providerAdapter{m: m, context: contextName, plugin: p.plugin, def: p.def})
	}
	return rules, provs
}

// Dormant reports whether a plugin is not needed in a context: it declares
// activation kinds and the cluster serves none of them (one it cannot list
// counts as not served). Dormant plugins are asked for no column, finding
// or problem there.
func (m *Manager) Dormant(plugin, contextName string) bool {
	kinds := m.current().activation[plugin]
	if len(kinds) == 0 {
		return false
	}
	m.mu.RLock()
	b := m.backend
	m.mu.RUnlock()
	if b == nil {
		return false
	}
	sess, ok := b.Session(contextName)
	if !ok {
		return false
	}
	reg := sess.Registry()
	return !slices.ContainsFunc(kinds, func(id string) bool {
		k, ok := reg.ByID(id)
		return id == "*" || ok && k.Can("list")
	})
}

func appliesTo(kinds []string, kindID string) bool {
	return len(kinds) == 0 || slices.Contains(kinds, "*") || slices.Contains(kinds, kindID)
}

// pluginOf returns the plugin owning an accepted contribution.
func (m *Manager) tab(id string) (TabInfo, bool) {
	for _, t := range m.current().tabs {
		if t.ID == id {
			return t, true
		}
	}
	return TabInfo{}, false
}

func (m *Manager) command(id string) (CommandInfo, bool) {
	for _, c := range m.current().commands {
		if c.ID == id {
			return c, true
		}
	}
	return CommandInfo{}, false
}

func (m *Manager) view(id string) (ViewInfo, bool) {
	for _, v := range m.current().views {
		if v.ID == id {
			return v, true
		}
	}
	return ViewInfo{}, false
}

var _ action.Action = (*pluginAction)(nil)
