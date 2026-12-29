// Package header draws the top bar: logo, context ▸ cluster ▸ namespace,
// the breadcrumb of the view stack, and the PROD / READ-ONLY badges. A
// protected context turns the whole bar red (§2 "Le contexte se voit", §7.5).
package header

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"

	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// Data is what the header shows.
type Data struct {
	Context       string
	Cluster       string
	Namespace     string // "" = all namespaces
	Crumbs        []string
	Protected     bool
	ReadOnly      bool
	Impersonating string // compact label when impersonating ("sa:ns/name" or user); "" otherwise
	Busy          string // spinner frame + text while switching context, "" otherwise
	// Problems is the problem count of the namespace (nil: not shown).
	Problems *Problems
}

// Problems is the health summary shown on the right of the header.
type Problems struct {
	Critical, Warning int
	// Synced is false while the cluster is still being checked.
	Synced bool
}

// Render draws the header on one line of width w.
func Render(th *theme.Theme, d Data, w int) string {
	s := &th.S
	base, key, val, crumb := s.Header, s.HeaderKey, s.HeaderValue, s.HeaderCrumb
	if d.Protected {
		base, key, val, crumb = s.HeaderProd, s.HeaderProd, s.HeaderProdBold, s.HeaderProd
	}
	ic := th.Icons
	ns := d.Namespace
	if ns == "" {
		ns = "all"
	}
	ctx := d.Context
	if ctx == "" {
		ctx = "—"
	}

	// Right side: badges.
	var right []string
	if d.Busy != "" {
		right = append(right, key.Render(d.Busy))
	}
	if p := d.Problems; p != nil {
		right = append(right, problemsBadge(th, *p, base))
	}
	if d.Impersonating != "" {
		right = append(right, s.BadgeReadOnly.Render(" as: "+d.Impersonating+" "))
	}
	if d.ReadOnly {
		right = append(right, s.BadgeReadOnly.Render(" "+ic.Lock+" READ-ONLY "))
	}
	if d.Protected {
		right = append(right, s.BadgeProd.Render(" "+ic.Prod+" PROD "))
	}
	rightStr := strings.Join(right, base.Render(" "))
	rw := textutil.StyledWidth(rightStr)

	// Left: the logo pill, the context, the namespace, then the trail of
	// the view stack: "⎈ vigie  kind-vigie › ns payments   Pods › logs".
	logoPill := s.Pill.Render(" " + ic.Logo + " vigie ")
	if d.Protected {
		logoPill = s.BadgeProd.Render(" " + ic.Logo + " vigie ")
	}
	sep := key.Render(" " + ic.Crumb + " ")
	ctxPart := val.Render(ctx)
	nsPart := key.Render("ns ") + crumb.Bold(true).Render(ns)
	withCluster := logoPill + base.Render("  ") + ctxPart + key.Render(" ("+d.Cluster+")") + sep + nsPart
	noCluster := logoPill + base.Render("  ") + ctxPart + sep + nsPart
	leftStr := withCluster
	if d.Cluster == "" || d.Cluster == d.Context || textutil.StyledWidth(withCluster)+rw+2 > w {
		leftStr = noCluster
	}

	// Breadcrumb in the remaining space; the last crumb stands out.
	avail := w - textutil.StyledWidth(leftStr) - rw - 2
	if len(d.Crumbs) > 0 && avail > 8 {
		room := avail - 4
		parts := make([]string, len(d.Crumbs))
		copy(parts, d.Crumbs)
		trail := strings.Join(parts, " "+ic.Crumb+" ")
		var styled string
		if textutil.Width(trail) > room {
			styled = key.Render(textutil.Truncate(trail, room, ic.Ellipsis))
		} else {
			last := len(parts) - 1
			if last > 0 {
				styled = key.Render(strings.Join(parts[:last], " "+ic.Crumb+" ") + " " + ic.Crumb + " ")
			}
			styled += val.Render(parts[last])
		}
		leftStr += base.Render("    ") + styled
	}

	gap := w - textutil.StyledWidth(leftStr) - rw - 1
	if gap < 1 {
		leftStr = textutil.TruncateStyled(leftStr, max(0, w-rw-2), ic.Ellipsis)
		gap = w - textutil.StyledWidth(leftStr) - rw - 1
	}
	line := leftStr + base.Render(strings.Repeat(" ", max(0, gap))) + rightStr
	if rw > 0 {
		line += base.Render(" ")
	}
	return textutil.PadStyled(line, w)
}

// problemsBadge is "✗ 3 critical ▲ 5 warnings", "● healthy" or
// "checking…", in health colors on the header background: the state of
// the cluster stays in sight on every screen (":problems" lists it).
func problemsBadge(th *theme.Theme, p Problems, base lipgloss.Style) string {
	color := func(h render.Health) lipgloss.Style {
		return base.Foreground(th.HealthStyle(h).GetForeground())
	}
	var parts []string
	if p.Critical > 0 {
		parts = append(parts, color(render.HealthBad).Bold(true).Render(fmt.Sprintf("%s %d critical", th.Icons.HealthGlyph(render.HealthBad), p.Critical)))
	}
	if p.Warning > 0 {
		word := "warnings"
		if p.Warning == 1 {
			word = "warning"
		}
		parts = append(parts, color(render.HealthWarn).Render(fmt.Sprintf("%s %d %s", th.Icons.HealthGlyph(render.HealthWarn), p.Warning, word)))
	}
	switch {
	case len(parts) == 0 && !p.Synced:
		return base.Faint(true).Render("checking…")
	case len(parts) == 0:
		return color(render.HealthOK).Render(th.Icons.HealthGlyph(render.HealthOK) + " healthy")
	}
	return strings.Join(parts, base.Render("  "))
}
