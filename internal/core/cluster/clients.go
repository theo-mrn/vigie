package cluster

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"

	"github.com/theo-mrn/vigie/internal/version"
)

// Client tuning (ARCHITECTURE.md §5.1).
const (
	QPS   = 50
	Burst = 100
	// PingTimeout bounds the connectivity check done when a session opens.
	PingTimeout = 5 * time.Second
	// RequestTimeout bounds one-shot requests made with clients that take
	// no context (kubectl describers) and background refreshes. The
	// session clients have no global timeout: it would cut watches.
	RequestTimeout = 30 * time.Second
)

// Clients are the API clients of one session.
type Clients struct {
	// Kube is the typed clientset (protobuf where possible).
	Kube kubernetes.Interface
	// Dynamic serves CRDs and unstructured access.
	Dynamic dynamic.Interface
	// Metadata lists objects without their content; nil = use Dynamic.
	Metadata metadata.Interface
	// Discovery is memory-cached; Invalidate it to see new CRDs.
	Discovery discovery.CachedDiscoveryInterface
	// Version answers the connectivity check; nil = Discovery.
	Version discovery.ServerVersionInterface
	// HTTP is the shared HTTP client, if any: its idle connections are
	// closed with the session.
	HTTP *http.Client
}

// ClientFactory builds the clients of a session from its REST configuration.
// NewClients is the real one; tests inject fakes.
type ClientFactory func(cfg *rest.Config) (Clients, error)

// tune applies Vigie's client settings to a REST configuration.
func tune(cfg *rest.Config) {
	cfg.UserAgent = version.UserAgent()
	cfg.QPS = QPS
	cfg.Burst = Burst
	cfg.WarningHandlerWithContext = slogWarnings{}
}

// NewClients builds the real clients for cfg. They share one HTTP client
// (closed with the session); calls that take a context are bounded by it,
// so no global timeout is set (it would cut watches).
func NewClients(cfg *rest.Config) (Clients, error) {
	httpClient, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return Clients{}, fmt.Errorf("create HTTP client: %w", err)
	}
	typed := rest.CopyConfig(cfg)
	typed.ContentType = runtime.ContentTypeProtobuf
	typed.AcceptContentTypes = runtime.ContentTypeProtobuf + "," + runtime.ContentTypeJSON
	kube, err := kubernetes.NewForConfigAndClient(typed, httpClient)
	if err != nil {
		return Clients{}, fmt.Errorf("create clientset: %w", err)
	}
	md, err := metadata.NewForConfigAndClient(metadata.ConfigFor(cfg), httpClient)
	if err != nil {
		return Clients{}, fmt.Errorf("create metadata client: %w", err)
	}
	dyn, err := dynamic.NewForConfigAndClient(cfg, httpClient)
	if err != nil {
		return Clients{}, fmt.Errorf("create dynamic client: %w", err)
	}
	disc, err := discovery.NewDiscoveryClientForConfigAndClient(cfg, httpClient)
	if err != nil {
		return Clients{}, fmt.Errorf("create discovery client: %w", err)
	}
	return Clients{Kube: kube, Dynamic: dyn, Metadata: md, Discovery: memory.NewMemCacheClient(disc), HTTP: httpClient}, nil
}

// slogWarnings sends API server warnings to the log file instead of stderr.
type slogWarnings struct{}

func (slogWarnings) HandleWarningHeaderWithContext(_ context.Context, code int, agent, text string) {
	slog.Warn("API server warning", "code", code, "agent", agent, "text", text)
}
