package protocol

import (
	"bytes"
	"encoding/json"
	"regexp"
	"time"
)

// ---------------------------------------------------------------------------
// Objects

// Ref points at one Kubernetes object. Kind is the kind ID ("pods",
// "deployments.apps", "applications.argoproj.io"), never an alias and never
// versioned. Cluster-scoped objects have no namespace.
type Ref struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	UID       string `json:"uid,omitempty"`
}

// String renders the ref as kind/namespace/name (kind/name when cluster-scoped).
func (r Ref) String() string {
	if r.Namespace == "" {
		return r.Kind + "/" + r.Name
	}
	return r.Kind + "/" + r.Namespace + "/" + r.Name
}

// Object is a Kubernetes object on the wire: its reference, its
// resourceVersion and, when the plugin may read its kind, its full content
// as unstructured JSON (Secret values masked unless k8s:secrets is granted,
// managedFields removed).
type Object struct {
	Ref
	ResourceVersion string `json:"resourceVersion,omitempty"`
	// Raw is the object as the API server returns it (apiVersion, kind,
	// metadata, spec, status…). Absent when the plugin holds no
	// k8s:read permission for the kind.
	Raw json.RawMessage `json:"object,omitempty"`
}

// ---------------------------------------------------------------------------
// Lifecycle

// PluginInfo identifies a plugin.
type PluginInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// SessionInfo describes the active Kubernetes context.
type SessionInfo struct {
	// Context is the kubeconfig context name.
	Context string `json:"context"`
	// Cluster is the cluster name of the context, informational.
	Cluster string `json:"cluster,omitempty"`
	// Namespace is the active namespace; "" means all namespaces.
	Namespace string `json:"namespace,omitempty"`
	// ReadOnly is true when the session refuses writes.
	ReadOnly bool `json:"readOnly,omitempty"`
	// Protected is true for contexts configured as protected (stronger
	// confirmations).
	Protected bool `json:"protected,omitempty"`
}

// ThemeInfo describes the user's theme semantically. Plugins never send
// colors; this only helps them pick words or glyphs.
type ThemeInfo struct {
	// Name is the theme name ("dark", "light", "high-contrast", or custom).
	Name string `json:"name"`
	// Dark is true for dark backgrounds.
	Dark bool `json:"dark,omitempty"`
	// HighContrast is true for high-contrast themes.
	HighContrast bool `json:"highContrast,omitempty"`
	// ASCII is true when the user disabled Unicode icons: prefer plain
	// ASCII text in cells.
	ASCII bool `json:"ascii,omitempty"`
}

// RateLimit is a token bucket.
type RateLimit struct {
	// PerSecond is the sustained rate.
	PerSecond float64 `json:"perSecond"`
	// Burst is the bucket size.
	Burst int `json:"burst"`
}

// Limits are the limits the host enforces on the plugin.
type Limits struct {
	// MaxMessageBytes bounds every message body, both ways.
	MaxMessageBytes int `json:"maxMessageBytes"`
	// MaxConcurrentRequests bounds the plugin's in-flight host API calls.
	MaxConcurrentRequests int `json:"maxConcurrentRequests"`
	// MaxWatches bounds the plugin's active watches.
	MaxWatches int `json:"maxWatches"`
	// HostAPI is the rate limit on host API calls.
	HostAPI RateLimit `json:"hostApi"`
	// Notify is the rate limit on ui/notify.
	Notify RateLimit `json:"notify"`
	// MaxBatchObjects is the largest batch of objects in one hook call.
	MaxBatchObjects int `json:"maxBatchObjects"`
	// StorageMaxValueBytes bounds one storage value.
	StorageMaxValueBytes int `json:"storageMaxValueBytes"`
	// StorageMaxTotalBytes bounds the plugin's whole storage.
	StorageMaxTotalBytes int `json:"storageMaxTotalBytes"`
	// TimeoutsMs maps hook methods to the deadline the host enforces, in
	// milliseconds. The SDK applies them to handler contexts.
	TimeoutsMs map[string]int64 `json:"timeoutsMs,omitempty"`
}

// Default limits, used by [DefaultLimits].
const (
	DefaultMaxWatches         = 16
	DefaultHostAPIPerSecond   = 50
	DefaultHostAPIBurst       = 100
	DefaultNotifyPerSecond    = 1
	DefaultNotifyBurst        = 5
	DefaultMaxBatchObjects    = 500
	DefaultStorageValueBytes  = 64 << 10
	DefaultStorageTotalBytes  = 1 << 20
	DefaultMaxHostConcurrency = 16
)

// DefaultLimits returns the limits a host applies by default.
func DefaultLimits() Limits {
	timeouts := map[string]int64{}
	for _, m := range methodTable {
		if m.Direction == HostToPlugin && !m.Notification {
			timeouts[m.Name] = (m.Timeout + m.UserWait).Milliseconds()
		}
	}
	return Limits{
		MaxMessageBytes:       DefaultMaxMessageSize,
		MaxConcurrentRequests: DefaultMaxHostConcurrency,
		MaxWatches:            DefaultMaxWatches,
		HostAPI:               RateLimit{PerSecond: DefaultHostAPIPerSecond, Burst: DefaultHostAPIBurst},
		Notify:                RateLimit{PerSecond: DefaultNotifyPerSecond, Burst: DefaultNotifyBurst},
		MaxBatchObjects:       DefaultMaxBatchObjects,
		StorageMaxValueBytes:  DefaultStorageValueBytes,
		StorageMaxTotalBytes:  DefaultStorageTotalBytes,
		TimeoutsMs:            timeouts,
	}
}

// Timeout returns the deadline of a hook from TimeoutsMs, falling back to
// [DefaultTimeout].
func (l Limits) Timeout(method string) time.Duration {
	if ms, ok := l.TimeoutsMs[method]; ok && ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return DefaultTimeout(method)
}

// InitializeParams are the params of "initialize".
type InitializeParams struct {
	// Protocol is the highest protocol version the host speaks.
	Protocol int `json:"protocol"`
	// SupportedProtocols lists every version the host speaks.
	SupportedProtocols []int `json:"supportedProtocols"`
	// VigieVersion is the host's version ("0.6.0").
	VigieVersion string `json:"vigieVersion"`
	// Plugin is the plugin as installed (name and version from the manifest).
	Plugin PluginInfo `json:"plugin"`
	// GrantedPermissions are the permissions the user granted: a subset of
	// the manifest's permissions.
	GrantedPermissions []string `json:"grantedPermissions"`
	// Session is the active context.
	Session SessionInfo `json:"session"`
	// Theme describes the user's theme.
	Theme ThemeInfo `json:"theme"`
	// Limits are the limits the host enforces.
	Limits Limits `json:"limits"`
	// Settings is what the user's config.yaml says under
	// plugins.settings.<name>: a JSON object, absent when there is none.
	// The host does not check it, and restarts the plugin when it changes.
	Settings json.RawMessage `json:"settings,omitempty"`
}

// InitializeResult is the result of "initialize".
type InitializeResult struct {
	// Protocol is the version the plugin will speak: one of the host's
	// SupportedProtocols.
	Protocol int `json:"protocol"`
	// Plugin identifies the plugin; Name must match the manifest.
	Plugin PluginInfo `json:"plugin"`
	// Capabilities are the contributions the plugin actually serves: a
	// subset of the manifest's. The host never calls hooks for others.
	Capabilities Capabilities `json:"capabilities"`
}

// Capabilities lists contribution IDs per contribution type.
type Capabilities struct {
	Columns           []string `json:"columns,omitempty"`
	Actions           []string `json:"actions,omitempty"`
	DetailTabs        []string `json:"detailTabs,omitempty"`
	Rules             []string `json:"rules,omitempty"`
	FindingsProviders []string `json:"findingsProviders,omitempty"`
	ProblemDetectors  []string `json:"problemDetectors,omitempty"`
	Commands          []string `json:"commands,omitempty"`
	Views             []string `json:"views,omitempty"`
	StatusSegments    []string `json:"statusSegments,omitempty"`
	// ContextChanged is true if the plugin wants "context/changed".
	ContextChanged bool `json:"contextChanged,omitempty"`
}

// CancelParams are the params of "$/cancelRequest".
type CancelParams struct {
	ID ID `json:"id"`
}

// ---------------------------------------------------------------------------
// Hooks (host → plugin)

// ColumnsComputeParams are the params of "columns/compute".
type ColumnsComputeParams struct {
	// Column is the column ID.
	Column string `json:"column"`
	// Context is the kube context the objects come from.
	Context string `json:"context"`
	// Kind is the kind ID of the objects.
	Kind string `json:"kind"`
	// Objects is the batch (at most Limits.MaxBatchObjects).
	Objects []Object `json:"objects"`
}

// ColumnsComputeResult is the result of "columns/compute".
type ColumnsComputeResult struct {
	// Values maps object UIDs to cells. Missing UIDs get an empty cell.
	Values map[string]Cell `json:"values"`
	// MaxAgeSeconds, when > 0, tells the host to recompute the cells after
	// this delay even if the objects did not change (values that depend on
	// time or on other objects). Otherwise cells are cached by
	// (column, uid, resourceVersion).
	MaxAgeSeconds int `json:"maxAgeSeconds,omitempty"`
}

// DetailsRenderParams are the params of "details/render".
type DetailsRenderParams struct {
	Tab     string `json:"tab"`
	Context string `json:"context"`
	// Object is the object the tab is shown for. For a row of a view, it
	// is the object behind the row (its Ref), empty when it has none.
	Object Object `json:"object"`
	// View and Row are set when the tab is shown for a row of a plugin
	// view: the view ID and the row as "view/rows" returned it.
	View string `json:"view,omitempty"`
	Row  *Row   `json:"row,omitempty"`
}

// ActionParams are the params of "action/preview" and "action/run".
type ActionParams struct {
	// Action is the action ID.
	Action  string `json:"action"`
	Context string `json:"context"`
	// Kind is the kind ID of the targets.
	Kind string `json:"kind"`
	// Targets are the selected objects (one, or several for multi actions).
	// For rows of a view, they are the objects behind the rows (their Ref),
	// possibly of several kinds (Kind is then empty), possibly none.
	Targets []Object `json:"targets"`
	// View and Rows are set when the action runs on rows of a plugin view:
	// the view ID and the selected rows as "view/rows" returned them.
	View string `json:"view,omitempty"`
	Rows []Row  `json:"rows,omitempty"`
	// Params are the values the user entered for the action's params.
	Params map[string]string `json:"params,omitempty"`
	// RunToken is set on "action/run" only: an opaque token valid while
	// the run is in flight. Passing it on write calls marks them as part
	// of the confirmed action (see the write flow in the specification).
	RunToken string `json:"runToken,omitempty"`
}

// Preview is the result of "action/preview": what the action will do.
// The host shows it in the confirmation; it is informational, the host
// previews every actual write itself.
type Preview struct {
	// Summary is one or more human lines.
	Summary string `json:"summary"`
	// Diff is an optional unified diff.
	Diff string `json:"diff,omitempty"`
}

// RunResult is the result of "action/run" and "command/run".
type RunResult struct {
	// Message is a short success text shown in a toast.
	Message string `json:"message,omitempty"`
	// Output is text the host shows in a scrollable panel.
	Output string `json:"output,omitempty"`
}

// CommandRunParams are the params of "command/run".
type CommandRunParams struct {
	Command   string `json:"command"`
	Context   string `json:"context"`
	Namespace string `json:"namespace,omitempty"`
	// Kind is the kind ID of the current list, if any.
	Kind string `json:"kind,omitempty"`
	// Selection is the current selection, if any.
	Selection []Object `json:"selection,omitempty"`
	// RunToken, as for actions, scopes write calls to this run. Commands
	// have no confirmed targets, so their writes are always confirmed.
	RunToken string `json:"runToken,omitempty"`
}

// Severity of a finding.
type Severity string

// Severities, from least to most severe.
const (
	SeverityInfo     Severity = "info"
	SeverityLow      Severity = "low"
	SeverityMedium   Severity = "medium"
	SeverityHigh     Severity = "high"
	SeverityCritical Severity = "critical"
)

// Valid reports whether s is a defined severity.
func (s Severity) Valid() bool {
	switch s {
	case SeverityInfo, SeverityLow, SeverityMedium, SeverityHigh, SeverityCritical:
		return true
	default:
		return false
	}
}

// Finding is the result of one security check on one object.
type Finding struct {
	// RuleID identifies the check. For "security/check" it defaults to the
	// rule ID; providers use their own IDs ("falco:shell-in-container").
	RuleID   string   `json:"ruleId,omitempty"`
	Severity Severity `json:"severity"`
	Target   Ref      `json:"target"`
	Title    string   `json:"title"`
	Detail   string   `json:"detail,omitempty"`
	// Fix is a concrete remediation, a YAML snippet when possible.
	Fix string `json:"fix,omitempty"`
}

// SecurityCheckParams are the params of "security/check".
type SecurityCheckParams struct {
	Rule    string   `json:"rule"`
	Context string   `json:"context"`
	Objects []Object `json:"objects"`
}

// SecurityFindingsParams are the params of "security/findings".
type SecurityFindingsParams struct {
	Provider  string `json:"provider"`
	Context   string `json:"context"`
	Namespace string `json:"namespace,omitempty"`
}

// FindingsResult is the result of "security/check" and "security/findings".
type FindingsResult struct {
	Findings []Finding `json:"findings"`
}

// ProblemSeverity orders problems.
type ProblemSeverity string

// Problem severities.
const (
	// ProblemWarning is degraded or at risk.
	ProblemWarning ProblemSeverity = "warning"
	// ProblemCritical is broken now.
	ProblemCritical ProblemSeverity = "critical"
)

// Valid reports whether s is a defined problem severity.
func (s ProblemSeverity) Valid() bool { return s == ProblemWarning || s == ProblemCritical }

// Problem is an object that needs attention, shown in the Problems view
// beside the ones Vigie detects.
type Problem struct {
	Target   Ref             `json:"target"`
	Severity ProblemSeverity `json:"severity"`
	// Status is a short label ("Degraded", "Rollout paused").
	Status string `json:"status"`
	// Message says why, on one line.
	Message string `json:"message,omitempty"`
	// Since is when the problem started (zero: unknown).
	Since time.Time `json:"since,omitzero"`
}

// ProblemsDetectParams are the params of "problems/detect".
type ProblemsDetectParams struct {
	Detector string `json:"detector"`
	Context  string `json:"context"`
	// Namespace restricts the search; "" means the whole cluster.
	Namespace string `json:"namespace,omitempty"`
}

// ProblemsDetectResult is the result of "problems/detect".
type ProblemsDetectResult struct {
	Problems []Problem `json:"problems"`
}

// ViewRowsParams are the params of "view/rows".
type ViewRowsParams struct {
	View      string `json:"view"`
	Context   string `json:"context"`
	Namespace string `json:"namespace,omitempty"`
}

// Row is one row of a plugin view.
type Row struct {
	// ID is stable across refreshes (selection follows it).
	ID string `json:"id"`
	// Cells maps the view's column IDs (from the manifest) to cells.
	Cells map[string]Cell `json:"cells"`
	// Health is the overall health of the row.
	Health Health `json:"health,omitempty"`
	// Ref, when set, lets the user navigate to the object.
	Ref *Ref `json:"ref,omitempty"`
}

// ViewRowsResult is the result of "view/rows".
type ViewRowsResult struct {
	Rows []Row `json:"rows"`
}

// StatusRenderParams are the params of "status/render".
type StatusRenderParams struct {
	Segment   string `json:"segment"`
	Context   string `json:"context"`
	Namespace string `json:"namespace,omitempty"`
}

// StatusRenderResult is the result of "status/render". An empty cell text
// hides the segment.
type StatusRenderResult struct {
	Cell Cell `json:"cell"`
}

// ContextChangedParams are the params of "context/changed".
type ContextChangedParams struct {
	Session SessionInfo `json:"session"`
}

// ---------------------------------------------------------------------------
// Host API (plugin → host)

// K8sListParams are the params of "k8s/list".
type K8sListParams struct {
	// Context defaults to the active context.
	Context string `json:"context,omitempty"`
	Kind    string `json:"kind"`
	// Namespace restricts a namespaced kind; "" means all namespaces.
	Namespace     string `json:"namespace,omitempty"`
	LabelSelector string `json:"labelSelector,omitempty"`
	FieldSelector string `json:"fieldSelector,omitempty"`
	// Limit caps the number of items (the host may cap it lower).
	Limit int `json:"limit,omitempty"`
	// Continue resumes a previous list.
	Continue string `json:"continue,omitempty"`
	// MetadataOnly returns objects with their apiVersion, kind and metadata
	// only: enough for names, labels, annotations and ages, and much
	// cheaper for large objects.
	MetadataOnly bool `json:"metadataOnly,omitempty"`
	// Fields reduces the objects to these paths ("spec.containers.resources",
	// "metadata.ownerReferences"), through lists, besides apiVersion, kind
	// and the name and namespace. At most [MaxListFields].
	Fields []string `json:"fields,omitempty"`
}

// MaxListFields bounds [K8sListParams.Fields].
const MaxListFields = 32

// K8sListResult is the result of "k8s/list".
type K8sListResult struct {
	Items           []Object `json:"items"`
	ResourceVersion string   `json:"resourceVersion,omitempty"`
	// Continue is set when more items remain.
	Continue string `json:"continue,omitempty"`
}

// K8sGetParams are the params of "k8s/get".
type K8sGetParams struct {
	Context   string `json:"context,omitempty"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	// Live reads the API server even when Vigie has the object in its
	// cache, which may be a moment late and leaves out the last-applied
	// annotation.
	Live bool `json:"live,omitempty"`
}

// K8sGetResult is the result of "k8s/get".
type K8sGetResult struct {
	Object Object `json:"object"`
}

// K8sWatchParams are the params of "k8s/watch".
type K8sWatchParams struct {
	Context       string `json:"context,omitempty"`
	Kind          string `json:"kind"`
	Namespace     string `json:"namespace,omitempty"`
	LabelSelector string `json:"labelSelector,omitempty"`
	// SkipInitial skips the synthetic "added" events describing the
	// current state.
	SkipInitial bool `json:"skipInitial,omitempty"`
}

// K8sWatchResult is the result of "k8s/watch".
type K8sWatchResult struct {
	WatchID string `json:"watchId"`
}

// K8sUnwatchParams are the params of "k8s/unwatch".
type K8sUnwatchParams struct {
	WatchID string `json:"watchId"`
}

// Watch event types.
const (
	EventAdded    = "added"
	EventModified = "modified"
	EventDeleted  = "deleted"
)

// WatchEvent is one change of a watched object.
type WatchEvent struct {
	// Type is "added", "modified" or "deleted".
	Type   string `json:"type"`
	Object Object `json:"object"`
}

// K8sChangedParams are the params of "k8s/changed". The host coalesces
// events: one notification may carry several.
type K8sChangedParams struct {
	WatchID string       `json:"watchId"`
	Events  []WatchEvent `json:"events,omitempty"`
	// Closed is true on the last notification of a watch (context closed,
	// permission revoked, watch limit, error). Error tells why, if any.
	Closed bool   `json:"closed,omitempty"`
	Error  *Error `json:"error,omitempty"`
}

// WriteOptions are common to every write method.
type WriteOptions struct {
	// Reason is a human sentence shown in the confirmation and the audit
	// log ("Roll back payments to revision 41").
	Reason string `json:"reason,omitempty"`
	// DryRun asks the host to compute the outcome (server-side dry run)
	// without writing, confirming or auditing.
	DryRun bool `json:"dryRun,omitempty"`
	// RunToken is the token of the "action/run" or "command/run" request
	// this write belongs to, if any.
	RunToken string `json:"runToken,omitempty"`
}

// PatchType is the type of a patch.
type PatchType string

// Patch types.
const (
	PatchMerge     PatchType = "merge"     // RFC 7386 JSON merge patch
	PatchJSON      PatchType = "json"      // RFC 6902 JSON patch
	PatchStrategic PatchType = "strategic" // Kubernetes strategic merge patch (built-in kinds only)
)

// SubresourceStatus patches the status of an object: the API server ignores
// status changes made on the object itself.
const SubresourceStatus = "status"

// K8sPatchParams are the params of "k8s/patch".
type K8sPatchParams struct {
	Context   string          `json:"context,omitempty"`
	Kind      string          `json:"kind"`
	Namespace string          `json:"namespace,omitempty"`
	Name      string          `json:"name"`
	PatchType PatchType       `json:"patchType"`
	Patch     json.RawMessage `json:"patch"`
	// Subresource is "" (the object) or [SubresourceStatus].
	Subresource string `json:"subresource,omitempty"`
	// ResourceVersion, when set, is a precondition: the write fails with
	// Conflict if the object changed.
	ResourceVersion string `json:"resourceVersion,omitempty"`
	WriteOptions
}

// K8sApplyParams are the params of "k8s/apply" (server-side apply with the
// field manager "vigie-plugin-<name>").
type K8sApplyParams struct {
	Context string `json:"context,omitempty"`
	// Kind is the kind ID; it must match the object's apiVersion and kind.
	Kind string `json:"kind"`
	// Object is the full desired object (apiVersion, kind, metadata.name…).
	Object json.RawMessage `json:"object"`
	// Force takes ownership of conflicting fields.
	Force bool `json:"force,omitempty"`
	WriteOptions
}

// Deletion propagation policies.
const (
	PropagationBackground = "Background"
	PropagationForeground = "Foreground"
	PropagationOrphan     = "Orphan"
)

// K8sDeleteParams are the params of "k8s/delete".
type K8sDeleteParams struct {
	Context   string `json:"context,omitempty"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	// Propagation is "Background" (default), "Foreground" or "Orphan".
	Propagation     string `json:"propagation,omitempty"`
	ResourceVersion string `json:"resourceVersion,omitempty"`
	WriteOptions
}

// Write outcomes.
const (
	OutcomeApplied   = "applied"
	OutcomeUnchanged = "unchanged"
	OutcomeDeleted   = "deleted"
	OutcomeDryRun    = "dryRun"
)

// WriteResult is the result of "k8s/apply", "k8s/patch" and "k8s/delete".
type WriteResult struct {
	// Outcome is "applied", "unchanged" (no difference: nothing was
	// written or confirmed), "deleted" or "dryRun".
	Outcome string `json:"outcome"`
	// Object is the resulting object (absent after a delete).
	Object *Object `json:"object,omitempty"`
	// Diff is the unified diff the host computed (and showed, unless
	// dry run), Secret values masked.
	Diff string `json:"diff,omitempty"`
}

// K8sExecParams are the params of "k8s/exec": a non-interactive command.
type K8sExecParams struct {
	Context   string `json:"context,omitempty"`
	Namespace string `json:"namespace"`
	Pod       string `json:"pod"`
	// Container defaults to the pod's default container.
	Container string `json:"container,omitempty"`
	// Command is the argv, never interpreted by a shell.
	Command []string `json:"command"`
	// Stdin is UTF-8 text written to the command's stdin, if any.
	Stdin string `json:"stdin,omitempty"`
	// TimeoutSeconds bounds the command (default and maximum 60).
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
	WriteOptions
}

// K8sExecResult is the result of "k8s/exec".
type K8sExecResult struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exitCode"`
	// Truncated is true when the output exceeded 1 MiB per stream.
	Truncated bool `json:"truncated,omitempty"`
}

// MaxLogsBytes bounds the text of a "k8s/logs" result: the end of the logs
// is kept.
const MaxLogsBytes = 1 << 20

// Lines of "k8s/logs".
const (
	DefaultLogsLines = 500
	MaxLogsLines     = 10000
)

// K8sLogsParams are the params of "k8s/logs": the last lines of the logs of
// a container, not followed.
type K8sLogsParams struct {
	Context   string `json:"context,omitempty"`
	Namespace string `json:"namespace"`
	Pod       string `json:"pod"`
	// Container may be left out when the pod has only one.
	Container string `json:"container,omitempty"`
	// TailLines is how many lines to read from the end (default
	// [DefaultLogsLines], maximum [MaxLogsLines]).
	TailLines int `json:"tailLines,omitempty"`
	// SinceTime leaves out the lines written before.
	SinceTime time.Time `json:"sinceTime,omitzero"`
	// Previous reads the previous run of the container.
	Previous bool `json:"previous,omitempty"`
	// Timestamps starts each line with its RFC 3339 time.
	Timestamps bool `json:"timestamps,omitempty"`
}

// K8sLogsResult is the result of "k8s/logs".
type K8sLogsResult struct {
	Text string `json:"text"`
	// Truncated is true when the beginning was left out because the text
	// exceeded [MaxLogsBytes].
	Truncated bool `json:"truncated,omitempty"`
}

// MaxProxyBodyBytes bounds the body of a "k8s/proxy" response.
const MaxProxyBodyBytes = 2 << 20

// K8sProxyParams are the params of "k8s/proxy": an HTTP GET to a port of a
// pod or a service, through the API server.
type K8sProxyParams struct {
	Context string `json:"context,omitempty"`
	// Kind is "pods" or "services".
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Port      int    `json:"port"`
	// HTTPS talks TLS to the port (the API server does not check the
	// certificate).
	HTTPS bool `json:"https,omitempty"`
	// Path starts with "/" (default "/"), without a query.
	Path  string            `json:"path,omitempty"`
	Query map[string]string `json:"query,omitempty"`
}

// K8sProxyResult is the result of "k8s/proxy". Any HTTP status the pod or
// service answers is a result, not an error.
type K8sProxyResult struct {
	Status      int    `json:"status"`
	ContentType string `json:"contentType,omitempty"`
	// Body is the response body (base64 in JSON).
	Body []byte `json:"body,omitempty"`
}

// Notification levels.
const (
	LevelInfo    = "info"
	LevelSuccess = "success"
	LevelWarn    = "warn"
	LevelError   = "error"
)

// UINotifyParams are the params of "ui/notify".
type UINotifyParams struct {
	// Level is "info" (default), "success", "warn" or "error".
	Level   string `json:"level,omitempty"`
	Message string `json:"message"`
}

// UIConfirmParams are the params of "ui/confirm".
type UIConfirmParams struct {
	Title   string `json:"title"`
	Message string `json:"message,omitempty"`
	// Destructive styles the prompt as dangerous.
	Destructive bool `json:"destructive,omitempty"`
}

// UIConfirmResult is the result of "ui/confirm".
type UIConfirmResult struct {
	Confirmed bool `json:"confirmed"`
}

// UIOpenURLParams are the params of "ui/openURL".
type UIOpenURLParams struct {
	URL string `json:"url"`
}

// MaxFetchBodyBytes bounds the body of a "net/fetch" request and response.
const MaxFetchBodyBytes = 2 << 20

// MaxFetchTimeoutSeconds is the default and the longest deadline of a
// "net/fetch" request.
const MaxFetchTimeoutSeconds = 30

// NetFetchParams are the params of "net/fetch".
type NetFetchParams struct {
	// Method is the HTTP method (default "GET").
	Method string `json:"method,omitempty"`
	URL    string `json:"url"`
	// Headers are the request headers, one value each.
	Headers map[string]string `json:"headers,omitempty"`
	// Body is the request body (base64 in JSON).
	Body []byte `json:"body,omitempty"`
	// TimeoutSeconds bounds the request (default and maximum 30).
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
}

// NetFetchResult is the result of "net/fetch". Any HTTP status is a result,
// not an error.
type NetFetchResult struct {
	Status int `json:"status"`
	// URL is the URL that answered, after redirects.
	URL     string              `json:"url"`
	Headers map[string][]string `json:"headers,omitempty"`
	// Body is the response body (base64 in JSON).
	Body []byte `json:"body,omitempty"`
}

// MaxSigstoreBundleBytes bounds the bundle of a "sigstore/verify" request,
// and MaxSigstoreArtifactBytes its artifact.
const (
	MaxSigstoreBundleBytes   = 1 << 20
	MaxSigstoreArtifactBytes = 2 << 20
)

// SigstoreVerifyParams are the params of "sigstore/verify": a Sigstore
// bundle and what it signs, either the artifact itself or its digest.
type SigstoreVerifyParams struct {
	// Bundle is a Sigstore bundle, in its JSON form (any version sigstore-go
	// reads, from v0.1).
	Bundle json.RawMessage `json:"bundle"`
	// Artifact is what is signed (base64 in JSON), at most 2 MiB.
	Artifact []byte `json:"artifact,omitempty"`
	// ArtifactDigest is the SHA-256 of what is signed, "sha256:<hex>",
	// when Artifact is not given.
	ArtifactDigest string `json:"artifactDigest,omitempty"`
}

// CheckSigstoreVerify checks the params of "sigstore/verify" as hosts do:
// a JSON bundle of at most MaxSigstoreBundleBytes, and an artifact of at
// most MaxSigstoreArtifactBytes or else a SHA-256 digest.
func CheckSigstoreVerify(p SigstoreVerifyParams) error {
	switch {
	case !json.Valid(p.Bundle) || bytes.TrimSpace(p.Bundle)[0] != '{':
		return NewError(CodeInvalidParams, "bundle must be a JSON object")
	case len(p.Bundle) > MaxSigstoreBundleBytes:
		return Errorf(CodeLimitExceeded, "bundle larger than %d bytes", MaxSigstoreBundleBytes).WithData(ErrorData{Limit: MaxSigstoreBundleBytes})
	case len(p.Artifact) > MaxSigstoreArtifactBytes:
		return Errorf(CodeLimitExceeded, "artifact larger than %d bytes", MaxSigstoreArtifactBytes).WithData(ErrorData{Limit: MaxSigstoreArtifactBytes})
	case p.Artifact != nil && p.ArtifactDigest != "":
		return NewError(CodeInvalidParams, "give artifact or artifactDigest, not both")
	case p.Artifact == nil && !sha256Digest.MatchString(p.ArtifactDigest):
		return NewError(CodeInvalidParams, `artifactDigest must be "sha256:" and 64 hexadecimal digits`)
	}
	return nil
}

var sha256Digest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// SigstoreVerifyResult is the result of "sigstore/verify". A signature that
// does not verify is a result (Verified false, Reason set), not an error.
type SigstoreVerifyResult struct {
	Verified bool `json:"verified"`
	// Reason says why it does not verify.
	Reason string `json:"reason,omitempty"`
	// Certificate describes the signing certificate of a keyless signature.
	// A bundle signed with a key verifies nothing here: Reason says so, and
	// the plugin checks the key itself.
	Certificate *SigstoreCertificate `json:"certificate,omitempty"`
	// SignedAt is the first verified timestamp of the signature.
	SignedAt time.Time `json:"signedAt,omitzero"`
}

// SigstoreCertificate is what a Fulcio certificate says of its holder.
type SigstoreCertificate struct {
	// Identity is the subject alternative name (an email, a workflow URI).
	Identity string `json:"identity"`
	// Issuer is the OIDC issuer.
	Issuer string `json:"issuer"`
	// SourceRepository and SourceDigest are the repository and commit the
	// CI declared, when it did.
	SourceRepository string `json:"sourceRepository,omitempty"`
	SourceDigest     string `json:"sourceDigest,omitempty"`
}

// ClipboardWriteParams are the params of "clipboard/write".
type ClipboardWriteParams struct {
	Text string `json:"text"`
}

// StorageKeyPattern is the grammar of storage keys.
const StorageKeyPattern = `^[A-Za-z0-9._-]{1,128}$`

// StorageGetParams are the params of "storage/get".
type StorageGetParams struct {
	Key string `json:"key"`
}

// StorageGetResult is the result of "storage/get".
type StorageGetResult struct {
	Found bool            `json:"found"`
	Value json.RawMessage `json:"value,omitempty"`
}

// StorageSetParams are the params of "storage/set".
type StorageSetParams struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

// StorageDeleteParams are the params of "storage/delete".
type StorageDeleteParams struct {
	Key string `json:"key"`
}
