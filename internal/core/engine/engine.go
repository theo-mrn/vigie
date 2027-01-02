// Package engine is the public face of the UI-agnostic core: the only API the
// TUI (or a future GUI/web frontend) talks to. It wires cluster sessions, the
// cache, renderers, actions and security checks, and hands out display-ready
// data only — never raw API objects (ARCHITECTURE.md §4.2).
package engine

import (
	"context"
	"errors"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/diff"
	"github.com/theo-mrn/vigie/internal/core/graph"
	"github.com/theo-mrn/vigie/internal/core/logs"
	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/core/security/images"
	"github.com/theo-mrn/vigie/internal/core/security/rbac"
)

// AllNamespaces is the namespace value meaning "every namespace".
const AllNamespaces = ""

// ErrNoSession is returned when no context is active.
var ErrNoSession = errors.New("no active session")

// SessionInfo describes the active session. ID changes on every context
// switch; the UI drops messages carrying a stale ID (§6.2).
type SessionInfo struct {
	ID                uint64
	Context           string
	Cluster           string
	User              string
	Namespace         string // default namespace of the context
	Labels            map[string]string
	Protected         bool
	ReadOnly          bool
	Server            string // API server URL
	Impersonating     string
	ImpersonateGroups []string
}

// Snapshot is the content of a list at one point in time, served from cache.
type Snapshot struct {
	SessionID uint64
	Kind      resource.Kind
	Namespace string
	Columns   []render.Column
	Rows      []render.Row
	// Refs, in a contributed view, are the objects behind the rows (by row
	// UID). When Kind is the pseudo-kind of the view's rows
	// (resource.Kind.IsViewRow), actions and detail tabs apply to the rows
	// themselves.
	Refs map[types.UID]resource.Ref
	// Synced is false while the initial list is still loading.
	Synced bool
	// Forbidden is true when RBAC denies listing this kind in this scope:
	// the view says so instead of failing (§2 "Dégradation propre").
	Forbidden bool
	// Err is a non-RBAC problem (network, unknown kind…).
	Err error
}

// Query selects the objects of a list. The zero values of the filters mean
// "no filter". Filters are applied by the engine on cached objects.
type Query struct {
	Kind      resource.Kind
	Namespace string // AllNamespaces for every namespace
	// LabelSelector is a label selector in kubectl syntax ("app=api,tier!=db").
	LabelSelector string
	// OwnerUID keeps only objects owned by this UID (ownerReferences).
	OwnerUID types.UID
	// NodeName keeps only pods scheduled on this node.
	NodeName string
	// Title describes the filter for the breadcrumb ("deploy/api"); "" when unfiltered.
	Title string
}

// Change is a coalesced "something changed" notification for a subscription.
type Change struct {
	SessionID uint64
}

// Engine is the API consumed by the UI. Every method is safe for concurrent
// use. Methods documented "from cache" never wait on the network; the others
// take a context and must be called from a tea.Cmd, never from Update/View.
type Engine interface {
	// Session returns the active session, or ErrNoSession.
	Session() (SessionInfo, error)
	// Contexts lists the kubeconfig contexts, decorated with Vigie config.
	Contexts() ([]ContextInfo, error)
	// SwitchContext opens (or reuses a warm) session and makes it active.
	SwitchContext(ctx context.Context, name string) (SessionInfo, error)
	// WatchdogStatus returns non-blocking cached problem counts for contexts
	// pinned in the Watchdog, lazily refreshing them in the background.
	WatchdogStatus(contexts []string) []ContextHealth
	// Diff compares an object or namespace across two kubeconfig contexts.
	Diff(ctx context.Context, req diff.Request) (diff.Result, error)
	// Impersonate opens a temporary read-only session on the active context
	// impersonating user/groups (accepts "ns/sa" or "sa:ns/sa" shorthand).
	Impersonate(ctx context.Context, user string, groups []string) (SessionInfo, error)
	// ClearImpersonation closes the temporary impersonated session and returns
	// to the real user on the active context.
	ClearImpersonation(ctx context.Context) (SessionInfo, error)

	// Kinds lists the kinds the user may list, sorted by title.
	Kinds() []resource.Kind
	// LookupKind resolves an alias ("po"), resource ("pods") or ID.
	LookupKind(aliasOrName string) (resource.Kind, bool)

	// Namespaces lists namespace names (from cache).
	Namespaces() ([]string, error)

	// List returns the rendered rows matching a query (from cache).
	// The first call for a kind starts its informer on demand.
	List(q Query) Snapshot
	// Subscribe notifies (coalesced, non-blocking) when List(q) may have changed.
	// Call the returned function to unsubscribe.
	Subscribe(q Query) (<-chan Change, func())
	// Drill returns the query to open when the user presses Enter on an object:
	// Deployment/StatefulSet/DaemonSet/ReplicaSet/Job/Service → its pods,
	// CronJob → its jobs, Node → its pods, Namespace → pods in it.
	// ok is false when the object has no children (pods: use Containers).
	Drill(ref resource.Ref) (q Query, ok bool)
	// Containers lists the containers (init, regular, ephemeral) of a pod (from cache).
	Containers(ref resource.Ref) Snapshot
	// Events lists the events whose involvedObject is ref, newest first (from cache).
	Events(ref resource.Ref) Snapshot
	// Revisions returns the rollout revision history of a Deployment,
	// StatefulSet, or DaemonSet (from cache).
	Revisions(ref resource.Ref) RevisionHistory
	// UsedBy returns the resources in the session cache that reference ref.
	// Informers for relevant consumer kinds are started on demand.
	UsedBy(ref resource.Ref) UsedByResult
	// Exposure evaluates how a Pod, Deployment or Service is exposed and
	// which NetworkPolicies apply to it (from cache).
	Exposure(ref resource.Ref) ExposureResult
	// Search searches already-cached objects without making any API call.
	Search(query, namespace string, limit int) SearchResult

	// Details returns the structured details of one object (from cache).
	Details(ref resource.Ref) (render.Details, error)
	IncidentBundler
	// YAML returns the object as YAML, Secret values masked (from cache).
	YAML(ref resource.Ref) (string, error)
	// Describe returns a kubectl-describe-like text (network: events…).
	Describe(ctx context.Context, ref resource.Ref) (string, error)

	// Actions lists the actions applicable to a kind, write actions hidden
	// in read-only mode.
	Actions(k resource.Kind) []action.Descriptor
	// ActionParams returns the parameters of an action for a target, with
	// defaults and choices resolved from the cluster when the action knows
	// how (network; falls back to the static Descriptor.Params).
	ActionParams(ctx context.Context, actionID string, t action.Target) ([]action.Param, error)
	// Plan prepares an action (preview + guard rails) without writing.
	Plan(ctx context.Context, actionID string, t action.Target) (action.Plan, error)
	// Execute runs a confirmed plan through the audited write path.
	Execute(ctx context.Context, p action.Plan) (action.Result, error)

	// Logs starts streaming logs (network). Close the stream when done.
	Logs(ctx context.Context, req logs.Request) (logs.Stream, error)

	// PortForwards lists the port-forwards started by actions, every session.
	PortForwards() []PortForward
	// StopPortForward stops one port-forward by ID.
	StopPortForward(id string) error
	// PortForwardProfiles returns the port-forward profiles configured for the active context.
	PortForwardProfiles() []PortForwardProfileSpec
	// StartPortForwardProfile starts every tunnel in the named profile with auto-reconnect.
	StartPortForwardProfile(ctx context.Context, name string) ([]PortForward, error)
	// StopPortForwardProfile stops every tunnel belonging to the named profile.
	StopPortForwardProfile(name string) int

	// SecretValue fetches one Secret value from the API server on explicit
	// user request (never from cache; never logged) (§7.4).
	SecretValue(ctx context.Context, ref resource.Ref, key string) (string, error)

	// SetNamespace tells the engine the namespace the user looks at
	// (AllNamespaces = every one): plugins are asked about that one.
	SetNamespace(namespace string)

	// Findings returns the security findings of one object: posture rules,
	// RBAC analysis and providers (from cache, evaluated incrementally).
	Findings(ref resource.Ref) []security.Finding
	// SecurityOverview returns every finding of a namespace (AllNamespaces =
	// whole cluster), sorted by severity (from cache).
	SecurityOverview(namespace string) SecurityReport

	// Problems returns what is failing in a namespace (AllNamespaces =
	// whole cluster), from cache: crashing or stuck pods, unavailable
	// workloads, failed jobs, unhealthy nodes (in every scope), stuck
	// claims, recent warning events and unhealthy well-known custom
	// resources. Worst first.
	Problems(namespace string) ProblemReport
	// Apps groups a namespace (AllNamespaces = whole cluster) by
	// application: workloads with their pods, links, worst problem and
	// recent history (from cache; starts the informers it needs).
	Apps(namespace string) AppsReport
	// CountByNamespace counts the objects of a kind by namespace, when the cache
	// already holds them all: it never starts watching a kind.
	CountByNamespace(k resource.Kind) (counts map[string]int, ok bool)
	// MyPermissions returns what the current user may do in a namespace
	// (SelfSubjectRulesReview; network).
	MyPermissions(ctx context.Context, namespace string) (rbac.Matrix, error)
	// WhoCan answers "who can <verb> <resource> in <namespace>?" from the
	// cached RBAC objects.
	WhoCan(req rbac.Request) ([]rbac.SubjectAccess, error)
	// SubjectPermissions lists everything a ServiceAccount, User or Group may
	// do, from the cached RBAC objects.
	SubjectPermissions(s rbac.Subject) (rbac.Permissions, error)
	// ImageReports returns the known vulnerability reports for the images of
	// an object (pod or workload): Trivy Operator reports or cached scans.
	// Never scans.
	ImageReports(ref resource.Ref) []images.Report
	// ScanImages scans the images of an object with the trivy CLI, on demand
	// (network + CPU; cached by digest for config security.trivy.cacheTTL).
	ScanImages(ctx context.Context, ref resource.Ref) ([]images.Report, error)
	// Scanner describes the available image scanner ("trivy 0.58.1",
	// "trivy-operator") or "" when none.
	Scanner() string

	// Metrics returns live resource usage of a pod or node from
	// metrics-server, with a short history for sparklines (from cache: the
	// engine polls metrics-server only while metrics are being displayed).
	// ok is false when metrics-server is unavailable or has no sample yet.
	Metrics(ref resource.Ref) (m Metrics, ok bool)
	// ClusterUsage returns the evolution of CPU, memory and disk of the
	// cluster and its nodes, and the fill of volume claims, since the
	// session started (from cache; see ClusterUsage). The call counts as
	// metrics activity, like Metrics.
	ClusterUsage() ClusterUsage

	// Contributions serves plugin (and built-in) contributions other than
	// lists and actions (§9.3).
	Contributions

	// Close stops every session, informer and background task.
	Close()
}

// Usage is one resource usage sample.
type Usage struct {
	Time        time.Time
	CPUMilli    int64 // millicores
	MemoryBytes int64
}

// Metrics is the usage of one pod or node.
type Metrics struct {
	Ref     resource.Ref
	Current Usage
	// History holds recent samples, oldest first (bounded, e.g. 60 samples).
	History []Usage
	// Containers holds per-container usage for pods.
	Containers map[string]Usage
	// Requests/limits (pods) or allocatable (nodes, in Limit*) for percentages;
	// 0 when unset.
	CPURequestMilli, CPULimitMilli int64
	MemRequestBytes, MemLimitBytes int64
}

// RevisionHistory is the result of Engine.Revisions.
type RevisionHistory struct {
	Synced    bool
	Forbidden bool
	Err       error
	Items     []render.Revision
}

// SecurityReport is the security overview of a scope.
type SecurityReport struct {
	SessionID uint64
	Namespace string
	Findings  []security.Finding
	Summary   security.Summary
	// Synced is false while the objects needed by the rules are still loading.
	Synced bool
}

// ProblemReport is the result of Engine.Problems.
type ProblemReport struct {
	SessionID uint64
	Namespace string
	Problems  []problems.Problem
	Summary   problems.Summary
	// Synced is false while the lists are still loading.
	Synced bool
	// Unreadable are the kinds RBAC does not let us list in this scope
	// ("Nodes", "Events"): problems there are unknown, not absent.
	Unreadable []string
}

// UsedByResult holds the reverse references pointing at a resource.
type UsedByResult struct {
	Synced     bool
	Forbidden  bool
	Err        error
	References []graph.Reference
}

// SearchHit is one match returned by Engine.Search.
type SearchHit struct {
	Kind    resource.Kind
	Ref     resource.Ref
	MatchIn string // name, image, ip, key, label, annotation
	Snippet string
	Health  render.Health
	Score   int
}

// SearchResult holds matches from Engine.Search across cached kinds only.
type SearchResult struct {
	Hits        []SearchHit
	CachedKinds int
	Truncated   bool
}

// PortForwardEntrySpec describes one tunnel inside a PortForwardProfileSpec.
type PortForwardEntrySpec struct {
	Namespace  string
	Kind       string // service | pod
	Name       string
	LocalPort  int
	RemotePort string
}

// PortForwardProfileSpec describes a named bundle of port-forwards for a context.
type PortForwardProfileSpec struct {
	Name    string
	Entries []PortForwardEntrySpec
}

// PortForward is a running (or failed/reconnecting) port-forward.
type PortForward struct {
	ID           string
	Context      string
	Profile      string
	Target       resource.Ref // pod or service
	Address      string       // local listen address (127.0.0.1)
	LocalPort    int
	RemotePort   int
	Started      time.Time
	Active       bool
	Reconnecting bool
	Reconnects   int
	Err          string
}

// ContextInfo is a kubeconfig context as shown by the UI.
type ContextInfo struct {
	Name      string
	Cluster   string
	User      string
	Namespace string
	Current   bool // current-context of the kubeconfig
	Active    bool // active session in Vigie
	// Source is the discovered kubeconfig file of the context, "" for the
	// main kubeconfig ($KUBECONFIG or ~/.kube/config).
	Source    string
	Labels    map[string]string
	Protected bool
	ReadOnly  bool
}
