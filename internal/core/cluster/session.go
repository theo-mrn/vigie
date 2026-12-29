package cluster

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"

	"github.com/theo-mrn/vigie/internal/core/cache"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// SessionOptions configures NewSession. Zero values mean defaults.
type SessionOptions struct {
	// Cache configures the informer cache (idle TTL, clock…).
	Cache cache.Options
	// PingTimeout bounds the connectivity check (default PingTimeout).
	PingTimeout time.Duration
	// Now is the clock (default time.Now).
	Now func() time.Time
}

// Session is one live connection to a kubeconfig context: clients, kind
// registry, permission cache and informer cache (ARCHITECTURE.md §5.1).
// Its exported fields are read-only.
type Session struct {
	Context     string
	Cluster     string
	User        string
	Namespace   string // default namespace of the context ("default" if unset)
	Server      string // API server URL
	Impersonate Impersonation

	rest     *rest.Config
	clients  Clients
	registry *resource.DiscoveryRegistry
	access   *resource.Access
	cache    *cache.Cache

	lastUsed  atomic.Int64 // unix nanoseconds; last time it stopped being active
	closeOnce sync.Once
}

// NewSession checks connectivity, discovers the API kinds and prepares the
// cache (no informer is started until something is listed). Discovery
// failures after a successful ping are logged, not fatal: the registry then
// holds the builtin kinds.
func NewSession(ctx context.Context, ep Endpoint, clients Clients, opts SessionOptions) (*Session, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Cache.Now == nil {
		opts.Cache.Now = opts.Now
	}
	if opts.PingTimeout <= 0 {
		opts.PingTimeout = PingTimeout
	}
	if clients.Kube == nil || clients.Discovery == nil {
		return nil, fmt.Errorf("session %q: incomplete clients", ep.Context)
	}
	ver := clients.Version
	if ver == nil {
		ver = clients.Discovery
	}
	if err := ping(ctx, ver, opts.PingTimeout); err != nil {
		return nil, fmt.Errorf("cannot reach the API server of context %q (%s): %w", ep.Context, ep.Server, err)
	}
	reg := resource.NewDiscoveryRegistry(clients.Discovery)
	if err := reg.Refresh(ctx); err != nil {
		slog.Warn("discovery failed, using builtin kinds only", "context", ep.Context, "err", err)
	}
	s := &Session{
		Context: ep.Context, Cluster: ep.Cluster, User: ep.User, Namespace: ep.Namespace, Server: ep.Server,
		rest:     ep.REST,
		clients:  clients,
		registry: reg,
		access:   resource.NewAccess(clients.Kube.AuthorizationV1()),
		cache:    cache.New(clients.Kube, clients.Dynamic, opts.Cache),
	}
	if s.Namespace == "" {
		s.Namespace = "default"
	}
	s.lastUsed.Store(opts.Now().UnixNano())
	return s, nil
}

// ping asks the server version with a short timeout so an unreachable
// cluster fails fast with a clear error.
func ping(ctx context.Context, v discovery.ServerVersionInterface, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if vc, ok := v.(discovery.ServerVersionInterfaceWithContext); ok {
		if _, err := vc.ServerVersionWithContext(ctx); err != nil {
			return fmt.Errorf("server version: %w", err)
		}
		return nil
	}
	errc := make(chan error, 1)
	go func() {
		_, err := v.ServerVersion()
		errc <- err
	}()
	select {
	case err := <-errc:
		if err != nil {
			return fmt.Errorf("server version: %w", err)
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("server version: %w", ctx.Err())
	}
}

// RESTConfig returns a copy of the session's REST configuration (nil for
// sessions built on fake clients).
func (s *Session) RESTConfig() *rest.Config {
	if s.rest == nil {
		return nil
	}
	return rest.CopyConfig(s.rest)
}

// Clientset returns the typed clientset.
func (s *Session) Clientset() kubernetes.Interface { return s.clients.Kube }

// Dynamic returns the dynamic client (may be nil with fake clients).
func (s *Session) Dynamic() dynamic.Interface { return s.clients.Dynamic }

// Metadata returns the metadata-only client, nil when there is none.
func (s *Session) Metadata() metadata.Interface { return s.clients.Metadata }

// Discovery returns the memory-cached discovery client.
func (s *Session) Discovery() discovery.CachedDiscoveryInterface { return s.clients.Discovery }

// Cache returns the informer cache.
func (s *Session) Cache() *cache.Cache { return s.cache }

// Registry returns the kind registry of the session.
func (s *Session) Registry() *resource.DiscoveryRegistry { return s.registry }

// Access returns the permission cache of the session.
func (s *Session) Access() *resource.Access { return s.access }

// Close stops the cache and every informer. It is idempotent.
func (s *Session) Close() {
	s.closeOnce.Do(func() {
		s.cache.Stop()
		if s.clients.HTTP != nil {
			s.clients.HTTP.CloseIdleConnections()
		}
	})
}

func (s *Session) touch(now time.Time) { s.lastUsed.Store(now.UnixNano()) }

func (s *Session) idleSince() time.Time { return time.Unix(0, s.lastUsed.Load()) }
