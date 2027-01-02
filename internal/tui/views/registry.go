package views

import (
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/audit"
	"github.com/theo-mrn/vigie/internal/core/contrib"
)

// KeyClaimer is implemented by views that use keys the root otherwise
// treats as global ("n" next match in logs, "c" copy…): when ClaimsKey
// is true the key goes to the view first.
type KeyClaimer interface {
	ClaimsKey(msg tea.KeyPressMsg) bool
}

// TickMsg is the root's one-second tick, forwarded to the top view (and
// its detail tabs): views refresh polled data (port-forwards) and expire
// timers (revealed secrets) on it. Nothing else polls.
type TickMsg struct{ Now time.Time }

// Built-in view IDs (palette "Views" entries, msgs.OpenView).
const (
	ViewSecurityOverview = "security-overview"
	ViewMyPermissions    = "my-permissions"
	ViewWhoCan           = "who-can"
	ViewPortForwards     = "port-forwards"
	ViewAudit            = "audit"
	ViewFind             = "find"
	ViewDiff             = "diff"
)

// ViewDef is a view contribution: a screen opened by ID from the palette
// (":sec"), never hard-coded in other views.
type ViewDef struct {
	ID       string
	Title    string
	Detail   string
	Alias    string // palette exact alias (":sec")
	Keywords []string
	Source   contrib.Source
	New      func(env *Env) View
}

// ViewRegistry holds the view contributions, in palette order.
type ViewRegistry struct{ defs []ViewDef }

// Register adds (or replaces, by ID) a view.
func (r *ViewRegistry) Register(d ViewDef) {
	for i, cur := range r.defs {
		if cur.ID == d.ID {
			r.defs[i] = d
			return
		}
	}
	r.defs = append(r.defs, d)
}

// All returns the views in order.
func (r *ViewRegistry) All() []ViewDef { return slices.Clone(r.defs) }

// Lookup returns a view by ID.
func (r *ViewRegistry) Lookup(id string) (ViewDef, bool) {
	for _, d := range r.defs {
		if d.ID == id {
			return d, true
		}
	}
	return ViewDef{}, false
}

// DefaultViews returns the built-in views. audit may be nil (the audit
// view then shows an empty state).
func DefaultViews(rd audit.Reader) *ViewRegistry {
	r := &ViewRegistry{}
	b := contrib.Builtin
	r.Register(ViewDef{ID: ViewCluster, Title: "Cluster", Detail: "CPU, memory and disk of the cluster and its nodes over time",
		Alias: "cluster", Keywords: []string{"cluster", "monitoring", "top", "usage", "cpu", "memory", "disk", "nodes", "volumes", "pvc", "capacity"}, Source: b,
		New: func(e *Env) View { return NewClusterView(e) }})
	r.Register(ViewDef{ID: ViewProblems, Title: "Problems", Detail: "what is failing: pods, workloads, nodes, jobs, events",
		Alias: "problems", Keywords: []string{"problems", "failing", "errors", "issues", "health", "triage", "crash", "broken"}, Source: b,
		New: func(e *Env) View { return NewProblemsView(e) }})
	r.Register(ViewDef{ID: ViewApps, Title: "Apps", Detail: "one card per application, the ones in trouble first",
		Alias: "apps", Keywords: []string{"apps", "cards", "workloads", "overview", "health"}, Source: b,
		New: func(e *Env) View { return NewAppsView(e) }})
	r.Register(ViewDef{ID: ViewTimeline, Title: "Timeline", Detail: "state of each application over time: rollouts, restarts, warnings",
		Alias: "timeline", Keywords: []string{"timeline", "history", "events", "rollouts", "restarts", "when"}, Source: b,
		New: func(e *Env) View { return NewTimelineView(e) }})
	r.Register(ViewDef{ID: ViewFlow, Title: "Flow", Detail: "from the entry points to the applications and what they use",
		Alias: "flow", Keywords: []string{"flow", "map", "graph", "topology", "network", "dependencies", "services"}, Source: b,
		New: func(e *Env) View { return NewFlowView(e) }})
	r.Register(ViewDef{ID: ViewSecurityOverview, Title: "Security overview", Detail: "findings of the namespace by severity",
		Alias: "sec", Keywords: []string{"security", "findings", "posture", "sec"}, Source: b,
		New: func(e *Env) View { return NewSecurityOverview(e) }})
	r.Register(ViewDef{ID: ViewMyPermissions, Title: "My permissions", Detail: "what you can do in the namespace",
		Alias: "can", Keywords: []string{"rbac", "permissions", "access", "auth can-i"}, Source: b,
		New: NewMyPermissions})
	r.Register(ViewDef{ID: ViewWhoCan, Title: "Who can…", Detail: "subjects allowed a verb on a resource",
		Alias: "who", Keywords: []string{"rbac", "who-can", "subjects", "bindings"}, Source: b,
		New: func(e *Env) View { return NewWhoCan(e) }})
	r.Register(ViewDef{ID: ViewPortForwards, Title: "Port-forwards", Detail: "running port-forwards",
		Alias: "pf", Keywords: []string{"port-forward", "forwards", "tunnels"}, Source: b,
		New: func(e *Env) View { return NewPortForwards(e) }})
	r.Register(ViewDef{ID: ViewAudit, Title: "Audit log", Detail: "recent write actions",
		Alias: "audit", Keywords: []string{"audit", "history", "journal"}, Source: b,
		New: func(e *Env) View { return NewAuditView(e, rd) }})
	r.Register(ViewDef{ID: ViewPlugins, Title: "Plugins", Detail: "installed plugins, permissions and state",
		Alias: "plugins", Keywords: []string{"plugins", "extensions", "permissions", "consent", "grant"}, Source: b,
		New: func(e *Env) View { return NewPluginsView(e) }})
	r.Register(ViewDef{ID: ViewFind, Title: "Find", Detail: "search cached resources (name, image, ip, key, label)",
		Alias: "find", Keywords: []string{"find", "search", "grep", "image", "ip"}, Source: b,
		New: func(e *Env) View { return NewFindView(e) }})
	r.Register(ViewDef{ID: ViewDiff, Title: "Diff contexts", Detail: "compare a namespace or resource between two contexts",
		Alias: "diff", Keywords: []string{"diff", "compare", "contexts", "staging", "prod", "drift"}, Source: b,
		New: func(e *Env) View { return NewDiffView(e) }})
	return r
}
