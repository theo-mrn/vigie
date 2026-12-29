// Package msgs holds the messages exchanged between the root model, views,
// the palette and dialogs. Keeping them in one leaf package avoids import
// cycles and makes every navigation or command expressible as data (palette
// entries carry the message they dispatch).
package msgs

import (
	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security/rbac"
)

// OpenKind replaces the view stack with the list of a kind in the current
// namespace (":po", palette "Pods").
type OpenKind struct{ Kind resource.Kind }

// OpenQuery pushes a list for a query (drill-down, links). Select, when set,
// is the name of the object to select once loaded; Tab, when set, is the
// detail tab to show for it (the security overview opens "security").
type OpenQuery struct {
	Query           engine.Query
	SelectNamespace string
	Select          string
	Tab             string
}

// OpenLogs pushes the logs view of pods, containers or workloads (§5.6).
type OpenLogs struct {
	Targets   []resource.Ref
	Container string
	Title     string
}

// OpenView pushes a view of the view registry by ID ("security-overview").
type OpenView struct{ ID string }

// OpenSubject pushes the permissions of a ServiceAccount, User or Group.
type OpenSubject struct{ Subject rbac.Subject }

// ShowTab asks the top view to show a detail tab (Focus: focus and zoom
// the panel, like "!" does for the security tab).
type ShowTab struct {
	ID    string
	Focus bool
}

// Loggable reports whether logs can be streamed for objects of a kind:
// pods, containers and the workloads that select pods (logs.Request).
func Loggable(kindID string) bool {
	switch kindID {
	case resource.Pods.ID(), "containers", resource.Deployments.ID(), resource.StatefulSets.ID(),
		resource.DaemonSets.ID(), resource.ReplicaSets.ID(), resource.Jobs.ID(), resource.Services.ID():
		return true
	}
	return false
}

// OpenContainers pushes the containers of a pod.
type OpenContainers struct{ Pod resource.Ref }

// Pop pops the top view (Esc).
type Pop struct{}

// SwitchNamespace changes the namespace ("" = all namespaces).
type SwitchNamespace struct{ Namespace string }

// SwitchContext asks for a context switch (async).
type SwitchContext struct{ Name string }

// PromptImpersonate opens the modal to impersonate a ServiceAccount or User.
type PromptImpersonate struct{}

// Impersonate switches the active context into a temporary read-only session
// impersonating User/Groups.
type Impersonate struct {
	User   string
	Groups []string
}

// ClearImpersonation closes the temporary impersonated session and restores
// the real user on the active context.
type ClearImpersonation struct{}

// PinContext pins a context to the Watchdog.
type PinContext struct{ Name string }

// UnpinContext removes a context from the Watchdog.
type UnpinContext struct{ Name string }

// StartPortForwardProfile starts every tunnel in the named config profile.
type StartPortForwardProfile struct{ Name string }

// StopPortForwardProfile stops every tunnel belonging to the named config profile.
type StopPortForwardProfile struct{ Name string }

// RunAction starts the write path for an action on the current selection
// (Target.Refs empty) or on an explicit target.
type RunAction struct {
	Action action.Descriptor
	Target *action.Target
}

// OpenPalette opens the palette, prefilled with Query.
type OpenPalette struct {
	Query   string
	Command bool // opened with ":" (k9s command mode)
}

// Toast shows a notification.
type Toast struct {
	Level int // toast.Level
	Text  string
}

// Command is a global command (theme, wide, help…), dispatched by palette
// entries and keys.
type Command struct{ ID string }

// Global command IDs.
const (
	CmdCycleTheme    = "theme.cycle"
	CmdToggleWide    = "view.wide"
	CmdToggleDetails = "view.details"
	CmdFullscreen    = "view.fullscreen"
	CmdHelp          = "help"
	CmdQuit          = "quit"
	CmdBack          = "view.back"
	CmdClearFilter   = "view.clearFilter"
	CmdResetLayout   = "view.resetLayout"
	CmdToggleStack   = "view.toggleStack"
)

// RunCommand runs a contributed palette command (eng.RunCommand) on the
// current selection.
type RunCommand struct {
	ID     string
	Title  string
	Source contrib.Source
}

// OpenContribView pushes a contributed view (eng.Views), a table fed by
// eng.ViewRows.
type OpenContribView struct {
	ID     string
	Title  string
	Source contrib.Source
}

// ReviewPlugin opens the consent screen of a plugin (Plugins view, g).
type ReviewPlugin struct{ Name string }

// PluginsChanged tells the views that the plugin set changed (granted,
// enabled, disabled): the Plugins view re-reads it.
type PluginsChanged struct{}

// LayoutChanged tells the root the panel layout changed (resize, stack):
// it persists it.
type LayoutChanged struct{}

// Spin asks the root to animate the shared spinner until nothing is busy.
type Spin struct{}

// Cmd wraps a message in a command.
func Cmd(m tea.Msg) tea.Cmd { return func() tea.Msg { return m } }
