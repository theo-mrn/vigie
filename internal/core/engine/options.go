package engine

import (
	"errors"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/logs"
	"github.com/theo-mrn/vigie/internal/core/plugin"
	"github.com/theo-mrn/vigie/internal/core/render"
)

// DefaultConnectTimeout bounds the initial connection done by New.
const DefaultConnectTimeout = 15 * time.Second

// ErrNoActions is returned by Plan and Execute when no action executor is wired.
var ErrNoActions = errors.New("actions are not available")

// ErrReadOnly is returned when a write action is executed in read-only mode.
var ErrReadOnly = errors.New("read-only mode: write actions are disabled")

// ContextPolicy decorates a kubeconfig context with the Vigie configuration
// (labels such as env=prod, protected, read-only).
type ContextPolicy func(contextName string) (labels map[string]string, protected, readOnly bool)

// Options configures New. Zero values mean defaults.
type Options struct {
	// Kubeconfig is an explicit kubeconfig path (--kubeconfig); "" honors
	// $KUBECONFIG (several paths) then ~/.kube/config.
	Kubeconfig string
	// KubeconfigDiscover are glob patterns of more kubeconfig files, each
	// kept apart (cluster.LoadOptions.Discover): nil = the default ~/.kube
	// layouts, empty = no discovery. Ignored with Kubeconfig.
	KubeconfigDiscover []string
	// Context overrides the kubeconfig current-context (--context).
	Context string
	// Namespace overrides the initial context's default namespace (-n).
	Namespace string

	// Renderers maps kinds to renderers (nil = render.NewRegistry()). CRD
	// renderers built from additionalPrinterColumns are registered in it.
	Renderers render.Registry
	// ContextPolicy decorates contexts with the Vigie config (nil = none).
	ContextPolicy ContextPolicy
	// ReadOnly disables every write action, whatever the context (--readonly).
	ReadOnly bool
	// ImpersonateUser and ImpersonateGroups start the session impersonating
	// that identity in read-only mode (--as / --as-group).
	ImpersonateUser   string
	ImpersonateGroups []string
	// Actions and Executor provide actions; nil means no action at all.
	Actions  action.Registry
	Executor action.Executor

	// CacheIdleTTL stops informers unused for this long (default 5m; pods,
	// events and namespaces stay hot).
	CacheIdleTTL time.Duration
	// SessionIdleTTL closes inactive sessions after this long (default 30m).
	SessionIdleTTL time.Duration
	// Now is the clock used for rendering and TTLs (default time.Now).
	Now func() time.Time

	// Lazy skips connecting to the initial context in New: Session returns
	// ErrNoSession until SwitchContext is called (the initial context is the
	// one marked Current by Contexts).
	Lazy bool
	// StartOffline keeps New going when the initial context cannot be
	// reached: the engine starts without a session, Session returns
	// ErrNoSession wrapping the reason, and SwitchContext picks another
	// context (the TUI shows its context picker). Kubeconfig errors still
	// fail New.
	StartOffline bool
	// ConnectTimeout bounds the initial connection (default 15s).
	ConnectTimeout time.Duration
	// ClientFactory builds the API clients of a session (nil = real
	// clients). Tests inject fakes (see cluster/clustertest).
	ClientFactory cluster.ClientFactory

	// Security configures posture rules, RBAC analysis and image scanning.
	Security SecurityOptions
	// Metrics configures the metrics-server integration (CPU/MEM columns,
	// Metrics).
	Metrics MetricsOptions
	// Cluster configures cluster monitoring (ClusterUsage).
	Cluster ClusterOptions

	// LogBufferLines is the ring buffer size of log streams when the request
	// does not set one (config logs.bufferLines; 0 = logs.DefaultBufferLines).
	LogBufferLines int
	// LogOpener opens container log streams (nil = the session clientset's
	// pods/log). Tests inject scripted streams.
	LogOpener func(kube kubernetes.Interface) logs.LogOpener
	// PortForwardProfiles returns the configured port-forward profiles for a context.
	PortForwardProfiles func(contextName string) []PortForwardProfileSpec

	// Plugins is the plugin manager (nil = no plugins). New attaches it
	// (discovery, contribution registration) and Close stops every plugin.
	Plugins *plugin.Manager
}

func (o *Options) withDefaults() {
	if o.Renderers == nil {
		o.Renderers = render.NewRegistry()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.ConnectTimeout <= 0 {
		o.ConnectTimeout = DefaultConnectTimeout
	}
	o.Security.withDefaults()
	o.Metrics.withDefaults()
	o.Cluster.withDefaults()
}
