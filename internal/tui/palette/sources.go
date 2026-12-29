// Package palette is the command palette (Ctrl+K and ":", ARCHITECTURE.md
// §6.3). Entries come from a registry of sources (kinds, namespaces,
// contexts, actions applicable to the selection, global commands…) so that
// nothing is hard-coded in views and plugins can contribute (§9.11 #1).
package palette

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/keys"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
)

// Categories, in display order when the query is empty.
const (
	CatRecent     = "Recent"
	CatActions    = "Actions"
	CatResources  = "Resources"
	CatViews      = "Views"
	CatNamespaces = "Namespaces"
	CatContexts   = "Contexts"
	CatCommands   = "Commands"
)

var categoryOrder = []string{CatRecent, CatActions, CatViews, CatResources, CatNamespaces, CatContexts, CatCommands}

// Entry is one item of the palette.
type Entry struct {
	ID       string // stable, used by the history: "kind:pods", "ns:payments"…
	Title    string
	Category string
	Detail   string   // secondary text after the title
	Hint     string   // shortcut shown on the right
	Keywords []string // extra strings matched by the query (aliases…)
	Aliases  []string // user aliases (config): an exact match wins
	Source   contrib.Source
	Danger   bool
	Msg      tea.Msg // dispatched when the entry is chosen
}

// Context is what sources know about the UI when the palette opens.
type Context struct {
	Engine    engine.Engine
	Session   engine.SessionInfo
	Namespace string
	Kind      resource.Kind
	HasKind   bool
	Selection []resource.Ref
	Keys      *keys.KeyMap
	// Pinned are the contexts watched in the background.
	Pinned []string
	// Aliases are the user aliases (config `aliases`), alias → target.
	Aliases map[string]string
	// CommandHint returns the key shown for a global command ("" = its
	// default hint): commands are rebindable through config `keys`.
	CommandHint func(id string) string
}

// Source contributes entries.
type Source interface {
	ID() string
	Entries(ctx Context) []Entry
}

// Registry holds the sources, in registration order.
type Registry struct{ sources []Source }

// Register adds a source; a source with the same ID is replaced.
func (r *Registry) Register(s Source) {
	for i, cur := range r.sources {
		if cur.ID() == s.ID() {
			r.sources[i] = s
			return
		}
	}
	r.sources = append(r.sources, s)
}

// Unregister removes a source.
func (r *Registry) Unregister(id string) {
	r.sources = slices.DeleteFunc(r.sources, func(s Source) bool { return s.ID() == id })
}

// Entries collects the entries of every source, with the user aliases
// attached (see ApplyAliases).
func (r *Registry) Entries(ctx Context) []Entry {
	var out []Entry
	for _, s := range r.sources {
		out = append(out, s.Entries(ctx)...)
	}
	ApplyAliases(out, ctx.Aliases, ctx)
	return out
}

// DefaultRegistry returns the built-in sources plus the given views and
// commands.
func DefaultRegistry(views []View, cmds []Command) *Registry {
	r := &Registry{}
	r.Register(ActionsSource{})
	r.Register(ViewsSource{Views: views})
	r.Register(KindsSource{})
	r.Register(NamespacesSource{})
	r.Register(ContextsSource{})
	r.Register(CommandsSource{Commands: cmds})
	r.Register(WatchdogSource{})
	r.Register(PortForwardProfilesSource{})
	r.Register(ContribViewsSource{})
	r.Register(ContribCommandsSource{})
	return r
}

// KindsSource lists the kinds the user may list (eng.Kinds()).
type KindsSource struct{}

// ID implements Source.
func (KindsSource) ID() string { return "kinds" }

// Entries implements Source.
func (KindsSource) Entries(ctx Context) []Entry {
	kinds := ctx.Engine.Kinds()
	out := make([]Entry, 0, len(kinds))
	for _, k := range kinds {
		gv := k.GVR.Version
		if k.GVR.Group != "" {
			gv = k.GVR.Group + "/" + k.GVR.Version
		}
		if k.CRD {
			gv += " · CRD"
		}
		hint := ""
		if len(k.Aliases) > 0 {
			hint = ":" + k.Aliases[0]
		}
		kw := append([]string{k.ID(), k.GVR.Resource, k.Singular, k.GVK.Kind}, k.Aliases...)
		out = append(out, Entry{
			ID: "kind:" + k.ID(), Title: k.Title(), Category: CatResources, Detail: gv, Hint: hint,
			Keywords: kw, Source: contrib.Builtin, Msg: msgs.OpenKind{Kind: k},
		})
	}
	return out
}

// NamespacesSource lists namespaces (eng.Namespaces()), plus "all".
type NamespacesSource struct{}

// ID implements Source.
func (NamespacesSource) ID() string { return "namespaces" }

// Entries implements Source.
func (NamespacesSource) Entries(ctx Context) []Entry {
	cur := func(ns string) string {
		if ns == ctx.Namespace {
			return "current"
		}
		return ""
	}
	out := []Entry{{
		ID: "ns:*", Title: "All namespaces", Category: CatNamespaces, Hint: cur(engine.AllNamespaces),
		Keywords: []string{"all", "-A", "*"}, Msg: msgs.SwitchNamespace{Namespace: engine.AllNamespaces},
	}}
	nss, err := ctx.Engine.Namespaces()
	if err != nil {
		return out
	}
	for _, ns := range nss {
		out = append(out, Entry{
			ID: "ns:" + ns, Title: ns, Category: CatNamespaces, Hint: cur(ns),
			Msg: msgs.SwitchNamespace{Namespace: ns},
		})
	}
	return out
}

// ContextsSource lists kubeconfig contexts (eng.Contexts()).
type ContextsSource struct{}

// ID implements Source.
func (ContextsSource) ID() string { return "contexts" }

// Entries implements Source.
func (ContextsSource) Entries(ctx Context) []Entry {
	cs, err := ctx.Engine.Contexts()
	if err != nil {
		return nil
	}
	out := make([]Entry, 0, len(cs))
	for _, c := range cs {
		detail := c.Cluster
		keywords := []string{c.Cluster}
		if c.Source != "" {
			// A discovered kubeconfig file: say which one, and let its
			// name find the context ("wl-config").
			base := filepath.Base(c.Source)
			detail += " · " + base
			keywords = append(keywords, base)
		}
		if c.Protected {
			detail += " · protected"
		}
		if c.ReadOnly {
			detail += " · read-only"
		}
		hint := ""
		if c.Active {
			hint = "active"
		}
		out = append(out, Entry{
			ID: "ctx:" + c.Name, Title: c.Name, Category: CatContexts, Detail: detail, Hint: hint,
			Keywords: keywords, Danger: c.Protected, Msg: msgs.SwitchContext{Name: c.Name},
		})
	}
	if ctx.Engine != nil {
		if sess, err := ctx.Engine.Session(); err == nil {
			out = append(out, Entry{
				ID: "ctx:impersonate", Title: "Impersonate ServiceAccount / User…", Category: CatContexts,
				Detail:   "temporarily switch identity on " + sess.Context + " (read-only)",
				Keywords: []string{"impersonate", "as", "serviceaccount", "rbac", "user"},
				Msg:      msgs.PromptImpersonate{},
			})
			if sess.Impersonating != "" || len(sess.ImpersonateGroups) > 0 {
				out = append(out, Entry{
					ID: "ctx:impersonate:clear", Title: "Stop impersonation (return to real user)", Category: CatContexts,
					Detail:   "restore " + sess.User + " on " + sess.Context,
					Keywords: []string{"impersonate", "stop", "clear", "reset", "user"},
					Msg:      msgs.ClearImpersonation{},
				})
			}
		}
	}
	return out
}

// ActionsSource lists the actions applicable to the current kind
// (eng.Actions), for the current selection.
type ActionsSource struct{}

// ID implements Source.
func (ActionsSource) ID() string { return "actions" }

// Entries implements Source.
func (ActionsSource) Entries(ctx Context) []Entry {
	if !ctx.HasKind || len(ctx.Selection) == 0 {
		return nil
	}
	ds := ctx.Engine.Actions(ctx.Kind)
	out := make([]Entry, 0, len(ds))
	target := ctx.Selection[0].Name
	if len(ctx.Selection) > 1 {
		target = fmt.Sprintf("%d selected", len(ctx.Selection))
	}
	for _, d := range ds {
		if len(ctx.Selection) > 1 && !d.Multi || !keys.Listed(d) {
			continue
		}
		hint := ""
		if ctx.Keys != nil {
			if ks := ctx.Keys.ActionKeys(d); len(ks) > 0 {
				hint = ctx.Keys.Label(ks[0])
			}
		}
		out = append(out, Entry{
			ID: "action:" + d.ID, Title: d.Title, Category: CatActions, Detail: target, Hint: hint,
			Keywords: []string{d.ID, strings.ToLower(ctx.Kind.GVK.Kind)}, Source: d.Source,
			Danger: d.Destructive, Msg: msgs.RunAction{Action: d},
		})
	}
	return out
}

// View is a screen contributed to the palette ("Security overview").
type View struct {
	ID       string
	Title    string
	Detail   string
	Alias    string // exact alias: ":sec"
	Keywords []string
	Source   contrib.Source
}

// ViewsSource lists the screens of the view registry.
type ViewsSource struct{ Views []View }

// ID implements Source.
func (ViewsSource) ID() string { return "views" }

// Entries implements Source.
func (s ViewsSource) Entries(Context) []Entry {
	out := make([]Entry, 0, len(s.Views))
	for _, v := range s.Views {
		hint := ""
		kw := v.Keywords
		if v.Alias != "" {
			hint = ":" + v.Alias
			kw = append([]string{v.Alias}, kw...)
		}
		out = append(out, Entry{
			ID: "view:" + v.ID, Title: v.Title, Category: CatViews, Detail: v.Detail, Hint: hint,
			Keywords: kw, Source: v.Source, Msg: msgs.OpenView{ID: v.ID},
		})
	}
	return out
}

// Command is a global command contributed to the palette.
type Command struct {
	ID       string
	Title    string
	Hint     string
	Keywords []string
	Source   contrib.Source
	Msg      tea.Msg
}

// CommandsSource lists global commands.
type CommandsSource struct{ Commands []Command }

// ID implements Source.
func (CommandsSource) ID() string { return "commands" }

// Entries implements Source.
func (s CommandsSource) Entries(ctx Context) []Entry {
	out := make([]Entry, 0, len(s.Commands))
	for _, c := range s.Commands {
		hint := c.Hint
		if ctx.CommandHint != nil {
			if h := ctx.CommandHint(c.ID); h != "" {
				hint = h
			}
		}
		out = append(out, Entry{
			ID: "cmd:" + c.ID, Title: c.Title, Category: CatCommands, Hint: hint,
			Keywords: c.Keywords, Source: c.Source, Msg: c.Msg,
		})
	}
	return out
}

// ContribCommandsSource lists the commands contributed through the engine
// (eng.Commands: plugins, and built-ins registered there). Entries carry
// their Source, shown as an origin badge.
type ContribCommandsSource struct{}

// ID implements Source.
func (ContribCommandsSource) ID() string { return "contrib-commands" }

// Entries implements Source.
func (ContribCommandsSource) Entries(ctx Context) []Entry {
	cmds := ctx.Engine.Commands()
	out := make([]Entry, 0, len(cmds))
	for _, c := range cmds {
		hint := ""
		if c.Key != "" {
			hint = c.Key
			if ctx.Keys != nil {
				hint = ctx.Keys.Label(c.Key)
			}
		}
		kw := []string{c.ID}
		if name := c.Source.PluginName(); name != "" {
			kw = append(kw, name, "plugin")
		}
		out = append(out, Entry{
			ID: "contrib-cmd:" + c.ID, Title: c.Title, Category: CatCommands, Hint: hint,
			Keywords: kw, Source: c.Source, Msg: msgs.RunCommand{ID: c.ID, Title: c.Title, Source: c.Source},
		})
	}
	return out
}

// ContribViewsSource lists the views contributed through the engine
// (eng.Views), in the "Views" category.
type ContribViewsSource struct{}

// ID implements Source.
func (ContribViewsSource) ID() string { return "contrib-views" }

// Entries implements Source.
func (ContribViewsSource) Entries(ctx Context) []Entry {
	vs := ctx.Engine.Views()
	out := make([]Entry, 0, len(vs))
	for _, v := range vs {
		kw := []string{v.ID}
		if name := v.Source.PluginName(); name != "" {
			kw = append(kw, name, "plugin")
		}
		hint := ""
		if v.Alias != "" {
			kw, hint = append(kw, v.Alias), ":"+v.Alias
		}
		out = append(out, Entry{
			ID: "contrib-view:" + v.ID, Title: v.Title, Category: CatViews, Hint: hint,
			Keywords: kw, Source: v.Source, Msg: msgs.OpenContribView{ID: v.ID, Title: v.Title, Source: v.Source},
		})
	}
	return out
}

// WatchdogSource pins contexts to the watchdog, or unpins them. It is apart
// from ContextsSource so that the context picker lists contexts only.
type WatchdogSource struct{}

// ID implements Source.
func (WatchdogSource) ID() string { return "watchdog" }

// Entries implements Source.
func (WatchdogSource) Entries(ctx Context) []Entry {
	cs, err := ctx.Engine.Contexts()
	if err != nil {
		return nil
	}
	known := make(map[string]bool, len(cs))
	out := make([]Entry, 0, len(cs))
	add := func(name string) {
		e := Entry{
			ID: "ctx:pin:" + name, Title: "Watchdog: pin " + name, Category: CatCommands,
			Keywords: []string{"watchdog", "pin", "monitor"}, Msg: msgs.PinContext{Name: name},
		}
		if slices.Contains(ctx.Pinned, name) {
			e.ID, e.Title, e.Msg = "ctx:unpin:"+name, "Watchdog: unpin "+name, msgs.UnpinContext{Name: name}
			e.Keywords = []string{"watchdog", "unpin", "remove"}
		}
		out = append(out, e)
	}
	for _, c := range cs {
		known[c.Name] = true
		add(c.Name)
	}
	for _, name := range ctx.Pinned {
		if !known[name] { // gone from the kubeconfig: still removable
			add(name)
		}
	}
	return out
}

// PortForwardProfilesSource exposes start/stop entries for port-forward
// profiles configured on the active context.
type PortForwardProfilesSource struct{}

// ID implements Source.
func (PortForwardProfilesSource) ID() string { return "pf-profiles" }

// Entries implements Source.
func (PortForwardProfilesSource) Entries(ctx Context) []Entry {
	profs := ctx.Engine.PortForwardProfiles()
	if len(profs) == 0 {
		return nil
	}
	active := map[string]bool{}
	for _, pf := range ctx.Engine.PortForwards() {
		if pf.Profile != "" && (pf.Active || pf.Reconnecting) {
			active[pf.Profile] = true
		}
	}
	out := make([]Entry, 0, len(profs)*2)
	for _, p := range profs {
		out = append(out, Entry{
			ID:       "pf-profile:start:" + p.Name,
			Title:    "Start port-forward profile: " + p.Name,
			Category: CatCommands,
			Keywords: []string{"port-forward", "pf", "profile", "tunnel", p.Name},
			Msg:      msgs.StartPortForwardProfile{Name: p.Name},
		})
		if active[p.Name] {
			out = append(out, Entry{
				ID:       "pf-profile:stop:" + p.Name,
				Title:    "Stop port-forward profile: " + p.Name,
				Category: CatCommands,
				Keywords: []string{"port-forward", "pf", "profile", "stop", p.Name},
				Msg:      msgs.StopPortForwardProfile{Name: p.Name},
			})
		}
	}
	return out
}
