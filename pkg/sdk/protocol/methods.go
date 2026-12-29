package protocol

import (
	"slices"
	"time"
)

// Protocol versions.
const (
	// ProtocolVersion is the current protocol version.
	ProtocolVersion = 1
	// MinProtocolVersion is the oldest version a host still speaks. A host
	// supports the current version and the previous one.
	MinProtocolVersion = 1
)

// SupportedVersions returns the protocol versions this package speaks,
// oldest first.
func SupportedVersions() []int {
	out := make([]int, 0, ProtocolVersion-MinProtocolVersion+1)
	for v := MinProtocolVersion; v <= ProtocolVersion; v++ {
		out = append(out, v)
	}
	return out
}

// Lifecycle methods.
const (
	// MethodInitialize (host → plugin, request) opens the session.
	MethodInitialize = "initialize"
	// MethodInitialized (host → plugin, notification) confirms the
	// handshake; the plugin may call the host API from then on.
	MethodInitialized = "initialized"
	// MethodShutdown (host → plugin, request) asks the plugin to stop work.
	MethodShutdown = "shutdown"
	// MethodExit (host → plugin, notification) asks the process to exit.
	MethodExit = "exit"
	// MethodCancelRequest (both directions, notification) cancels a request.
	MethodCancelRequest = "$/cancelRequest"
)

// Hooks: host → plugin. Each hook serves one kind of contribution declared
// in the manifest.
const (
	// MethodColumnsCompute computes a column's cells for a batch of objects.
	MethodColumnsCompute = "columns/compute"
	// MethodDetailsRender renders a detail tab for one object.
	MethodDetailsRender = "details/render"
	// MethodActionPreview describes what an action is about to do.
	MethodActionPreview = "action/preview"
	// MethodActionRun runs an action the user confirmed.
	MethodActionRun = "action/run"
	// MethodCommandRun runs a palette command.
	MethodCommandRun = "command/run"
	// MethodSecurityCheck evaluates a security rule on a batch of objects.
	MethodSecurityCheck = "security/check"
	// MethodSecurityFindings asks a findings provider for its findings.
	MethodSecurityFindings = "security/findings"
	// MethodProblemsDetect asks a problem detector for the current problems.
	MethodProblemsDetect = "problems/detect"
	// MethodViewRows returns the rows of a plugin view.
	MethodViewRows = "view/rows"
	// MethodStatusRender renders a status bar segment.
	MethodStatusRender = "status/render"
	// MethodContextChanged (notification) reports a context or namespace switch.
	MethodContextChanged = "context/changed"
	// MethodK8sChanged (notification) delivers the events of a watch.
	MethodK8sChanged = "k8s/changed"
)

// Host API: plugin → host. Every call is checked against the plugin's
// granted permissions before anything else.
const (
	// MethodK8sList lists objects of one kind.
	MethodK8sList = "k8s/list"
	// MethodK8sGet gets one object.
	MethodK8sGet = "k8s/get"
	// MethodK8sWatch subscribes to changes of one kind ("k8s/changed").
	MethodK8sWatch = "k8s/watch"
	// MethodK8sUnwatch ends a subscription.
	MethodK8sUnwatch = "k8s/unwatch"
	// MethodK8sApply server-side applies an object (previewed, confirmed, audited).
	MethodK8sApply = "k8s/apply"
	// MethodK8sPatch patches an object (previewed, confirmed, audited).
	MethodK8sPatch = "k8s/patch"
	// MethodK8sDelete deletes an object (previewed, confirmed, audited).
	MethodK8sDelete = "k8s/delete"
	// MethodK8sExec runs a non-interactive command in a container.
	MethodK8sExec = "k8s/exec"
	// MethodK8sLogs reads the end of the logs of a container.
	MethodK8sLogs = "k8s/logs"
	// MethodK8sProxy makes a GET request to a pod or a service through the
	// API server.
	MethodK8sProxy = "k8s/proxy"
	// MethodUINotify shows a toast.
	MethodUINotify = "ui/notify"
	// MethodUIConfirm asks the user a yes/no question.
	MethodUIConfirm = "ui/confirm"
	// MethodUIOpenURL opens a URL in the user's browser.
	MethodUIOpenURL = "ui/openURL"
	// MethodNetFetch makes an HTTP request on behalf of the plugin.
	MethodNetFetch = "net/fetch"
	// MethodSigstoreVerify verifies a Sigstore signature with the host's
	// trusted root.
	MethodSigstoreVerify = "sigstore/verify"
	// MethodClipboardWrite writes text to the clipboard.
	MethodClipboardWrite = "clipboard/write"
	// MethodStorageGet reads a value of the plugin's private storage.
	MethodStorageGet = "storage/get"
	// MethodStorageSet writes a value of the plugin's private storage.
	MethodStorageSet = "storage/set"
	// MethodStorageDelete deletes a value of the plugin's private storage.
	MethodStorageDelete = "storage/delete"
)

// Direction tells which side sends a method.
type Direction int

const (
	// HostToPlugin methods are sent by Vigie (hooks, lifecycle).
	HostToPlugin Direction = iota + 1
	// PluginToHost methods are sent by the plugin (host API).
	PluginToHost
	// BothWays methods may be sent by either side ($/cancelRequest).
	BothWays
)

// String implements fmt.Stringer.
func (d Direction) String() string {
	switch d {
	case HostToPlugin:
		return "host→plugin"
	case PluginToHost:
		return "plugin→host"
	case BothWays:
		return "both"
	default:
		return "unknown"
	}
}

// MethodInfo describes one method of the protocol.
type MethodInfo struct {
	// Name is the method name ("columns/compute").
	Name string
	// Direction tells who sends it.
	Direction Direction
	// Notification is true for one-way methods (no response).
	Notification bool
	// Permission is the permission the caller needs, in the documentation
	// form ("k8s:read:<kind>", "network:<url>"); "" means none. Only host
	// API methods require permissions; use [PermissionSet.Check] to
	// enforce them.
	Permission string
	// Timeout is the default deadline. For hooks it is enforced by the
	// host; for host API methods it is the longest the host lets a call
	// run, user prompts excluded (see UserWait). 0 for notifications.
	Timeout time.Duration
	// UserWait is the extra time the call may spend waiting for a user
	// decision (a confirmation prompt), on top of Timeout.
	UserWait time.Duration
	// Contribution is the manifest contribution a hook serves
	// ("columns", "actions"…), "" for other methods.
	Contribution string
}

// UserDecisionTimeout bounds how long the host waits for the user to answer
// a prompt opened on behalf of a plugin.
const UserDecisionTimeout = 5 * time.Minute

// ShutdownGrace is how long the host waits, after sending "shutdown", for
// the plugin process to exit before killing it.
const ShutdownGrace = 2 * time.Second

var methodTable = []MethodInfo{
	// Lifecycle.
	{Name: MethodInitialize, Direction: HostToPlugin, Timeout: 5 * time.Second},
	{Name: MethodInitialized, Direction: HostToPlugin, Notification: true},
	{Name: MethodShutdown, Direction: HostToPlugin, Timeout: ShutdownGrace},
	{Name: MethodExit, Direction: HostToPlugin, Notification: true},
	{Name: MethodCancelRequest, Direction: BothWays, Notification: true},

	// Hooks.
	{Name: MethodColumnsCompute, Direction: HostToPlugin, Timeout: 500 * time.Millisecond, Contribution: "columns"},
	{Name: MethodDetailsRender, Direction: HostToPlugin, Timeout: 2 * time.Second, Contribution: "detailTabs"},
	{Name: MethodActionPreview, Direction: HostToPlugin, Timeout: 20 * time.Second, Contribution: "actions"},
	{Name: MethodActionRun, Direction: HostToPlugin, Timeout: 60 * time.Second, UserWait: UserDecisionTimeout, Contribution: "actions"},
	{Name: MethodCommandRun, Direction: HostToPlugin, Timeout: 60 * time.Second, UserWait: UserDecisionTimeout, Contribution: "commands"},
	{Name: MethodSecurityCheck, Direction: HostToPlugin, Timeout: 2 * time.Second, Contribution: "rules"},
	{Name: MethodSecurityFindings, Direction: HostToPlugin, Timeout: 5 * time.Second, Contribution: "findingsProviders"},
	{Name: MethodProblemsDetect, Direction: HostToPlugin, Timeout: 5 * time.Second, Contribution: "problemDetectors"},
	{Name: MethodViewRows, Direction: HostToPlugin, Timeout: 2 * time.Second, Contribution: "views"},
	{Name: MethodStatusRender, Direction: HostToPlugin, Timeout: 500 * time.Millisecond, Contribution: "statusSegments"},
	{Name: MethodContextChanged, Direction: HostToPlugin, Notification: true},
	{Name: MethodK8sChanged, Direction: HostToPlugin, Notification: true},

	// Host API.
	{Name: MethodK8sList, Direction: PluginToHost, Permission: "k8s:read:<kind>", Timeout: 10 * time.Second},
	{Name: MethodK8sGet, Direction: PluginToHost, Permission: "k8s:read:<kind>", Timeout: 10 * time.Second},
	{Name: MethodK8sWatch, Direction: PluginToHost, Permission: "k8s:read:<kind>", Timeout: 10 * time.Second},
	{Name: MethodK8sUnwatch, Direction: PluginToHost, Timeout: 2 * time.Second},
	{Name: MethodK8sApply, Direction: PluginToHost, Permission: "k8s:write:<kind>", Timeout: 15 * time.Second, UserWait: UserDecisionTimeout},
	{Name: MethodK8sPatch, Direction: PluginToHost, Permission: "k8s:write:<kind>", Timeout: 15 * time.Second, UserWait: UserDecisionTimeout},
	{Name: MethodK8sDelete, Direction: PluginToHost, Permission: "k8s:write:<kind>", Timeout: 15 * time.Second, UserWait: UserDecisionTimeout},
	{Name: MethodK8sExec, Direction: PluginToHost, Permission: "k8s:exec", Timeout: 60 * time.Second, UserWait: UserDecisionTimeout},
	{Name: MethodK8sLogs, Direction: PluginToHost, Permission: "k8s:logs", Timeout: 10 * time.Second},
	{Name: MethodK8sProxy, Direction: PluginToHost, Permission: "k8s:proxy:<kind>:<port>", Timeout: 10 * time.Second},
	{Name: MethodUINotify, Direction: PluginToHost, Permission: "ui:notify", Timeout: 2 * time.Second},
	{Name: MethodUIConfirm, Direction: PluginToHost, Permission: "ui:confirm", Timeout: 2 * time.Second, UserWait: UserDecisionTimeout},
	{Name: MethodUIOpenURL, Direction: PluginToHost, Permission: "network:<url>", Timeout: 2 * time.Second},
	{Name: MethodNetFetch, Direction: PluginToHost, Permission: "network:<url>", Timeout: 30 * time.Second},
	{Name: MethodSigstoreVerify, Direction: PluginToHost, Timeout: 30 * time.Second},
	{Name: MethodClipboardWrite, Direction: PluginToHost, Permission: "clipboard", Timeout: 2 * time.Second},
	{Name: MethodStorageGet, Direction: PluginToHost, Timeout: 2 * time.Second},
	{Name: MethodStorageSet, Direction: PluginToHost, Timeout: 2 * time.Second},
	{Name: MethodStorageDelete, Direction: PluginToHost, Timeout: 2 * time.Second},
}

// Methods returns the description of every method, in specification order.
func Methods() []MethodInfo { return slices.Clone(methodTable) }

// Lookup returns the description of a method.
func Lookup(method string) (MethodInfo, bool) {
	for _, m := range methodTable {
		if m.Name == method {
			return m, true
		}
	}
	return MethodInfo{}, false
}

// DefaultTimeout returns the default deadline of a method (Timeout +
// UserWait), 0 for notifications and unknown methods. It fits
// [ConnOptions.CallTimeout] on the host side.
func DefaultTimeout(method string) time.Duration {
	m, ok := Lookup(method)
	if !ok {
		return 0
	}
	return m.Timeout + m.UserWait
}
