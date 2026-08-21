// Package host runs Vigie plugins (ARCHITECTURE.md §9.6, §9.10,
// docs/plugin-protocol.md): it supervises one plugin process per
// [Instance] (lazy start, filtered environment, stderr capture, idle stop,
// crash detection with exponential backoff), speaks the protocol with
// pkg/sdk/protocol, and serves the host API with the permission check first
// in every method, then target validation, then the call made with the
// user's own credentials (so RBAC applies on top: a plugin never does more
// than the user). Plugin writes go through the engine's single write path
// (action.Executor: guard rails, confirmation, audit).
package host

import (
	"time"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// Backend is what the host needs from the engine. Implementations must be
// safe for concurrent use and must never block.
type Backend interface {
	// Session returns the open session of a kubeconfig context; "" means
	// the active one. ok is false when the context is not open in Vigie
	// (plugins may only target open contexts: ADR 0007 #4).
	Session(name string) (*cluster.Session, bool)
	// Active describes the active session, ok=false when there is none.
	Active() (protocol.SessionInfo, bool)
	// Guard returns the guard rails of a context (read-only, protected).
	Guard(name string) action.Guard
	// Emit delivers an event to the UI without blocking. It returns false
	// when the event could not be delivered (no UI, or the UI is behind).
	Emit(ev Event) bool
}

// EventKind is the kind of an [Event].
type EventKind int

// Event kinds, mirroring engine.UIEventKind.
const (
	// EventNotify is a toast.
	EventNotify EventKind = iota
	// EventConfirm asks the user a question; answer with Confirmer.Respond.
	EventConfirm
	// EventOpenURL asks the UI to open a URL (permission already checked).
	EventOpenURL
	// EventClipboard asks the UI to write Text to the clipboard.
	EventClipboard
)

// Event is a message from a plugin (or from the host about a plugin) to
// the user. Every string is sanitized.
type Event struct {
	ID      string
	Kind    EventKind
	Plugin  string // plugin name; "" for host messages
	Level   string // info | success | warn | error
	Title   string
	Message string
	URL     string
	Text    string
	// Plan, on a confirmation, is a plugin write (or exec) to show with
	// its diff and to confirm like a built-in write (TypeName on protected
	// contexts).
	Plan *action.Plan
	// Deadline after which a confirmation is answered "no" automatically.
	Deadline time.Time
}
