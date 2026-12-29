package engine

import (
	"log/slog"
	"slices"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/plugin"
	"github.com/theo-mrn/vigie/internal/core/plugin/host"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security/posture"
	"github.com/theo-mrn/vigie/internal/core/security/rbac"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// UIEventBuffer is the capacity of the UIEvents channel: events beyond it
// are dropped (and logged) rather than blocking a plugin.
const UIEventBuffer = 64

// namespaceDebounce coalesces namespace changes before plugins are told.
const namespaceDebounce = 300 * time.Millisecond

// reservedTabs, reservedCommands and reservedSegments are built-in IDs
// plugins may not take (ADR 0007 #5). The TUI owns these surfaces; the
// lists cover the IDs it uses today.
var (
	reservedTabs     = []string{"details", "describe", "yaml", "events", "logs", "security", "metrics", "related"}
	reservedCommands = []string{"quit", "help", "context", "namespace", "plugins", "security", "audit", "logs", "theme", "edit"}
	reservedSegments = []string{"context", "namespace", "cluster", "user", "readonly", "metrics", "security", "clock"}
)

// pluginsState is the engine side of the plugin host.
type pluginsState struct {
	mgr *plugin.Manager // nil: no plugins

	evMu     sync.Mutex
	events   chan UIEvent
	evClosed bool
	dropped  int

	nsMu     sync.Mutex
	ns       string
	nsSet    bool
	nsTimer  *time.Timer
	colKinds map[string]bool // kinds that had plugin columns (notified on change)

	secMu    sync.Mutex
	attached map[*secState]bool

	rows sync.Map // plugRowKey → *plugRows

	reservedOnce  sync.Once
	reservedRules map[string]bool
}

// pluginBackend implements plugin.Backend for the engine.
type pluginBackend struct{ e *engine }

var _ plugin.Backend = pluginBackend{}

// initPlugins attaches the plugin manager (engine.New).
func (e *engine) initPlugins() {
	e.plug.events = make(chan UIEvent, UIEventBuffer)
	e.plug.attached = map[*secState]bool{}
	e.plug.colKinds = map[string]bool{}
	e.plug.mgr = e.opts.Plugins
	if e.plug.mgr == nil {
		return
	}
	if err := e.plug.mgr.Attach(pluginBackend{e}); err != nil {
		slog.Warn("plugins: discovery failed", "err", err)
	}
}

// closePlugins stops every plugin (engine.Close, before the sessions).
func (e *engine) closePlugins() {
	if e.plug.mgr != nil {
		e.plug.mgr.Close()
	}
	e.plug.nsMu.Lock()
	if e.plug.nsTimer != nil {
		e.plug.nsTimer.Stop()
	}
	e.plug.nsMu.Unlock()
	e.plug.evMu.Lock()
	if !e.plug.evClosed && e.plug.events != nil {
		e.plug.evClosed = true
		close(e.plug.events)
	}
	e.plug.evMu.Unlock()
}

// pluginsContextChanged tells plugins about the new active context.
func (e *engine) pluginsContextChanged() {
	if e.plug.mgr == nil {
		return
	}
	if info, ok := (pluginBackend{e}).Active(); ok {
		e.plug.mgr.ContextChanged(info)
	}
}

// SetNamespace implements Engine: plugins are told, debounced.
func (e *engine) SetNamespace(ns string) {
	if e.plug.mgr == nil {
		return
	}
	p := &e.plug
	p.nsMu.Lock()
	defer p.nsMu.Unlock()
	if p.nsSet && p.ns == ns {
		return
	}
	p.ns, p.nsSet = ns, true
	if p.nsTimer != nil {
		p.nsTimer.Stop()
	}
	p.nsTimer = time.AfterFunc(namespaceDebounce, func() {
		e.mu.RLock()
		closed := e.closed
		e.mu.RUnlock()
		if !closed {
			e.pluginsContextChanged()
		}
	})
}

// Session implements host.Backend: open sessions only (ADR 0007 #4).
func (b pluginBackend) Session(name string) (*cluster.Session, bool) {
	e := b.e
	if name == "" {
		st, _ := e.current()
		if st == nil {
			return nil, false
		}
		return st.sess, true
	}
	e.mu.RLock()
	closed := e.closed
	e.mu.RUnlock()
	if closed {
		return nil, false
	}
	return e.sessionFor(name)
}

// Active implements host.Backend.
func (b pluginBackend) Active() (protocol.SessionInfo, bool) {
	e := b.e
	st, _ := e.current()
	if st == nil {
		return protocol.SessionInfo{}, false
	}
	_, protected, ro := e.policy(st.name)
	ro = ro || st.impersonating
	return protocol.SessionInfo{
		Context: st.sess.Context, Cluster: st.sess.Cluster, Namespace: b.Namespace(),
		ReadOnly: ro, Protected: protected,
	}, true
}

// Guard implements host.Backend.
func (b pluginBackend) Guard(name string) action.Guard {
	_, protected, ro := b.e.policy(name)
	ro = ro || b.e.impersonatingOn(name)
	return action.Guard{ReadOnly: ro, Protected: protected}
}

// Emit implements host.Backend: never blocks; drops (and logs) when the UI
// does not keep up.
func (b pluginBackend) Emit(ev host.Event) bool {
	p := &b.e.plug
	ue := UIEvent{
		ID: ev.ID, Kind: UIEventKind(ev.Kind), Level: ev.Level, Title: ev.Title, Message: ev.Message,
		URL: ev.URL, Text: ev.Text, Plan: ev.Plan, Deadline: ev.Deadline, Source: contrib.Builtin,
	}
	if ev.Plugin != "" {
		ue.Source = contrib.Plugin(ev.Plugin)
	}
	p.evMu.Lock()
	defer p.evMu.Unlock()
	if p.evClosed || p.events == nil {
		return false
	}
	select {
	case p.events <- ue:
		return true
	default:
		p.dropped++
		slog.Warn("plugins: UI event dropped (the UI is not reading)", "plugin", ev.Plugin, "kind", int(ev.Kind), "dropped", p.dropped)
		return false
	}
}

// Reserved implements plugin.Backend: built-in contribution IDs.
func (b pluginBackend) Reserved(typ, kindID, id string) bool {
	e := b.e
	switch typ {
	case plugin.ContribColumns:
		if id == SecurityColumnID || id == "name" || id == "namespace" || id == "age" ||
			id == MetricsCPUColumnID || id == MetricsMemColumnID || id == MetricsCPURequestColumnID ||
			id == MetricsCPULimitColumnID || id == MetricsMemRequestColumnID || id == MetricsMemLimitColumnID {
			return true
		}
		if k, ok := host.KindByID(nil, kindID); ok {
			for _, c := range e.renderers.For(k).Columns() {
				if c.ID == id {
					return true
				}
			}
		}
		return false
	case plugin.ContribActions:
		if e.opts.Actions != nil {
			if a, ok := e.opts.Actions.Get(id); ok {
				return a.Descriptor().Source.PluginName() == ""
			}
		}
		return false
	case plugin.ContribRules:
		e.plug.reservedOnce.Do(func() {
			e.plug.reservedRules = map[string]bool{}
			for _, r := range posture.DefaultRules(posture.Options{}) {
				e.plug.reservedRules[r.ID()] = true
			}
		})
		return e.plug.reservedRules[id]
	case plugin.ContribFindingsProviders:
		return id == rbac.ProviderID || id == imageProviderID || id == policyReportProviderID || id == gatekeeperProviderID
	case plugin.ContribProblemDetectors:
		return false // built-in detection has no IDs
	case plugin.ContribDetailTabs:
		return slices.Contains(reservedTabs, id)
	case plugin.ContribCommands:
		return slices.Contains(reservedCommands, id)
	case plugin.ContribViews:
		for _, k := range resource.Builtins() {
			if k.Matches(id) {
				return true
			}
		}
		return slices.Contains(reservedCommands, id)
	case plugin.ContribStatusSegments:
		return slices.Contains(reservedSegments, id)
	}
	return false
}

// ContributionsChanged implements plugin.Backend: plugin rules and
// providers are re-registered in every security engine, and lists showing
// plugin columns (before or after) are refreshed.
func (b pluginBackend) ContributionsChanged() {
	e := b.e
	p := &e.plug
	p.secMu.Lock()
	states := make([]*secState, 0, len(p.attached))
	for ss := range p.attached {
		states = append(states, ss)
	}
	p.secMu.Unlock()
	for _, ss := range states {
		e.syncPluginSecurity(ss)
		ss.dependenciesChanged()
	}
	p.nsMu.Lock()
	kinds := p.colKinds
	p.colKinds = map[string]bool{}
	p.nsMu.Unlock()
	st, _ := e.current()
	if st == nil {
		return
	}
	for kindID := range kinds {
		b.NotifyKind(st.name, kindID)
	}
	// Kinds gaining plugin columns.
	if p.mgr != nil {
		for _, kindID := range p.mgr.ColumnKinds() {
			if !kinds[kindID] {
				b.NotifyKind(st.name, kindID)
			}
		}
	}
}

// NotifyKind implements plugin.Backend.
func (b pluginBackend) NotifyKind(contextName, kindID string) {
	sess, ok := b.Session(contextName)
	if !ok || sess == nil || sess.Cache() == nil {
		return
	}
	if k, ok := host.KindByID(sess, kindID); ok {
		sess.Cache().Notify(k)
	}
}

// FindingsChanged implements plugin.Backend.
func (b pluginBackend) FindingsChanged(contextName string, objects []types.UID) {
	e := b.e
	p := &e.plug
	p.secMu.Lock()
	var states []*secState
	for ss := range p.attached {
		if ss.st.name == contextName {
			states = append(states, ss)
		}
	}
	p.secMu.Unlock()
	for _, ss := range states {
		if objects != nil {
			ss.objectsChanged(objects)
		} else {
			ss.dependenciesChanged()
		}
	}
}

// Namespace implements plugin.Backend.
func (b pluginBackend) Namespace() string {
	p := &b.e.plug
	p.nsMu.Lock()
	ns, set := p.ns, p.nsSet
	p.nsMu.Unlock()
	if set {
		return ns
	}
	if st, _ := b.e.current(); st != nil {
		return st.sess.Namespace
	}
	return ""
}

// attachPluginSecurity registers the plugin rules and findings providers
// in a new security engine (called by newSecState).
func (e *engine) attachPluginSecurity(ss *secState) {
	if e.plug.mgr == nil {
		return
	}
	e.plug.secMu.Lock()
	e.plug.attached[ss] = true
	e.plug.secMu.Unlock()
	e.syncPluginSecurity(ss)
}

// syncPluginSecurity replaces the plugin rules and providers of a
// security engine with the current ones.
func (e *engine) syncPluginSecurity(ss *secState) {
	for _, src := range pluginSources(ss) {
		ss.rules.UnregisterSource(src)
		ss.providers.UnregisterSource(src)
	}
	rules, provs := e.plug.mgr.SecurityFor(ss.st.name)
	for _, r := range rules {
		if err := ss.rules.Register(r); err != nil {
			slog.Warn("plugins: cannot register rule", "rule", r.ID(), "source", r.Source(), "err", err)
		}
	}
	for _, p := range provs {
		if err := ss.providers.Register(p); err != nil {
			slog.Warn("plugins: cannot register findings provider", "provider", p.ID(), "source", p.Source(), "err", err)
		}
	}
}

// pluginSources lists the plugin sources registered in a security engine.
func pluginSources(ss *secState) []contrib.Source {
	seen := map[contrib.Source]bool{}
	var out []contrib.Source
	add := func(src contrib.Source) {
		if src.PluginName() != "" && !seen[src] {
			seen[src] = true
			out = append(out, src)
		}
	}
	for _, r := range ss.rules.All() {
		add(r.Source())
	}
	for _, p := range ss.providers.All() {
		add(p.Source())
	}
	return out
}
