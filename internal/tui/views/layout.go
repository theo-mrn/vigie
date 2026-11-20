package views

import "math"

// Orientation is how the list and the detail panel share the screen.
type Orientation int

// Orientations: automatic (stacked on narrow but tall terminals), side by
// side, or stacked (list above the details).
const (
	OrientAuto Orientation = iota
	OrientHorizontal
	OrientVertical
)

// String returns the name persisted in the state file.
func (o Orientation) String() string {
	switch o {
	case OrientHorizontal:
		return "horizontal"
	case OrientVertical:
		return "vertical"
	default:
		return "auto"
	}
}

// ParseOrientation is the inverse of Orientation.String.
func ParseOrientation(s string) Orientation {
	switch s {
	case "horizontal":
		return OrientHorizontal
	case "vertical":
		return OrientVertical
	default:
		return OrientAuto
	}
}

// Layout geometry.
const (
	// StackWidth is the body width under which panels stack vertically
	// (when tall enough) instead of collapsing the details.
	StackWidth = 100
	// StackMinHeight is the body height from which panels may stack.
	StackMinHeight = 30

	minListW, minPanelW = 30, 32
	minListH, minPanelH = 7, 8

	// SplitStep and SplitStepV are the keyboard resize steps (cells).
	SplitStep  = 4
	SplitStepV = 2

	// minRatio and maxRatio bound a stored split.
	minRatio, maxRatio = 0.15, 0.85
)

// Stacked reports whether panels are stacked for a body of w×h.
func (l Layout) Stacked(w, h int) bool {
	switch l.Orientation {
	case OrientHorizontal:
		return false
	case OrientVertical:
		return true
	}
	return w < StackWidth && h >= StackMinHeight
}

// ListWidth is the width of the list beside the panel, in a body w wide:
// the stored split, or the default (55%, up to 80 columns when the panel
// keeps 54), clamped so both panels stay usable.
func (l Layout) ListWidth(w int) int {
	lw := max(w*55/100, min(w-54, 80))
	if l.Split > 0 {
		lw = int(math.Round(float64(w) * l.Split))
	}
	return clampSplit(lw, w, minListW, minPanelW)
}

// ListHeight is the height of the list above the panel when stacked.
func (l Layout) ListHeight(h int) int {
	lh := h * 55 / 100
	if l.SplitV > 0 {
		lh = int(math.Round(float64(h) * l.SplitV))
	}
	return clampSplit(lh, h, minListH, minPanelH)
}

// clampSplit keeps a list size between its minimum and total minus the
// panel's minimum (halving both minimums on tiny screens).
func clampSplit(v, total, minA, minB int) int {
	if total < minA+minB {
		minA, minB = total/2, total/2
	}
	return max(minA, min(v, total-minB))
}

// ratio converts a list size into a stored split.
func ratio(size, total int) float64 {
	if total <= 0 {
		return 0
	}
	return min(max(float64(size)/float64(total), minRatio), maxRatio)
}

// Resize moves the split by delta cells (keyboard), for a body of w×h.
func (l *Layout) Resize(delta, w, h int) {
	if l.Stacked(w, h) {
		l.SplitV = ratio(l.ListHeight(h)+delta, h)
		return
	}
	l.Split = ratio(l.ListWidth(w)+delta, w)
}

// DragTo puts the split so the list is size cells wide (or tall when
// stacked), clamped like ListWidth/ListHeight.
func (l *Layout) DragTo(size, w, h int) {
	if l.Stacked(w, h) {
		l.SplitV = ratio(clampSplit(size, h, minListH, minPanelH), h)
		return
	}
	l.Split = ratio(clampSplit(size, w, minListW, minPanelW), w)
}

// ToggleOrientation switches between side by side and stacked, from what
// is shown now.
func (l *Layout) ToggleOrientation(w, h int) {
	if l.Stacked(w, h) {
		l.Orientation = OrientHorizontal
	} else {
		l.Orientation = OrientVertical
	}
	l.Collapsed = false
}

// Reset restores the default split and the automatic orientation.
func (l *Layout) Reset() {
	l.Split, l.SplitV, l.Orientation = 0, 0, OrientAuto
}
