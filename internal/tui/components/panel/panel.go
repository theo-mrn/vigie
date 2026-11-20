// Package panel draws a panel: a title line, a body and a footer line.
// Flat themes draw it borderless on a background layer, with a focus rail
// on the left edge of the focused panel:
//
//	▏ Pods (42) · filter: api              ⇅ NAME
//	▏ …
//	▏                                    12 of 42
//
// Other themes (high contrast, few colors) draw a bordered box with the
// title in the top border and the footer in the bottom one.
package panel

import (
	"strings"

	"charm.land/lipgloss/v2"

	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// Grip is the edge of a panel being dragged to resize it: drawn in the
// theme's Grip style as feedback.
type Grip int

// Grips.
const (
	GripNone Grip = iota
	GripRight
	GripLeft
	GripTop
	GripBottom
)

// Box describes a panel to draw.
type Box struct {
	Width, Height int    // outer size
	Title         string // styled, left of the top border
	Right         string // styled, right of the top border
	Footer        string // styled, right of the bottom border
	FooterLeft    string // styled, left of the bottom border
	Focused       bool
	Body          string // fitted to the inner size
	Grip          Grip
	// Tint is the background layer of a flat panel (canvas by default).
	Tint theme.Tint
}

// TitleX is the column where the title starts, from the panel's left edge
// (click targets in the title line).
func TitleX(th *theme.Theme) int {
	if th.Flat {
		return 2
	}
	return 3
}

// Inner returns the inner size of a panel of outer size w×h.
func Inner(w, h int) (iw, ih int) { return max(0, w-4), max(0, h-2) }

// Render draws the box. The body gets one column of padding on each side.
func Render(th *theme.Theme, b Box) string {
	if b.Width < 4 || b.Height < 2 {
		return textutil.Fit("", max(0, b.Width), max(0, b.Height))
	}
	if th.Flat {
		return renderFlat(th, b)
	}
	bs := th.S.Border
	if b.Focused {
		bs = th.S.BorderFocus
	}
	box := th.Icons.Box
	iw, ih := Inner(b.Width, b.Height)
	gs := th.S.Grip
	side := func(g Grip) lipgloss.Style {
		if b.Grip == g {
			return gs
		}
		return bs
	}
	top, bottom, left, right := side(GripTop), side(GripBottom), side(GripLeft), side(GripRight)
	cl := func(edge lipgloss.Style, g Grip) lipgloss.Style { // corner: the gripped side wins
		if b.Grip == g {
			return gs
		}
		return edge
	}

	var out strings.Builder
	out.WriteString(edge(top, cl(top, GripLeft), cl(top, GripRight), box.TL, box.H, box.TR, b.Title, b.Right, b.Width))
	lv, rv := left.Render(box.V), right.Render(box.V)
	for _, line := range textutil.Lines(b.Body, iw, ih) {
		out.WriteByte('\n')
		out.WriteString(lv)
		out.WriteByte(' ')
		out.WriteString(line)
		out.WriteByte(' ')
		out.WriteString(rv)
	}
	out.WriteByte('\n')
	out.WriteString(edge(bottom, cl(bottom, GripLeft), cl(bottom, GripRight), box.BL, box.H, box.BR, b.FooterLeft, b.Footer, b.Width))
	return out.String()
}

// edge draws a horizontal border with optional left and right labels.
func edge(bs, ls, rs lipgloss.Style, l, h, r, left, right string, w int) string {
	inner := w - 2
	lw, rw := textutil.StyledWidth(left), textutil.StyledWidth(right)
	// Labels are surrounded by one space and start after one dash.
	if lw > 0 && lw+3 > inner {
		left = textutil.TruncateStyled(left, max(0, inner-3), "…")
		lw = textutil.StyledWidth(left)
	}
	if rw > 0 && (lw+3)+(rw+3) > inner {
		right, rw = "", 0
	}
	var sb strings.Builder
	sb.WriteString(ls.Render(l))
	used := 0
	if lw > 0 {
		sb.WriteString(bs.Render(h))
		sb.WriteString(" ")
		sb.WriteString(left)
		sb.WriteString(" ")
		used += lw + 3
	}
	fill := inner - used
	if rw > 0 {
		fill -= rw + 3
	}
	if fill > 0 {
		sb.WriteString(bs.Render(strings.Repeat(h, fill)))
	}
	if rw > 0 {
		sb.WriteString(" ")
		sb.WriteString(right)
		sb.WriteString(" ")
		sb.WriteString(bs.Render(h))
	}
	sb.WriteString(rs.Render(r))
	return sb.String()
}

// renderFlat draws a borderless panel of the same geometry as a box: the
// title and footer lines take the place of the borders, the two side
// columns the place of the border and its padding.
func renderFlat(th *theme.Theme, b Box) string {
	iw, ih := Inner(b.Width, b.Height)
	tint := b.Tint
	if tint == theme.TintNone {
		tint = theme.TintCanvas
	}
	// The focus rail, or the grip being dragged, on the edges.
	leftEdge, rightEdge := " ", " "
	switch {
	case b.Grip == GripLeft:
		leftEdge = th.S.Grip.Render(th.Icons.Rail())
	case b.Focused:
		leftEdge = th.S.Rail.Render(th.Icons.Rail())
	}
	if b.Grip == GripRight {
		rightEdge = th.S.Grip.Render(th.Icons.Rail())
	}
	title := b.Title
	if b.Grip == GripTop {
		title = th.S.Grip.Render(th.Icons.Box.H+th.Icons.Box.H+" ") + title
	}
	footerLeft := b.FooterLeft
	if b.Grip == GripBottom {
		footerLeft = th.S.Grip.Render(th.Icons.Box.H+th.Icons.Box.H+" ") + footerLeft
	}

	var out strings.Builder
	out.WriteString(labels(leftEdge, rightEdge, title, b.Right, b.Width))
	for _, line := range textutil.Lines(b.Body, iw, ih) {
		out.WriteByte('\n')
		out.WriteString(leftEdge)
		out.WriteByte(' ')
		out.WriteString(line)
		out.WriteByte(' ')
		out.WriteString(rightEdge)
	}
	out.WriteByte('\n')
	out.WriteString(labels(leftEdge, rightEdge, footerLeft, b.Footer, b.Width))
	return th.Paint(out.String(), b.Width, tint)
}

// labels is a flat title or footer line: left from column 2, right ending
// two columns before the edge; right is dropped when both do not fit.
func labels(leftEdge, rightEdge, left, right string, w int) string {
	inner := w - 4
	lw, rw := textutil.StyledWidth(left), textutil.StyledWidth(right)
	if lw > inner {
		left = textutil.TruncateStyled(left, inner, "…")
		lw = textutil.StyledWidth(left)
	}
	if rw > 0 && lw+2+rw > inner {
		right, rw = "", 0
	}
	return leftEdge + " " + left + strings.Repeat(" ", max(0, inner-lw-rw)) + right + " " + rightEdge
}
