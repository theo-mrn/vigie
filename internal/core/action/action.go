// Package action defines operations on resources (delete, scale, restart,
// exec, edit…) and the single write path every one of them goes through:
// plan (preview + guard rails) → confirmation by the UI → run → audit
// (ARCHITECTURE.md §5.5, §7.5 and §9.11 #5). Plugins use the same path.
package action

import (
	"context"
	"io"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Param is an input an action asks for before running ("replicas").
type Param struct {
	Name    string
	Prompt  string
	Default string
	// Choices, when set, are the valid values (a Secret's keys, a pod's
	// containers): the UI offers a picker.
	Choices []string
	// Optional parameters may be left empty (the action receives "").
	Optional bool
}

// ParamResolver is implemented by actions whose parameter defaults or
// choices depend on the target (current replica count, Secret keys,
// container names, ports). It never writes.
type ParamResolver interface {
	ResolveParams(ctx context.Context, t Target) ([]Param, error)
}

// Descriptor is the static description of an action, enough to build the
// palette and the help bar without running anything.
type Descriptor struct {
	ID          string // "pod.delete"
	Title       string // "Delete pod"
	Key         string // default key hint ("d"); the keymap may override it
	Destructive bool   // deletes or disrupts: stronger confirmation
	Writes      bool   // changes the cluster: hidden in read-only mode, audited
	Multi       bool   // can run on a multi-selection
	// Audit records the action in the audit log even though it does not
	// write (copying a Secret value, §7.4). Writes always imply Audit.
	Audit bool
	// WriteIntent marks an action that does not write itself but only leads
	// to a write in a later step (edit: open $EDITOR, then apply): it asks
	// for no confirmation but is hidden and blocked in read-only mode.
	WriteIntent bool
	Params      []Param
	Source      contrib.Source
}

// Target is what an action runs on.
type Target struct {
	Context string
	Kind    resource.Kind
	Refs    []resource.Ref // one or more objects (multi-selection)
	Params  map[string]string
}

// Preview tells the user what is about to happen.
type Preview struct {
	Summary string // one or more human lines
	Diff    string // optional unified diff (edit, scale…)
	// Token ties a run to what this very preview showed, for actions that
	// implement PreviewedRunner. Opaque to everyone else.
	Token string
}

// PreviewedRunner is implemented by actions whose run depends on what their
// preview showed the user (plugin actions: the previewed writes are covered
// by the confirmation). The executor calls RunPreviewed instead of Run when
// the confirmed plan carries a Preview.Token.
type PreviewedRunner interface {
	RunPreviewed(ctx context.Context, t Target, token string) (Result, error)
}

// TerminalCommand is a process the UI runs with the terminal handed over
// (shell, $EDITOR). Its method set matches what Bubble Tea's ExecProcess
// needs, without the engine importing any UI package.
type TerminalCommand interface {
	Run() error
	SetStdin(io.Reader)
	SetStdout(io.Writer)
	SetStderr(io.Writer)
}

// Result is the outcome of running an action.
type Result struct {
	Message string // short success text for a toast
	// Terminal, when set, must be run by the UI with the terminal handed over;
	// Then is called afterwards with its exit error.
	Terminal TerminalCommand
	Then     func(ctx context.Context, termErr error) (Result, error)
	// Next, when set, is a follow-up plan that needs its own confirmation
	// (for example the diff produced after editing in $EDITOR).
	Next *Plan
	// Copy, when set, is text the UI should put in the clipboard.
	Copy string
	// Output, when set, is text the UI shows in a scrollable panel
	// (T1 command plugins in "output" mode, drain reports…).
	Output string
}

// Action is one operation on resources.
type Action interface {
	Descriptor() Descriptor
	Applies(k resource.Kind) bool
	Preview(ctx context.Context, t Target) (Preview, error)
	Run(ctx context.Context, t Target) (Result, error)
}

// Registry holds every available action, built-in and plugin.
type Registry interface {
	Register(a Action) error
	Unregister(id string)
	Get(id string) (Action, bool)
	// For returns the actions applicable to a kind, in registration order.
	For(k resource.Kind) []Action
}

// ConfirmMode is how strongly the user must confirm a plan.
type ConfirmMode int

const (
	ConfirmNone     ConfirmMode = iota // read-only or harmless action
	ConfirmYesNo                       // y/n modal
	ConfirmTypeName                    // protected context: retype the resource name
)

// Plan is an action ready to run once the user confirms.
type Plan struct {
	Action  Descriptor
	Target  Target
	Preview Preview
	Confirm ConfirmMode
	// ConfirmText is what the user must type for ConfirmTypeName.
	ConfirmText string
	// Blocked is non-empty when guard rails forbid the action
	// (read-only mode, destructive bulk action on a protected context).
	Blocked string
}

// Executor is the single write path.
type Executor interface {
	// Plan computes the preview and the guard rails. It never writes.
	Plan(ctx context.Context, actionID string, t Target) (Plan, error)
	// Execute runs a confirmed plan and records it in the audit log.
	Execute(ctx context.Context, p Plan) (Result, error)
}
