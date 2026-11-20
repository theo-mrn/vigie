// Package views holds the screens of the TUI: the list view (a table for an
// engine query, with the detail panel on its right) and the detail panel's
// tabs, contributed through a registry like every extension point (§9.3
// "detailTabs", §9.11 #1).
package views

import (
	"context"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/keys"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// View is a screen of the view stack (ARCHITECTURE.md §6.1, adapted to
// Bubble Tea v2: sub-views render strings, only the root returns a tea.View).
type View interface {
	Init() tea.Cmd
	Update(tea.Msg) (View, tea.Cmd)
	View(width, height int) string
	KeyHelp() []key.Binding
	Title() string

	// ID identifies the view; asynchronous messages are routed by ID.
	ID() int
	// Capturing reports whether a text input has focus: the root then
	// forwards every key to the view instead of applying global bindings.
	Capturing() bool
	// Busy reports whether something is loading (drives the spinner).
	Busy() bool
	// Selection is what actions and the palette apply to.
	Selection() Selection
	// Close releases subscriptions and cancels pending work.
	Close()
}

// Selection is the current kind and selected objects of a view.
type Selection struct {
	Kind    resource.Kind
	HasKind bool
	// Refs are the marked objects, or the selected one when none is marked.
	Refs []resource.Ref
	// Current is the object under the cursor (nil when the list is empty).
	Current *resource.Ref
}

// Zoom is the fullscreen state of the panels.
type Zoom int

const (
	ZoomNone Zoom = iota
	ZoomList
	ZoomPanel
)

// Layout is the panel state shared by every view of the stack, so that
// collapsing or resizing the detail panel survives navigation.
type Layout struct {
	Collapsed bool
	Zoom      Zoom
	// Split is the list's share of the width beside the panel (0 = default).
	Split float64
	// SplitV is the list's share of the height when stacked (0 = default).
	SplitV      float64
	Orientation Orientation
	// Dragging is true while the split is dragged with the mouse: the root
	// then routes every mouse event to the top view.
	Dragging bool
}

// Env is the environment shared by the root model and the views. It is only
// touched from the Bubble Tea goroutine (Update/View); commands never read
// it, they capture the values they need.
type Env struct {
	// Blurred is true while another part of the screen (the problems
	// drawer) has the keyboard: views draw themselves unfocused.
	Blurred bool

	Engine    engine.Engine
	Theme     *theme.Theme
	Keys      *keys.KeyMap
	Now       func() time.Time
	Session   engine.SessionInfo
	Namespace string
	Wide      bool
	Layout    Layout
	Refresh   time.Duration
	Tabs      *TabRegistry
	Ctx       context.Context
	// Frame returns the current spinner frame.
	Frame func() string

	nextID int
}

// NewID returns a fresh view/tab ID.
func (e *Env) NewID() int {
	e.nextID++
	return e.nextID
}

// SpinnerFrame returns the current spinner frame (or a static glyph).
func (e *Env) SpinnerFrame() string {
	if e.Frame != nil {
		return e.Frame()
	}
	return e.Theme.Icons.Spinner[0]
}

// rect is a screen region, relative to the view's origin.
type rect struct{ x, y, w, h int }

func (r rect) contains(x, y int) bool {
	return x >= r.x && x < r.x+r.w && y >= r.y && y < r.y+r.h
}

// relMouse translates a mouse message to coordinates relative to r.
func relMouse(msg tea.MouseMsg, r rect) tea.MouseMsg {
	m := msg.Mouse()
	m.X -= r.x
	m.Y -= r.y
	switch msg.(type) {
	case tea.MouseClickMsg:
		return tea.MouseClickMsg(m)
	case tea.MouseReleaseMsg:
		return tea.MouseReleaseMsg(m)
	case tea.MouseWheelMsg:
		return tea.MouseWheelMsg(m)
	default:
		return tea.MouseMotionMsg(m)
	}
}
