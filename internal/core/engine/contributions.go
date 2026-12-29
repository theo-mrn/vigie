package engine

import (
	"context"
	"time"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Contributions is the part of the Engine that serves contributions which
// are not lists or actions: palette commands, detail tabs, whole views,
// status segments, and messages from plugins to the user (§9.3). Built-in
// features may register here too (dogfooding); the UI never needs to know
// whether a contribution comes from a plugin, except for its Source badge.
type Contributions interface {
	// Commands lists the palette commands contributed by plugins (and
	// built-ins), in registration order.
	Commands() []Command
	// RunCommand runs a palette command. sel is the current selection (may
	// have no refs). Writes requested by the command go through the
	// confirmation path (UIEvents) and the audit log.
	RunCommand(ctx context.Context, id string, sel action.Target) (action.Result, error)

	// DetailTabs lists the extra detail tabs applicable to a kind.
	DetailTabs(k resource.Kind) []TabInfo
	// RenderTab renders an extra detail tab for one object (network/plugin;
	// bounded by the tab timeout).
	RenderTab(ctx context.Context, tabID string, ref resource.Ref) (TabContent, error)

	// Views lists the whole views contributed by plugins.
	Views() []ViewInfo
	// ViewRows returns the content of a contributed view.
	ViewRows(ctx context.Context, viewID string) (Snapshot, error)

	// StatusSegments returns the current status bar segments (from cache:
	// plugins are polled in the background).
	StatusSegments() []StatusSegment

	// UIEvents delivers messages from plugins to the user: notifications,
	// confirmation requests, URLs to open, clipboard writes. The channel is
	// never closed before Close; events are dropped (and logged) if the UI
	// does not keep up.
	UIEvents() <-chan UIEvent
	// RespondConfirm answers a ConfirmRequest event (ok=false on cancel or
	// timeout). Unknown or expired IDs are ignored.
	RespondConfirm(id string, ok bool)

	// Plugins lists installed plugins and their runtime state.
	Plugins() []PluginInfo
	// SetPluginEnabled enables or disables an installed plugin (persisted in
	// plugins.lock; disabling stops its process and removes its contributions).
	SetPluginEnabled(name string, enabled bool) error
	// GrantPlugin records the user's consent to a plugin's current manifest
	// permissions and binary hash (consent screen).
	GrantPlugin(name string) error
	// PluginLogs returns the last lines of a plugin's stderr (bounded).
	PluginLogs(name string, n int) []string
}

// Command is a palette command.
type Command struct {
	ID     string
	Title  string
	Key    string
	Source contrib.Source
}

// TabInfo describes an extra detail tab.
type TabInfo struct {
	ID     string
	Title  string
	Kinds  []string // kind IDs; empty = all
	Source contrib.Source
}

// TabContent is the rendered content of an extra tab: structured sections,
// or semantic text lines (never raw ANSI).
type TabContent struct {
	Details render.Details
	Lines   []TextLine
}

// TextLine is a line of semantic text.
type TextLine struct {
	Spans []render.Cell // Text + Health + Attr; Pending/Time/Template allowed
}

// ViewInfo describes a contributed view.
type ViewInfo struct {
	ID     string
	Title  string
	Alias  string // its name in the palette (":alias"), "" = none
	Source contrib.Source
}

// StatusSegment is a small badge in the status bar.
type StatusSegment struct {
	ID     string
	Text   string
	Health render.Health
	Source contrib.Source
}

// UIEventKind is the kind of a UIEvent.
type UIEventKind int

const (
	// EventNotify shows a toast (Level: info|warn|error).
	EventNotify UIEventKind = iota
	// EventConfirm asks the user to confirm; answer with RespondConfirm(ID, ok).
	// Plan, when set, is a plugin write to preview (diff) and confirm with the
	// same rules as built-in writes (TypeName on protected contexts).
	EventConfirm
	// EventOpenURL asks the UI to open a URL (already permission-checked).
	EventOpenURL
	// EventClipboard asks the UI to write Text to the clipboard.
	EventClipboard
)

// UIEvent is a message from a plugin (or the engine) to the user.
type UIEvent struct {
	ID      string
	Kind    UIEventKind
	Source  contrib.Source
	Level   string
	Title   string
	Message string
	URL     string
	Text    string
	Plan    *action.Plan
	// Deadline after which a confirmation is answered "no" automatically.
	Deadline time.Time
}

// PluginState is the runtime state of a plugin.
type PluginState int

const (
	PluginStopped    PluginState = iota // installed, enabled, not started (lazy)
	PluginRunning                       // process alive
	PluginDisabled                      // disabled by the user
	PluginCrashed                       // disabled for the session after repeated crashes
	PluginNeedsGrant                    // new/changed permissions or hash: consent needed
	PluginInvalid                       // manifest invalid or incompatible
)

// PluginInfo describes an installed plugin.
type PluginInfo struct {
	Name        string
	Version     string
	Description string
	Tier        string // command | rpc | wasm
	State       PluginState
	StateDetail string // error, crash reason, missing grant…
	Signed      bool
	SignedBy    string // cosign identity when signed
	Permissions []PluginPermission
	// Contributions summary for the Plugins view ("2 columns, 1 action").
	Contributions map[string]int
	Crashes       int
	Dev           bool // installed with --dev (hot reload)
	// Builtin plugins ship inside the Vigie binary (dogfooding): same trust
	// as Vigie itself, nothing to sign or approve separately.
	Builtin bool
}

// PluginPermission is one declared permission with its risk level.
type PluginPermission struct {
	Raw     string // "k8s:read:pods"
	Risk    string // low | medium | high | dangerous
	Granted bool
	Summary string // human description
}
