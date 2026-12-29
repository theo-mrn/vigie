package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync/atomic"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/action/builtin"
	"github.com/theo-mrn/vigie/internal/core/audit"
	"github.com/theo-mrn/vigie/internal/core/bundle"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/config"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/plugin"
	pluginbuiltin "github.com/theo-mrn/vigie/internal/core/plugin/builtin"
	"github.com/theo-mrn/vigie/internal/core/plugin/install"
	"github.com/theo-mrn/vigie/internal/core/plugin/store"
	"github.com/theo-mrn/vigie/internal/core/portforward"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security/celrule"
)

// app holds everything built from the flags and the config file.
type app struct {
	cfg     *config.Live
	cfgPath string
	audit   *audit.File
	actions action.Registry
	// commands are the T1 command plugins, swapped on config reload.
	commands *builtin.CommandSet
	engine   engine.Engine
	plugins  *plugin.Manager
}

// configPath resolves the config file: --config, then $XDG_CONFIG_HOME, then
// ~/.config/vigie/config.yaml when it exists (CLI users on macOS expect it
// there rather than in ~/Library/Application Support), then the XDG default.
func configPath(flag string) string {
	if flag != "" {
		return flag
	}
	if os.Getenv("XDG_CONFIG_HOME") == "" {
		if home, err := os.UserHomeDir(); err == nil {
			p := filepath.Join(home, ".config", "vigie", "config.yaml")
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	return config.Path()
}

// buildApp loads the config, opens the audit log and builds the engine.
// It connects to the initial context (auth plugins may prompt on the
// terminal at this point, before the TUI takes the screen).
func buildApp(ctx context.Context, o options) (*app, error) {
	a := &app{cfgPath: configPath(o.configFile)}
	cfg, err := config.Load(a.cfgPath)
	if err != nil {
		return nil, fmt.Errorf("load config %s: %w", a.cfgPath, err)
	}
	a.cfg = config.NewLive(cfg)

	a.audit, err = audit.Open(audit.Options{})
	if err != nil {
		return nil, fmt.Errorf("open audit log: %w", err)
	}

	var eng atomic.Pointer[engine.Engine]
	a.actions = action.NewRegistry()
	a.commands = registerBuiltinActions(a.actions, a.cfg, &eng)
	exec := action.NewExecutor(a.actions, action.ExecutorOptions{
		Guard:          action.GuardFromPolicy(a.cfg.ContextPolicy()),
		GlobalReadOnly: o.readonly,
		Audit:          a.audit,
		Session: func(contextName string) (clusterName, user string) {
			e := eng.Load()
			if e == nil {
				return "", ""
			}
			ctxs, err := (*e).Contexts()
			if err != nil {
				return "", ""
			}
			for _, c := range ctxs {
				if c.Name == contextName {
					return c.Cluster, c.User
				}
			}
			return "", ""
		},
	})

	plugins := buildPlugins(cfg, a.actions, exec, o.kubeconfig)
	a.plugins = plugins
	e, err := engine.New(engine.Options{
		Plugins:            plugins,
		Kubeconfig:         o.kubeconfig,
		KubeconfigDiscover: cfg.Kubeconfig.DiscoverGlobs(),
		StartOffline:       o.startOffline,
		Context:            o.context,
		Namespace:          o.namespace,
		ContextPolicy:      a.cfg.ContextPolicy(),
		PortForwardProfiles: func(name string) []engine.PortForwardProfileSpec {
			cs := a.cfg.Get().Context(name)
			if len(cs.PortForwardProfiles) == 0 {
				return nil
			}
			names := make([]string, 0, len(cs.PortForwardProfiles))
			for k := range cs.PortForwardProfiles {
				names = append(names, k)
			}
			sort.Strings(names)
			out := make([]engine.PortForwardProfileSpec, 0, len(names))
			for _, n := range names {
				entries := cs.PortForwardProfiles[n]
				specs := make([]engine.PortForwardEntrySpec, len(entries))
				for i, en := range entries {
					specs[i] = engine.PortForwardEntrySpec{
						Namespace: en.Namespace, Kind: en.Kind, Name: en.Name,
						LocalPort: en.LocalPort, RemotePort: en.RemotePort,
					}
				}
				out = append(out, engine.PortForwardProfileSpec{Name: n, Entries: specs})
			}
			return out
		},
		ReadOnly:          o.readonly,
		ImpersonateUser:   o.impersonateUser,
		ImpersonateGroups: o.impersonateGroups,
		Actions:           a.actions,
		Executor:          exec,
		CacheIdleTTL:      cfg.Cache.IdleTTL,
		SessionIdleTTL:    cfg.Cache.SessionIdleTTL,
		LogBufferLines:    cfg.Logs.BufferLines,
		Metrics:           engine.MetricsOptions{Interval: cfg.UI.MetricsInterval, Background: true},
		Security: engine.SecurityOptions{
			AllowedRegistries: cfg.Security.AllowedRegistries,
			ExcludeNamespaces: cfg.Security.ExcludeNamespaces,
			DisabledRules:     cfg.Security.DisabledRules,
			CustomRules:       convertCustomRules(cfg.Security.CustomRules),
			RuleFiles:         cfg.Security.RuleFiles,
			Trivy:             engine.TrivyOptions{Enabled: cfg.Security.Trivy.Enabled, CacheTTL: cfg.Security.Trivy.CacheTTL},
		},
	})
	if err != nil {
		_ = a.audit.Close()
		return nil, err
	}
	eng.Store(&e)
	a.engine = e
	return a, nil
}

// buildPlugins builds the plugin manager: installed plugins from the
// plugin store (config plugins.requireSigned and plugins.disabled apply)
// and the built-in plugins served in-process. A store that cannot be
// opened only disables installed plugins. engine.New attaches the manager
// (discovery and registration; nothing is started before first use) and
// engine.Close stops the plugins.
func buildPlugins(cfg *config.Config, reg action.Registry, exec action.Executor, kubeconfig string) *plugin.Manager {
	var st store.Store
	s, err := newPluginStore(store.Options{RequireSigned: cfg.Plugins.RequireSigned})
	if err != nil {
		slog.Warn("plugin store unavailable: installed plugins disabled", "err", err)
	} else {
		st = s
	}
	builtins, err := pluginbuiltin.Plugins()
	if err != nil {
		slog.Warn("built-in plugins disabled", "err", err)
	}
	return plugin.New(plugin.Options{
		Store:         st,
		Actions:       reg,
		Executor:      exec,
		RequireSigned: cfg.Plugins.RequireSigned,
		Disabled:      cfg.Plugins.Disabled,
		Settings:      cfg.Plugins.SettingsJSON(),
		Builtins:      builtins,
		Kubeconfig:    kubeconfig,
		CacheDir:      wasmCacheDir(),
		Sigstore:      install.DefaultPluginSigstore().Verify,
	})
}

// wasmCacheDir is where compiled wasm plugins are kept ("": no cache).
func wasmCacheDir() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "vigie", "wasm")
}

// watchConfig applies config changes live; invalid files keep the previous
// config and are reported through onError.
func (a *app) watchConfig(ctx context.Context, onError func(error)) {
	updates, err := config.Watch(ctx, a.cfgPath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("config watch disabled", "err", err)
		}
		return
	}
	go func() {
		for u := range updates {
			switch {
			case u.Err != nil:
				slog.Warn("config reload failed", "err", u.Err)
				if onError != nil {
					onError(u.Err)
				}
			case u.Config != nil:
				a.cfg.Set(u.Config)
				a.reloadCommands(u.Config)
				a.reloadPluginSettings(u.Config)
				slog.Info("config reloaded", "path", a.cfgPath)
			}
		}
	}()
}

func (a *app) Close() {
	if a.engine != nil {
		a.engine.Close()
	}
	if a.audit != nil {
		_ = a.audit.Close()
	}
}

// registerBuiltinActions registers the built-in actions and the T1 command
// plugins of the config. Actions are registered before the engine exists
// (the executor needs the registry): they reach the cluster through eng,
// set once engine.New returned. The returned set re-registers the T1
// commands on config reload (nil if it could not be built).
func registerBuiltinActions(reg action.Registry, liveCfg *config.Live, eng *atomic.Pointer[engine.Engine]) *builtin.CommandSet {
	access := lazyAccess{eng: eng}
	deps := builtin.Deps{Sessions: access.session, PortForwards: access, Bundle: access.exportBundle, Config: liveCfg.Get}
	if err := builtin.Register(reg, deps); err != nil {
		slog.Warn("some actions could not be registered", "err", err)
	}
	set, err := builtin.NewCommandSet(reg, deps)
	if err != nil {
		slog.Warn("plugin commands disabled", "err", err)
		return nil
	}
	if err := set.Replace(liveCfg.Get().Plugins.Commands); err != nil {
		slog.Warn("some plugin commands could not be registered", "err", err)
	}
	return set
}

// reloadCommands swaps the T1 command plugins for those of a new, valid
// config (invalid configs never reach here: the previous set stays).
func (a *app) reloadCommands(cfg *config.Config) {
	if a.commands == nil || cfg == nil {
		return
	}
	if err := a.commands.Replace(cfg.Plugins.Commands); err != nil {
		slog.Warn("some plugin commands could not be registered", "err", err)
	}
}

// reloadPluginSettings restarts the plugins whose settings changed.
func (a *app) reloadPluginSettings(cfg *config.Config) {
	if a.plugins == nil {
		return
	}
	if err := a.plugins.SetSettings(cfg.Plugins.SettingsJSON()); err != nil {
		slog.Warn("plugin settings not applied", "err", err)
	}
}

// lazyAccess resolves engine.ClusterAccess when an action runs.
type lazyAccess struct {
	eng *atomic.Pointer[engine.Engine]
}

var errEngineNotReady = errors.New("engine not ready")

func (l lazyAccess) access() (engine.ClusterAccess, error) {
	e := l.eng.Load()
	if e == nil {
		return nil, errEngineNotReady
	}
	ca, ok := (*e).(engine.ClusterAccess)
	if !ok {
		return nil, fmt.Errorf("%w: no cluster access", errEngineNotReady)
	}
	return ca, nil
}

func (l lazyAccess) session(ctx context.Context, name string) (*cluster.Session, error) {
	ca, err := l.access()
	if err != nil {
		return nil, err
	}
	return ca.ClusterSession(ctx, name)
}

// Start implements builtin.Forwarder on the engine's port-forward manager.
func (l lazyAccess) Start(req portforward.Request) (portforward.Info, error) {
	ca, err := l.access()
	if err != nil {
		return portforward.Info{}, err
	}
	return ca.PortForwarder().Start(req)
}

func (l lazyAccess) exportBundle(ctx context.Context, _ string, ref resource.Ref) (bundle.Result, error) {
	e := l.eng.Load()
	if e == nil {
		return bundle.Result{}, errEngineNotReady
	}
	return (*e).ExportIncidentBundle(ctx, ref)
}

func convertCustomRules(in []config.CustomRule) []celrule.RuleSpec {
	if len(in) == 0 {
		return nil
	}
	out := make([]celrule.RuleSpec, len(in))
	for i, r := range in {
		out[i] = celrule.RuleSpec{
			ID:         r.ID,
			Title:      r.Title,
			Severity:   r.Severity,
			Kinds:      r.Kinds,
			Expression: r.Expression,
			Message:    r.Message,
			Fix:        r.Fix,
		}
	}
	return out
}
