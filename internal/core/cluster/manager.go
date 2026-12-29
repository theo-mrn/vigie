package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"k8s.io/client-go/rest"

	"github.com/theo-mrn/vigie/internal/core/cache"
)

// DefaultSessionIdleTTL is how long an inactive session stays open (§5.1).
const DefaultSessionIdleTTL = 30 * time.Minute

// ErrClosed is returned once the manager is closed.
var ErrClosed = errors.New("cluster manager closed")

// ManagerOptions configures a Manager. Zero values mean defaults.
type ManagerOptions struct {
	Load LoadOptions
	// SessionIdleTTL closes sessions inactive for this long (default 30m).
	// The active session is never closed.
	SessionIdleTTL time.Duration
	// CacheIdleTTL stops informers unused for this long (default 5m).
	CacheIdleTTL time.Duration
	// Now is the clock (default time.Now).
	Now func() time.Time
	// NewClients builds the clients of a session (default NewClients).
	NewClients ClientFactory
	// SweepInterval is how often idle sessions are closed; 0 = derived from
	// SessionIdleTTL, < 0 disables the background sweeper (call Sweep).
	SweepInterval time.Duration
	// CacheSweepInterval is passed to every session cache (0 = default).
	CacheSweepInterval time.Duration
}

// Manager opens and keeps sessions, one per context. Several sessions may be
// open (switching back is instant, the cache is warm); one is active.
// It is safe for concurrent use.
type Manager struct {
	kc   *Kubeconfig
	opts ManagerOptions

	mu       sync.Mutex
	sessions map[string]*Session
	opening  map[string]*openCall
	active   string
	closed   bool

	done chan struct{}
	wg   sync.WaitGroup
}

type openCall struct {
	done chan struct{}
	s    *Session
	err  error
}

// NewManager returns a manager. It does not connect to anything; it only
// checks that the kubeconfig can be loaded.
func NewManager(opts ManagerOptions) (*Manager, error) {
	if opts.SessionIdleTTL <= 0 {
		opts.SessionIdleTTL = DefaultSessionIdleTTL
	}
	if opts.CacheIdleTTL <= 0 {
		opts.CacheIdleTTL = cache.DefaultIdleTTL
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.NewClients == nil {
		opts.NewClients = NewClients
	}
	if opts.SweepInterval == 0 {
		opts.SweepInterval = min(max(opts.SessionIdleTTL/4, time.Second), time.Minute)
	}
	m := &Manager{
		kc:       NewKubeconfig(opts.Load),
		opts:     opts,
		sessions: map[string]*Session{},
		opening:  map[string]*openCall{},
		done:     make(chan struct{}),
	}
	if _, err := m.kc.Load(); err != nil {
		return nil, err
	}
	if opts.SweepInterval > 0 {
		m.wg.Add(1)
		go m.sweeper(opts.SweepInterval)
	}
	return m, nil
}

// Kubeconfig returns the kubeconfig loader.
func (m *Manager) Kubeconfig() *Kubeconfig { return m.kc }

// Contexts lists the kubeconfig contexts.
func (m *Manager) Contexts() ([]ContextInfo, error) { return m.kc.Contexts() }

// InitialContext is the context to open at startup.
func (m *Manager) InitialContext() (string, error) { return m.kc.InitialContext() }

// Open returns the session of a context, connecting if it is not open yet.
// Concurrent opens of the same context share one connection attempt.
func (m *Manager) Open(ctx context.Context, name string) (*Session, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrClosed
	}
	if s, ok := m.sessions[name]; ok {
		m.mu.Unlock()
		return s, nil
	}
	if call, ok := m.opening[name]; ok {
		m.mu.Unlock()
		select {
		case <-call.done:
			return call.s, call.err
		case <-ctx.Done():
			return nil, fmt.Errorf("open context %q: %w", name, ctx.Err())
		}
	}
	call := &openCall{done: make(chan struct{})}
	m.opening[name] = call
	m.mu.Unlock()

	call.s, call.err = m.open(ctx, name)

	m.mu.Lock()
	delete(m.opening, name)
	if call.err == nil {
		if m.closed {
			call.s.Close()
			call.s, call.err = nil, ErrClosed
		} else {
			m.sessions[name] = call.s
		}
	}
	m.mu.Unlock()
	close(call.done)
	return call.s, call.err
}

func (m *Manager) open(ctx context.Context, name string) (*Session, error) {
	ep, err := m.kc.Endpoint(name)
	if err != nil {
		return nil, err
	}
	clients, err := m.opts.NewClients(ep.REST)
	if err != nil {
		return nil, fmt.Errorf("context %q: %w", name, err)
	}
	s, err := NewSession(ctx, ep, clients, SessionOptions{
		Now:   m.opts.Now,
		Cache: cache.Options{IdleTTL: m.opts.CacheIdleTTL, Now: m.opts.Now, SweepInterval: m.opts.CacheSweepInterval},
	})
	if err != nil {
		return nil, err
	}
	slog.Info("session opened", "context", name, "server", ep.Server)
	return s, nil
}

// OpenTemporary opens an uncached session for name using imp without altering
// the manager's warm session pool. Callers must Close the returned session.
func (m *Manager) OpenTemporary(ctx context.Context, name string, imp Impersonation) (*Session, error) {
	ep, err := m.kc.Endpoint(name)
	if err != nil {
		return nil, err
	}
	if ep.REST != nil && imp.Active() {
		rc := rest.CopyConfig(ep.REST)
		rc.Impersonate = rest.ImpersonationConfig{
			UserName: imp.User,
			Groups:   slices.Clone(imp.Groups),
		}
		ep.REST = rc
	}
	clients, err := m.opts.NewClients(ep.REST)
	if err != nil {
		return nil, fmt.Errorf("context %q (impersonate %s): %w", name, imp.Label(), err)
	}
	s, err := NewSession(ctx, ep, clients, SessionOptions{
		Now:   m.opts.Now,
		Cache: cache.Options{IdleTTL: m.opts.CacheIdleTTL, Now: m.opts.Now, SweepInterval: m.opts.CacheSweepInterval},
	})
	if err != nil {
		if clients.HTTP != nil {
			clients.HTTP.CloseIdleConnections()
		}
		return nil, err
	}
	s.Impersonate = imp
	return s, nil
}

// Get returns an open session without connecting.
func (m *Manager) Get(name string) (*Session, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[name]
	return s, ok
}

// Active returns the active session, or nil.
func (m *Manager) Active() *Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[m.active]
}

// SetActive makes an open session the active one. The previously active
// session starts its idle countdown.
func (m *Manager) SetActive(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[name]
	if !ok {
		return fmt.Errorf("context %q is not open", name)
	}
	now := m.opts.Now()
	if prev, ok := m.sessions[m.active]; ok && prev != s {
		prev.touch(now)
	}
	s.touch(now)
	m.active = name
	return nil
}

// Close closes the session of a context, if open.
func (m *Manager) Close(name string) {
	m.mu.Lock()
	s, ok := m.sessions[name]
	delete(m.sessions, name)
	if m.active == name {
		m.active = ""
	}
	m.mu.Unlock()
	if ok {
		s.Close()
		slog.Info("session closed", "context", name)
	}
}

// Sweep closes the inactive sessions idle for longer than SessionIdleTTL.
func (m *Manager) Sweep() {
	now := m.opts.Now()
	var idle []*Session
	m.mu.Lock()
	for name, s := range m.sessions {
		if name == m.active {
			continue
		}
		if now.Sub(s.idleSince()) >= m.opts.SessionIdleTTL {
			idle = append(idle, s)
			delete(m.sessions, name)
		}
	}
	m.mu.Unlock()
	for _, s := range idle {
		s.Close()
		slog.Info("idle session closed", "context", s.Context)
	}
}

// CloseAll closes every session and stops the manager.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	close(m.done)
	sessions := m.sessions
	m.sessions = map[string]*Session{}
	m.active = ""
	m.mu.Unlock()
	for _, s := range sessions {
		s.Close()
	}
	m.wg.Wait()
}

func (m *Manager) sweeper(every time.Duration) {
	defer m.wg.Done()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-m.done:
			return
		case <-t.C:
			m.Sweep()
		}
	}
}
