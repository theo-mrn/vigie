// Package plugintest provides test doubles for the plugin manager: an
// in-memory plugin store and a backend over test sessions.
package plugintest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"sort"
	"sync"
	"testing"

	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/plugin/host"
	"github.com/theo-mrn/vigie/internal/core/plugin/store"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// ErrNotInstalled is returned for unknown plugins.
var ErrNotInstalled = errors.New("plugin not installed")

// Store is an in-memory store.Store. Plugins added with Add need a grant
// (StatusNeedsGrant) unless added with AddGranted; Grant records the
// manifest's permissions and enables the plugin.
type Store struct {
	mu      sync.Mutex
	root    string
	plugins map[string]*store.Installed
	// Grants counts Grant calls.
	Grants int
}

var _ store.Store = (*Store)(nil)

// NewStore returns an empty store whose state directories live under root.
func NewStore(root string) *Store {
	return &Store{root: root, plugins: map[string]*store.Installed{}}
}

// Add installs a plugin from its directory (manifest vigie-plugin.yaml and
// entrypoint), not granted yet.
func (s *Store) Add(t testing.TB, dir string) *store.Installed {
	t.Helper()
	m, err := manifest.Load(filepath.Join(dir, "vigie-plugin.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return s.AddManifest(t, m, dir)
}

// AddManifest installs a plugin from a parsed manifest.
func (s *Store) AddManifest(t testing.TB, m *manifest.Manifest, dir string) *store.Installed {
	t.Helper()
	ins := &store.Installed{Name: m.Name, Dir: dir, Manifest: m, Status: store.StatusNeedsGrant, NewPerms: slices.Clone(m.Permissions),
		Lock: store.LockEntry{Version: m.Version, Source: "dir:" + dir, ManifestSHA256: "sha-" + m.Version}}
	if ep, ok := m.Entrypoint("", ""); ok {
		ins.Entrypoint = filepath.Join(dir, ep)
	}
	if ins.Entrypoint != "" {
		_, err := os.Stat(ins.Entrypoint)
		if err != nil && goruntime.GOOS == "windows" && filepath.Ext(ins.Entrypoint) == "" {
			if _, err2 := os.Stat(ins.Entrypoint + ".exe"); err2 == nil {
				ins.Entrypoint, err = ins.Entrypoint+".exe", nil
			}
		}
		if err != nil {
			ins.Status, ins.Detail = store.StatusMissingBinary, "missing executable"
		}
	}
	s.mu.Lock()
	s.plugins[m.Name] = ins
	s.mu.Unlock()
	return ins
}

// Set replaces an installed plugin (tests craft statuses).
func (s *Store) Set(ins store.Installed) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := ins
	s.plugins[ins.Name] = &c
}

// Root implements store.Store.
func (s *Store) Root() string { return s.root }

// Installed implements store.Store.
func (s *Store) Installed() ([]store.Installed, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]store.Installed, 0, len(s.plugins))
	for _, p := range s.plugins {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Get implements store.Store.
func (s *Store) Get(name string) (store.Installed, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.plugins[name]
	if !ok {
		return store.Installed{}, fmt.Errorf("%w: %s", ErrNotInstalled, name)
	}
	return *p, nil
}

// Lock implements store.Store.
func (s *Store) Lock() (store.Lock, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := store.Lock{Version: 1, Plugins: map[string]store.LockEntry{}}
	for n, p := range s.plugins {
		l.Plugins[n] = p.Lock
	}
	return l, nil
}

// Grant implements store.Store.
func (s *Store) Grant(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.plugins[name]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotInstalled, name)
	}
	if p.Status == store.StatusInvalid || p.Status == store.StatusMissingBinary {
		return fmt.Errorf("plugin %s cannot be granted: %s", name, p.Detail)
	}
	s.Grants++
	p.Lock.Granted = slices.Clone(p.Manifest.Permissions)
	p.Lock.Enabled = true
	p.Lock.BinarySHA256 = fmt.Sprintf("granted-%d", s.Grants)
	p.Status, p.Detail, p.NewPerms = store.StatusOK, "", nil
	return nil
}

// SetEnabled implements store.Store.
func (s *Store) SetEnabled(name string, enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.plugins[name]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotInstalled, name)
	}
	p.Lock.Enabled = enabled
	return nil
}

// Install implements store.Store (unsupported).
func (s *Store) Install(context.Context, store.InstallOptions) (store.Installed, error) {
	return store.Installed{}, errors.New("plugintest: install not supported")
}

// Update implements store.Store (unsupported).
func (s *Store) Update(context.Context, string, string, func(*manifest.Manifest, store.Verification) (bool, error)) (store.Installed, error) {
	return store.Installed{}, errors.New("plugintest: update not supported")
}

// Remove implements store.Store.
func (s *Store) Remove(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.plugins, name)
	return nil
}

// StateDir implements store.Store.
func (s *Store) StateDir(name string) string { return filepath.Join(s.root, name, "state") }

// Backend is a plugin.Backend over test sessions. Confirmations are
// answered by Answer (nil = left unanswered).
type Backend struct {
	mu       sync.Mutex
	sessions map[string]*cluster.Session
	active   string
	guards   map[string]action.Guard
	reserved map[string]bool
	ns       string

	// Events receives every event (buffered; Emit fails when full).
	Events chan host.Event
	// Answer answers confirmations (respond=false leaves them pending).
	Answer func(host.Event) (respond, ok bool)
	// Respond is called to answer (set to the manager's RespondConfirm).
	Respond func(id string, ok bool)

	// Changed, Notified and Findings count the callbacks.
	Changed  int
	Notified map[string]int
	Findings map[string]int
}

// NewBackend returns a backend with no session.
func NewBackend() *Backend {
	return &Backend{
		sessions: map[string]*cluster.Session{}, guards: map[string]action.Guard{}, reserved: map[string]bool{},
		Events: make(chan host.Event, 256), Notified: map[string]int{}, Findings: map[string]int{},
	}
}

// AddSession adds an open session; the first one is active.
func (b *Backend) AddSession(s *cluster.Session) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sessions[s.Context] = s
	if b.active == "" {
		b.active = s.Context
	}
}

// Reserve marks a built-in contribution ID ("columns:pods/status",
// "actions:pod.delete", "rules:VIG-1"…).
func (b *Backend) Reserve(typ, kindID, id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reserved[typ+":"+kindID+"/"+id] = true
}

// SetGuard sets the guard rails of a context.
func (b *Backend) SetGuard(name string, g action.Guard) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.guards[name] = g
}

// Session implements host.Backend.
func (b *Backend) Session(name string) (*cluster.Session, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if name == "" {
		name = b.active
	}
	s, ok := b.sessions[name]
	return s, ok
}

// Active implements host.Backend.
func (b *Backend) Active() (protocol.SessionInfo, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.active == "" {
		return protocol.SessionInfo{}, false
	}
	g := b.guards[b.active]
	return protocol.SessionInfo{Context: b.active, Namespace: b.ns, ReadOnly: g.ReadOnly, Protected: g.Protected}, true
}

// Guard implements host.Backend.
func (b *Backend) Guard(name string) action.Guard {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.guards[name]
}

// Emit implements host.Backend.
func (b *Backend) Emit(ev host.Event) bool {
	select {
	case b.Events <- ev:
	default:
		return false
	}
	b.mu.Lock()
	answer, respond := b.Answer, b.Respond
	b.mu.Unlock()
	if ev.Kind == host.EventConfirm && answer != nil && respond != nil {
		if r, ok := answer(ev); r {
			go respond(ev.ID, ok)
		}
	}
	return true
}

// SetAnswer sets Answer and Respond.
func (b *Backend) SetAnswer(answer func(host.Event) (bool, bool), respond func(string, bool)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.Answer, b.Respond = answer, respond
}

// Reserved implements plugin.Backend.
func (b *Backend) Reserved(typ, kindID, id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.reserved[typ+":"+kindID+"/"+id] || b.reserved[typ+":/"+id]
}

// ContributionsChanged implements plugin.Backend.
func (b *Backend) ContributionsChanged() {
	b.mu.Lock()
	b.Changed++
	b.mu.Unlock()
}

// NotifyKind implements plugin.Backend.
func (b *Backend) NotifyKind(contextName, kindID string) {
	b.mu.Lock()
	b.Notified[contextName+"/"+kindID]++
	b.mu.Unlock()
}

// FindingsChanged implements plugin.Backend.
func (b *Backend) FindingsChanged(contextName string, _ []types.UID) {
	b.mu.Lock()
	b.Findings[contextName]++
	b.mu.Unlock()
}

// Namespace implements plugin.Backend.
func (b *Backend) Namespace() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ns
}

// Counts returns the callback counters.
func (b *Backend) Counts() (changed int, notified, findings map[string]int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := make(map[string]int, len(b.Notified))
	for k, v := range b.Notified {
		n[k] = v
	}
	f := make(map[string]int, len(b.Findings))
	for k, v := range b.Findings {
		f[k] = v
	}
	return b.Changed, n, f
}

// InstallDryRun makes a fake dynamic client honour DryRun on patches and
// support server-side apply (as a merge patch), like an API server: the
// fake ignores DryRun and would persist previews.
func InstallDryRun(dyn *dynamicfake.FakeDynamicClient) {
	tr := dyn.Tracker()
	dyn.PrependReactor("patch", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		pa, ok := a.(k8stesting.PatchActionImpl)
		if !ok {
			return false, nil, nil
		}
		dry := len(pa.PatchOptions.DryRun) > 0
		if !dry && pa.PatchType != types.ApplyPatchType {
			return false, nil, nil
		}
		gvr, ns := pa.GetResource(), pa.GetNamespace()
		cur, err := tr.Get(gvr, ns, pa.Name)
		exists := err == nil
		if err != nil && (!apierrors.IsNotFound(err) || pa.PatchType != types.ApplyPatchType) {
			return true, nil, err
		}
		orig := []byte("{}")
		if exists {
			if orig, err = json.Marshal(cur); err != nil {
				return true, nil, err
			}
		}
		var out []byte
		if pa.PatchType == types.JSONPatchType {
			p, err := jsonpatch.DecodePatch(pa.Patch)
			if err != nil {
				return true, nil, apierrors.NewBadRequest(err.Error())
			}
			if out, err = p.Apply(orig); err != nil {
				return true, nil, apierrors.NewBadRequest(err.Error())
			}
		} else if out, err = jsonpatch.MergePatch(orig, pa.Patch); err != nil {
			return true, nil, apierrors.NewBadRequest(err.Error())
		}
		u := &unstructured.Unstructured{}
		if err := json.Unmarshal(out, &u.Object); err != nil {
			return true, nil, err
		}
		if dry {
			return true, u, nil
		}
		if exists {
			return true, u, tr.Update(gvr, u, ns)
		}
		return true, u, tr.Create(gvr, u, ns)
	})
}
