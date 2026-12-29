// Package plugin is the plugin manager (ARCHITECTURE.md §9.10): it
// discovers installed plugins through the plugin store, decides which may
// run (grants, hashes, signatures, config), registers their static
// contributions in Vigie's registries without starting anything (actions
// in the action registry, columns, rules and findings providers, tabs,
// commands, views and status segments), enforces the ID collision rules of
// ADR 0007, and routes every hook to a supervised host.Instance, started
// on first need.
//
// The engine owns the Manager (engine.Options.Plugins) and serves its
// contributions through engine.Engine (List columns, Findings, Actions,
// Contributions). The manager never imports the engine: the engine
// implements Backend.
package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/plugin/host"
	"github.com/theo-mrn/vigie/internal/core/plugin/store"
	"github.com/theo-mrn/vigie/internal/core/plugin/wasm"
	"github.com/theo-mrn/vigie/internal/version"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// Contribution types, as named in manifests and in Backend.Reserved.
const (
	ContribColumns           = "columns"
	ContribActions           = "actions"
	ContribDetailTabs        = "detailTabs"
	ContribRules             = "rules"
	ContribFindingsProviders = "findingsProviders"
	ContribProblemDetectors  = "problemDetectors"
	ContribCommands          = "commands"
	ContribViews             = "views"
	ContribStatusSegments    = "statusSegments"
)

// ErrUnknownPlugin is returned for a plugin name that is not installed.
var ErrUnknownPlugin = errors.New("unknown plugin")

// Backend is what the manager needs from the engine.
type Backend interface {
	host.Backend
	// Reserved reports whether a contribution ID of a type is taken by a
	// built-in feature (ADR 0007 #5). kindID is set for columns (the kind
	// the column is added to) and empty otherwise; for views, id is also
	// checked for aliases.
	Reserved(contribution, kindID, id string) bool
	// ContributionsChanged is called after plugin contributions changed
	// (enable, disable, grant): the engine refreshes its lists and its
	// security registries.
	ContributionsChanged()
	// NotifyKind wakes up the list subscribers of a kind in a context
	// (plugin column cells or findings arrived). It must not block.
	NotifyKind(contextName, kindID string)
	// FindingsChanged tells the engine that plugin findings of a context
	// changed (security/check results or a provider refresh): the SEC
	// badges of the objects are re-evaluated, all of them when objects is
	// nil. It must not block.
	FindingsChanged(contextName string, objects []types.UID)
	// Namespace returns the namespace the user is looking at ("" = all).
	Namespace() string
}

// Builtin is a plugin shipped with Vigie and served in-process over the
// real protocol (dogfooding, ARCHITECTURE.md §9.1). It is granted its
// manifest's permissions.
type Builtin struct {
	Manifest *manifest.Manifest
	Serve    host.ServeFunc
}

// Options configures New.
type Options struct {
	// Store lists installed plugins and records grants (nil: built-in
	// plugins only).
	Store store.Store
	// Actions and Executor are the action registry and the single write
	// path: plugin actions are registered in Actions and plugin writes are
	// executed by Executor (guard rails, audit).
	Actions  action.Registry
	Executor action.Executor
	// RequireSigned refuses unsigned plugins (config plugins.requireSigned).
	RequireSigned bool
	// Disabled lists plugins disabled in config.yaml (plugins.disabled).
	Disabled []string
	// Settings are the plugins' own settings (config plugins.settings), each
	// a JSON object. SetSettings changes them.
	Settings map[string]json.RawMessage
	// Builtins are the in-process plugins shipped with Vigie.
	Builtins []Builtin
	// IdleTimeout stops idle plugins (default host.DefaultIdleTimeout).
	IdleTimeout time.Duration
	// VigieVersion is announced to plugins and checked against manifests
	// (default version.Version; "dev" and pre-releases satisfy any
	// constraint, ADR 0007 #8).
	VigieVersion string
	// Kubeconfig is passed as KUBECONFIG to plugins granted the dangerous
	// "kubeconfig" permission ("" = $KUBECONFIG, else ~/.kube/config).
	Kubeconfig string
	// CacheDir keeps the compiled modules of wasm plugins ("": compiled
	// at each start, about a second).
	CacheDir string
	// Limits overrides the protocol limits (tests).
	Limits *protocol.Limits
	// Exec overrides k8s/exec (tests).
	Exec host.ExecFunc
	// Sigstore serves sigstore/verify (nil: unavailable to plugins).
	Sigstore host.SigstoreFunc
	// Environ returns the environment filtered for plugins (default os.Environ).
	Environ func() []string
	// Logger receives diagnostics (default slog.Default()).
	Logger *slog.Logger
}

// Manager discovers plugins, registers their contributions and runs them.
// It is safe for concurrent use.
type Manager struct {
	opts Options
	log  *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.RWMutex
	backend  Backend
	shared   *host.Shared
	entries  map[string]*entry
	set      *contribSet
	closed   bool
	attached bool

	columns   *cellCache
	checks    *checkCache
	providers *providerCache
	segments  *segmentCache
	problems  *problemsCache
	turns     turns
	rows      rowCache
}

// entry is one known plugin (installed or built-in).
type entry struct {
	name      string
	builtin   *Builtin
	installed *store.Installed
	manifest  *manifest.Manifest

	kind        entryKind
	detail      string
	granted     []string
	fingerprint string
	inst        *host.Instance
	last        *host.Instance // kept for its logs after a disable
	warnings    []string
	counts      map[string]int
	offSession  bool // built-in disabled for the session
}

type entryKind int

const (
	kindActive entryKind = iota
	kindDisabled
	kindNeedsGrant
	kindInvalid
)

// New returns a manager. Nothing is discovered nor started until Attach.
func New(opts Options) *Manager {
	if opts.VigieVersion == "" {
		opts.VigieVersion = version.Version
	}
	if opts.Environ == nil {
		opts.Environ = os.Environ
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		opts: opts, log: opts.Logger.With("component", "plugins"),
		ctx: ctx, cancel: cancel,
		entries: map[string]*entry{}, set: &contribSet{},
	}
	m.columns = newCellCache(m)
	m.checks = newCheckCache(m)
	m.providers = newProviderCache(m)
	m.segments = newSegmentCache(m)
	m.problems = newProblemsCache(m)
	return m
}

// Attach connects the manager to the engine, discovers the plugins and
// registers their contributions. It is called once by engine.New.
func (m *Manager) Attach(b Backend) error {
	m.mu.Lock()
	if m.attached {
		m.mu.Unlock()
		return errors.New("plugin manager already attached")
	}
	m.attached = true
	m.backend = b
	m.shared = host.NewShared(host.SharedOptions{
		Backend: b, Actions: m.opts.Actions, Executor: m.opts.Executor,
		VigieVersion: m.opts.VigieVersion, Limits: m.opts.Limits, Exec: m.opts.Exec, Sigstore: m.opts.Sigstore, Logger: m.opts.Logger,
	})
	m.mu.Unlock()
	_, err := m.Discover()
	m.rebuild()
	return err
}

// SetSettings replaces the plugins' own settings (config.yaml was edited):
// the plugins whose settings changed are restarted.
func (m *Manager) SetSettings(settings map[string]json.RawMessage) error {
	m.mu.Lock()
	same := maps.EqualFunc(m.opts.Settings, settings, func(a, b json.RawMessage) bool { return bytes.Equal(a, b) })
	m.opts.Settings = settings
	attached := m.attached
	m.mu.Unlock()
	if same || !attached {
		return nil
	}
	_, err := m.Discover()
	m.rebuild()
	return err
}

// Shared returns the state shared by plugin instances (nil before Attach).
func (m *Manager) Shared() *host.Shared {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.shared
}

// Discover reads the installed plugins and plugins.lock and decides which
// plugins may run. Running plugins whose files, grants or status changed
// are stopped. It returns the manifests of every known plugin.
func (m *Manager) Discover() ([]*manifest.Manifest, error) {
	var installed []store.Installed
	var serr error
	if m.opts.Store != nil {
		installed, serr = m.opts.Store.Installed()
		if serr != nil {
			serr = fmt.Errorf("discover plugins: %w", serr)
			m.log.Warn("cannot list installed plugins", "err", serr)
		}
	}
	var stale []*host.Instance
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("plugin manager closed")
	}
	next := map[string]*entry{}
	for i := range m.opts.Builtins {
		b := &m.opts.Builtins[i]
		if b.Manifest == nil {
			continue
		}
		e := m.entries[b.Manifest.Name]
		if e == nil || e.builtin == nil {
			e = m.builtinEntry(b)
		}
		e.kind, e.detail = kindActive, ""
		if e.offSession {
			e.kind, e.detail = kindDisabled, "disabled for this session"
		} else if slices.Contains(m.opts.Disabled, e.name) {
			e.kind, e.detail = kindDisabled, "disabled in config.yaml (plugins.disabled)"
		}
		next[e.name] = e
	}
	for i := range installed {
		ins := installed[i]
		if _, taken := next[ins.Name]; taken {
			m.log.Warn("installed plugin has the name of a built-in plugin: ignored", "plugin", ins.Name)
			continue
		}
		e := m.classify(ins)
		if old := m.entries[ins.Name]; old != nil && old.builtin == nil && old.fingerprint == e.fingerprint {
			old.installed, old.manifest = e.installed, e.manifest
			next[ins.Name] = old
			continue
		} else if old != nil && old.inst != nil {
			stale = append(stale, old.inst)
			e.last = old.inst
		}
		next[ins.Name] = e
	}
	for name, old := range m.entries {
		if _, ok := next[name]; !ok && old.inst != nil {
			stale = append(stale, old.inst)
		}
	}
	for _, e := range next {
		if e.kind != kindActive && e.inst != nil {
			stale = append(stale, e.inst)
			e.last, e.inst = e.inst, nil
		}
		if e.kind == kindActive && e.inst == nil {
			if err := m.newInstanceLocked(e); err != nil {
				e.kind, e.detail = kindInvalid, err.Error()
			}
		}
	}
	m.entries = next
	manifests := make([]*manifest.Manifest, 0, len(next))
	for _, name := range m.orderLocked() {
		if mf := next[name].manifest; mf != nil {
			manifests = append(manifests, mf)
		}
	}
	m.mu.Unlock()
	for _, in := range stale {
		in.Close()
	}
	return manifests, serr
}

func (m *Manager) builtinEntry(b *Builtin) *entry {
	return &entry{
		name: b.Manifest.Name, builtin: b, manifest: b.Manifest,
		granted: slices.Clone(b.Manifest.Permissions), fingerprint: "builtin",
	}
}

// classify decides what an installed plugin may do.
func (m *Manager) classify(ins store.Installed) *entry {
	e := &entry{name: ins.Name, installed: &ins, manifest: ins.Manifest}
	e.fingerprint = strings.Join([]string{
		ins.Dir, ins.Entrypoint, ins.Lock.Version, ins.Lock.ManifestSHA256, ins.Lock.BinarySHA256,
		strings.Join(ins.Lock.Granted, ","), fmt.Sprint(ins.Status, ins.Lock.Enabled, ins.Lock.Signed),
		string(m.opts.Settings[ins.Name]),
	}, "\x00")
	set := func(k entryKind, detail string) { e.kind, e.detail = k, detail }
	mf := ins.Manifest
	switch {
	case mf == nil || ins.Status == store.StatusInvalid:
		set(kindInvalid, orDefault(ins.Detail, "invalid or incompatible manifest"))
	case ins.Status == store.StatusMissingBinary:
		set(kindInvalid, orDefault(ins.Detail, "no executable for "+runtime.GOOS+"/"+runtime.GOARCH))
	case ins.Status == store.StatusHashMismatch:
		set(kindNeedsGrant, orDefault(ins.Detail, "the plugin files changed since you granted it")+
			": review it and grant it again")
	case ins.Status == store.StatusNeedsGrant:
		d := orDefault(ins.Detail, "permissions not granted yet")
		if len(ins.NewPerms) > 0 {
			d += " (new: " + strings.Join(ins.NewPerms, ", ") + ")"
		}
		set(kindNeedsGrant, d)
	case m.opts.RequireSigned && !ins.Lock.Signed:
		set(kindInvalid, "unsigned plugin refused (plugins.requireSigned is true)")
	case mf.Runtime.Type != manifest.RuntimeRPC && mf.Runtime.Type != manifest.RuntimeWASM:
		set(kindInvalid, fmt.Sprintf("runtime %q is not supported by this version of Vigie", mf.Runtime.Type))
	case !slices.Contains(protocol.SupportedVersions(), mf.Protocol):
		set(kindInvalid, fmt.Sprintf("protocol %d is not supported (Vigie speaks %v)", mf.Protocol, protocol.SupportedVersions()))
	case ins.Entrypoint == "":
		set(kindInvalid, "no executable for "+runtime.GOOS+"/"+runtime.GOARCH)
	default:
		if ok, detail := m.vigieCompatible(mf); !ok {
			set(kindInvalid, detail)
		} else if slices.Contains(m.opts.Disabled, ins.Name) {
			set(kindDisabled, "disabled in config.yaml (plugins.disabled)")
		} else if !ins.Lock.Enabled {
			set(kindDisabled, "disabled")
		} else {
			set(kindActive, "")
		}
	}
	if mf != nil {
		for _, p := range ins.Lock.Granted {
			if slices.Contains(mf.Permissions, p) {
				e.granted = append(e.granted, p)
			}
		}
	}
	return e
}

// vigieCompatible checks the manifest's vigie constraint. A dev build or a
// pre-release satisfies any constraint, with a warning (ADR 0007 #8).
func (m *Manager) vigieCompatible(mf *manifest.Manifest) (bool, string) {
	if mf.Vigie == "" {
		return true, ""
	}
	v := m.opts.VigieVersion
	if pv, err := manifest.ParseVersion(v); err != nil || len(pv.Pre) > 0 {
		m.log.Warn("development build of Vigie: plugin version constraint not enforced", "plugin", mf.Name, "constraint", mf.Vigie)
		return true, ""
	}
	ok, err := mf.CheckVigie(v)
	if err != nil {
		return false, fmt.Sprintf("invalid vigie constraint %q: %v", mf.Vigie, err)
	}
	if !ok {
		return false, fmt.Sprintf("requires Vigie %s (this is %s)", mf.Vigie, v)
	}
	return true, ""
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// newInstanceLocked creates the (stopped) instance of an active entry.
func (m *Manager) newInstanceLocked(e *entry) error {
	if m.shared == nil {
		return errors.New("plugin manager not attached")
	}
	var launcher host.Launcher
	stateDir := ""
	if e.builtin != nil {
		launcher = host.InProcessLauncher{Serve: e.builtin.Serve}
	} else {
		l, err := m.launcher(e)
		if err != nil {
			return fmt.Errorf("plugin %s: %w", e.name, err)
		}
		launcher = l
		if m.opts.Store != nil {
			stateDir = m.opts.Store.StateDir(e.name)
		}
	}
	envOpts := host.EnvOptions{Plugin: e.name, VigieVersion: m.opts.VigieVersion}
	if slices.Contains(e.granted, "kubeconfig") && !isWASM(e.manifest) {
		envOpts.Kubeconfig = m.kubeconfig()
		m.log.Warn("plugin granted the dangerous kubeconfig permission: it receives KUBECONFIG", "plugin", e.name)
	}
	in, err := host.NewInstance(host.Config{
		Manifest: e.manifest, Granted: e.granted, Launcher: launcher,
		Env: host.FilterEnv(m.opts.Environ(), envOpts), StateDir: stateDir, Settings: m.opts.Settings[e.name],
		IdleTimeout: m.opts.IdleTimeout, Shared: m.shared,
	})
	if err != nil {
		return fmt.Errorf("plugin %s: %w", e.name, err)
	}
	e.inst = in
	e.last = in
	return nil
}

func isWASM(mf *manifest.Manifest) bool { return mf != nil && mf.Runtime.Type == manifest.RuntimeWASM }

// launcher runs an installed plugin: a native process (rpc), or a module in
// Vigie's WebAssembly runtime, which only reaches the files its granted
// permissions cover.
func (m *Manager) launcher(e *entry) (host.Launcher, error) {
	if !isWASM(e.manifest) {
		return host.ExecLauncher{Path: e.installed.Entrypoint, Dir: e.installed.Dir}, nil
	}
	perms, err := protocol.ParsePermissions(e.granted)
	if err != nil {
		return nil, fmt.Errorf("granted permissions: %w", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "" // "~" permissions are then refused by ParseGrants
	}
	grants, err := wasm.ParseGrants(perms, home)
	if err != nil {
		return nil, err
	}
	return wasm.Launcher{Path: e.installed.Entrypoint, Grants: grants, Home: home, CacheDir: m.opts.CacheDir}, nil
}

func (m *Manager) kubeconfig() string {
	if m.opts.Kubeconfig != "" {
		return m.opts.Kubeconfig
	}
	if v := os.Getenv("KUBECONFIG"); v != "" {
		return v
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".kube", "config")
	}
	return ""
}

// orderLocked returns plugin names in claim order: built-in plugins first,
// then installed plugins alphabetically (ADR 0007 #5).
func (m *Manager) orderLocked() []string {
	names := make([]string, 0, len(m.entries))
	for n := range m.entries {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool {
		bi, bj := m.entries[names[i]].builtin != nil, m.entries[names[j]].builtin != nil
		if bi != bj {
			return bi
		}
		return names[i] < names[j]
	})
	return names
}

// instance returns the running-capable instance of an active plugin.
func (m *Manager) instance(name string) (*host.Instance, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	e := m.entries[name]
	if e == nil {
		return nil, fmt.Errorf("%w %q", ErrUnknownPlugin, name)
	}
	if e.kind != kindActive || e.inst == nil {
		return nil, protocol.Errorf(protocol.CodeUnavailable, "plugin %s is not enabled", name)
	}
	return e.inst, nil
}

// Call calls a hook of a plugin (§9.10 Manager.Call). id is the
// contribution the hook serves.
func (m *Manager) Call(ctx context.Context, plugin, method, id string, params, result any) error {
	in, err := m.instance(plugin)
	if err != nil {
		return err
	}
	return in.Call(ctx, method, id, params, result)
}

// callInTurn is Call for what Vigie asks by itself from time to time. The
// plugins that start on demand are asked one after the other: each takes
// tens of megabytes while it runs, which adds up when all wake up together.
func (m *Manager) callInTurn(ctx context.Context, plugin, method, id string, params, result any) error {
	if !m.current().onDemand[plugin] {
		return m.Call(ctx, plugin, method, id, params, result)
	}
	if err := m.turns.enter(ctx, plugin); err != nil {
		return err
	}
	err := m.Call(ctx, plugin, method, id, params, result)
	// The answer is not kept waiting for the end of the turn.
	if !m.goBackground(func(ctx context.Context) {
		defer m.turns.leave()
		if in, err := m.instance(plugin); err == nil {
			in.Rest(ctx, turnRest)
		}
	}) {
		m.turns.leave()
	}
	return err
}

// Enable enables a plugin (persisted in plugins.lock), clears its crash
// history and registers its contributions.
func (m *Manager) Enable(name string) error { return m.setEnabled(name, true) }

// Disable disables a plugin (persisted), stops its process and removes its
// contributions.
func (m *Manager) Disable(name string) error { return m.setEnabled(name, false) }

func (m *Manager) setEnabled(name string, enabled bool) error {
	m.mu.Lock()
	e := m.entries[name]
	if e == nil {
		m.mu.Unlock()
		return fmt.Errorf("%w %q", ErrUnknownPlugin, name)
	}
	if enabled && slices.Contains(m.opts.Disabled, name) {
		m.mu.Unlock()
		return fmt.Errorf("plugin %s is disabled in config.yaml (plugins.disabled)", name)
	}
	builtin := e.builtin != nil
	if builtin {
		e.offSession = !enabled
	}
	in := e.inst
	m.mu.Unlock()
	if !builtin {
		if m.opts.Store == nil {
			return errors.New("no plugin store")
		}
		if err := m.opts.Store.SetEnabled(name, enabled); err != nil {
			return fmt.Errorf("plugin %s: %w", name, err)
		}
	}
	if in != nil {
		if enabled {
			in.Reset()
		} else {
			in.Stop()
		}
	}
	_, err := m.Discover()
	m.rebuild()
	return err
}

// Grant records the user's consent to a plugin's current permissions and
// files, then registers its contributions if it can run.
func (m *Manager) Grant(name string) error {
	m.mu.RLock()
	e := m.entries[name]
	m.mu.RUnlock()
	if e == nil {
		return fmt.Errorf("%w %q", ErrUnknownPlugin, name)
	}
	if e.builtin != nil {
		return nil // built-in plugins are granted by construction
	}
	if m.opts.Store == nil {
		return errors.New("no plugin store")
	}
	if err := m.opts.Store.Grant(name); err != nil {
		return fmt.Errorf("grant plugin %s: %w", name, err)
	}
	_, err := m.Discover()
	m.rebuild()
	return err
}

// Logs returns the last n stderr lines of a plugin (and host notes).
func (m *Manager) Logs(name string, n int) []string {
	m.mu.RLock()
	e := m.entries[name]
	m.mu.RUnlock()
	if e == nil || e.last == nil {
		return nil
	}
	return e.last.Logs(n)
}

// RespondConfirm answers a confirmation event.
func (m *Manager) RespondConfirm(id string, ok bool) {
	if s := m.Shared(); s != nil {
		s.Respond(id, ok)
	}
}

// ContextChanged tells running plugins that the user switched context or
// namespace (watches of the previous context are closed first).
func (m *Manager) ContextChanged(sess protocol.SessionInfo) {
	m.mu.RLock()
	var ins []*host.Instance
	for _, e := range m.entries {
		if e.inst != nil {
			ins = append(ins, e.inst)
		}
	}
	m.mu.RUnlock()
	m.segments.invalidate()
	for _, in := range ins {
		m.goBackground(func(context.Context) { in.ContextChanged(sess) })
	}
}

// goBackground runs f in a goroutine tracked by Close.
func (m *Manager) goBackground(f func(ctx context.Context)) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed {
		return false
	}
	m.wg.Go(func() { f(m.ctx) })
	return true
}

// Close stops every plugin and background task.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	var ins []*host.Instance
	for _, e := range m.entries {
		if e.inst != nil {
			ins = append(ins, e.inst)
		}
	}
	m.mu.Unlock()
	m.cancel()
	var wg sync.WaitGroup
	for _, in := range ins {
		wg.Go(in.Close)
	}
	wg.Wait()
	m.wg.Wait()
}

// source returns the contribution source of a plugin.
func source(plugin string) contrib.Source { return contrib.Plugin(plugin) }

func (m *Manager) currentBackend() Backend {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.backend
}

func (m *Manager) manifestOf(plugin string) *manifest.Manifest {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if e := m.entries[plugin]; e != nil {
		return e.manifest
	}
	return nil
}
