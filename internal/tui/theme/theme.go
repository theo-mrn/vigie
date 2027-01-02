// Package theme holds Vigie's design system: semantic colors (dark, light,
// high-contrast), the styles built from them for the detected color profile
// (truecolor → 256 → 16 → none), and the icon sets (Nerd Font, Unicode,
// ASCII). Components never hard-code colors: they ask the theme for the style
// of a meaning (health, emphasis, selection…), as renderers describe meaning
// with semantic attributes (ARCHITECTURE.md §6.5, §9.11 #4).
package theme

import (
	"fmt"
	"image/color"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/render"
)

// Built-in theme names.
const (
	Dark         = "dark"
	Light        = "light"
	HighContrast = "high-contrast"
	Auto         = "auto"
)

// Names lists the built-in themes in cycling order.
func Names() []string { return []string{Dark, Light, HighContrast} }

// spec is a semantic color: a truecolor value and its 16-color fallback.
// The 256-color value is derived from the truecolor one. User themes may
// give an explicit value instead of hex (an ANSI 256 index, a named ANSI
// color, or no color at all).
type spec struct {
	hex  string
	ansi color.Color
	val  color.Color // overrides hex when set
}

// set reports whether the spec holds a color (optional roles: emphasis).
func (s spec) set() bool { return s.hex != "" || s.val != nil }

// truecolor is the full-precision value of the spec.
func (s spec) truecolor() color.Color {
	if s.val != nil {
		return s.val
	}
	return lipgloss.Color(s.hex)
}

// palette is the set of semantic colors of a theme.
type palette struct {
	fg, muted, faint, border, borderFocus, accent spec
	ok, warn, bad, done, code                     spec
	selBg, selFg, selBgDim                        spec
	headerBg, headerFg, prodBg, prodFg            spec
	surface, surfaceFg, match                     spec
	// canvas, sunken and raised are the background layers of a flat
	// screen: the main area, the chrome around it (header, bars)
	// and the secondary panels (details). keycap is behind help keys.
	canvas, sunken, raised, keycap          spec
	yKey, yString, yNumber, yBool, yComment spec
	// emphasis optionally colors emphasized text (bold otherwise).
	emphasis spec
	// src is the categorical palette of log source prefixes: distinct hues
	// that carry no health meaning (the prefix text is always shown).
	src [6]spec
}

var palettes = map[string]palette{
	// Dark is "graphite": neutral charcoal layers with no tint, one mint
	// accent, desaturated status colors that stay readable for hours.
	Dark: {
		fg: spec{hex: "#E4E4E7", ansi: lipgloss.White}, muted: spec{hex: "#9B9CA4", ansi: lipgloss.BrightBlack},
		faint: spec{hex: "#62646C", ansi: lipgloss.BrightBlack}, border: spec{hex: "#2E3036", ansi: lipgloss.BrightBlack},
		borderFocus: spec{hex: "#5FC9B9", ansi: lipgloss.Cyan}, accent: spec{hex: "#5FC9B9", ansi: lipgloss.BrightCyan},
		ok: spec{hex: "#7CC48A", ansi: lipgloss.Green}, warn: spec{hex: "#E6B566", ansi: lipgloss.Yellow},
		bad: spec{hex: "#F07070", ansi: lipgloss.BrightRed}, done: spec{hex: "#62646C", ansi: lipgloss.BrightBlack},
		code:  spec{hex: "#8DB6DC", ansi: lipgloss.Blue},
		selBg: spec{hex: "#1F3D39", ansi: lipgloss.Cyan}, selFg: spec{hex: "#F4F4F5", ansi: lipgloss.BrightWhite},
		selBgDim: spec{hex: "#24252A", ansi: lipgloss.BrightBlack},
		headerBg: spec{hex: "#101113", ansi: lipgloss.Black}, headerFg: spec{hex: "#E4E4E7", ansi: lipgloss.White},
		prodBg: spec{hex: "#B8344D", ansi: lipgloss.Red}, prodFg: spec{hex: "#FFFFFF", ansi: lipgloss.BrightWhite},
		surface: spec{hex: "#24252A", ansi: lipgloss.Black}, surfaceFg: spec{hex: "#E4E4E7", ansi: lipgloss.White},
		match: spec{hex: "#F2A65E", ansi: lipgloss.BrightYellow},
		yKey:  spec{hex: "#5FC9B9", ansi: lipgloss.Cyan}, yString: spec{hex: "#7CC48A", ansi: lipgloss.Green},
		yNumber: spec{hex: "#F2A65E", ansi: lipgloss.Yellow}, yBool: spec{hex: "#B79DE0", ansi: lipgloss.Magenta},
		yComment: spec{hex: "#62646C", ansi: lipgloss.BrightBlack},
		canvas:   spec{hex: "#17181B"}, sunken: spec{hex: "#101113"}, raised: spec{hex: "#1D1E22"},
		keycap: spec{hex: "#2E3036"},
		src: [6]spec{
			{hex: "#5FC9B9", ansi: lipgloss.BrightCyan}, {hex: "#B79DE0", ansi: lipgloss.BrightMagenta}, {hex: "#8DB6DC", ansi: lipgloss.BrightBlue},
			{hex: "#F2A65E", ansi: lipgloss.Yellow}, {hex: "#D9A0C8", ansi: lipgloss.Magenta}, {hex: "#A8D08D", ansi: lipgloss.Green},
		},
	},
	Light: {
		fg: spec{hex: "#1F2328", ansi: lipgloss.Black}, muted: spec{hex: "#59636E", ansi: lipgloss.BrightBlack},
		faint: spec{hex: "#818B98", ansi: lipgloss.BrightBlack}, border: spec{hex: "#D1D9E0", ansi: lipgloss.White},
		borderFocus: spec{hex: "#0969DA", ansi: lipgloss.Blue}, accent: spec{hex: "#0969DA", ansi: lipgloss.Blue},
		ok: spec{hex: "#1A7F37", ansi: lipgloss.Green}, warn: spec{hex: "#9A6700", ansi: lipgloss.Yellow},
		bad: spec{hex: "#CF222E", ansi: lipgloss.Red}, done: spec{hex: "#818B98", ansi: lipgloss.BrightBlack},
		code:  spec{hex: "#0550AE", ansi: lipgloss.Blue},
		selBg: spec{hex: "#DDF4FF", ansi: lipgloss.BrightCyan}, selFg: spec{hex: "#1F2328", ansi: lipgloss.Black},
		selBgDim: spec{hex: "#EFF2F5", ansi: lipgloss.White},
		headerBg: spec{hex: "#F6F8FA", ansi: lipgloss.White}, headerFg: spec{hex: "#1F2328", ansi: lipgloss.Black},
		prodBg: spec{hex: "#CF222E", ansi: lipgloss.Red}, prodFg: spec{hex: "#FFFFFF", ansi: lipgloss.BrightWhite},
		surface: spec{hex: "#FFFFFF", ansi: lipgloss.BrightWhite}, surfaceFg: spec{hex: "#1F2328", ansi: lipgloss.Black},
		match: spec{hex: "#BF8700", ansi: lipgloss.Yellow},
		yKey:  spec{hex: "#116329", ansi: lipgloss.Green}, yString: spec{hex: "#0A3069", ansi: lipgloss.Blue},
		yNumber: spec{hex: "#953800", ansi: lipgloss.Yellow}, yBool: spec{hex: "#CF222E", ansi: lipgloss.Magenta},
		yComment: spec{hex: "#59636E", ansi: lipgloss.BrightBlack},
		canvas:   spec{hex: "#FFFFFF"}, sunken: spec{hex: "#F3F5F8"}, raised: spec{hex: "#F8F9FB"},
		keycap: spec{hex: "#E4E8EE"},
		src: [6]spec{
			{hex: "#0550AE", ansi: lipgloss.Blue}, {hex: "#8250DF", ansi: lipgloss.Magenta}, {hex: "#1B7C83", ansi: lipgloss.Cyan},
			{hex: "#BC4C00", ansi: lipgloss.Yellow}, {hex: "#BF3989", ansi: lipgloss.Magenta}, {hex: "#2F6F3E", ansi: lipgloss.Green},
		},
	},
	HighContrast: {
		fg: spec{hex: "#FFFFFF", ansi: lipgloss.BrightWhite}, muted: spec{hex: "#D0D0D0", ansi: lipgloss.White},
		faint: spec{hex: "#B0B0B0", ansi: lipgloss.White}, border: spec{hex: "#B0B0B0", ansi: lipgloss.White},
		borderFocus: spec{hex: "#FFD700", ansi: lipgloss.BrightYellow}, accent: spec{hex: "#FFD700", ansi: lipgloss.BrightYellow},
		ok: spec{hex: "#00FF66", ansi: lipgloss.BrightGreen}, warn: spec{hex: "#FFFF00", ansi: lipgloss.BrightYellow},
		bad: spec{hex: "#FF4040", ansi: lipgloss.BrightRed}, done: spec{hex: "#B0B0B0", ansi: lipgloss.White},
		code:  spec{hex: "#00FFFF", ansi: lipgloss.BrightCyan},
		selBg: spec{hex: "#FFFFFF", ansi: lipgloss.BrightWhite}, selFg: spec{hex: "#000000", ansi: lipgloss.Black},
		selBgDim: spec{hex: "#3A3A3A", ansi: lipgloss.BrightBlack},
		headerBg: spec{hex: "#000000", ansi: lipgloss.Black}, headerFg: spec{hex: "#FFFFFF", ansi: lipgloss.BrightWhite},
		prodBg: spec{hex: "#FF0000", ansi: lipgloss.Red}, prodFg: spec{hex: "#FFFFFF", ansi: lipgloss.BrightWhite},
		surface: spec{hex: "#000000", ansi: lipgloss.Black}, surfaceFg: spec{hex: "#FFFFFF", ansi: lipgloss.BrightWhite},
		match: spec{hex: "#FFD700", ansi: lipgloss.BrightYellow},
		yKey:  spec{hex: "#00FF66", ansi: lipgloss.BrightGreen}, yString: spec{hex: "#00FFFF", ansi: lipgloss.BrightCyan},
		yNumber: spec{hex: "#FFD700", ansi: lipgloss.BrightYellow}, yBool: spec{hex: "#FF80FF", ansi: lipgloss.BrightMagenta},
		yComment: spec{hex: "#D0D0D0", ansi: lipgloss.White},
		src: [6]spec{
			{hex: "#80C8FF", ansi: lipgloss.BrightBlue}, {hex: "#FF80FF", ansi: lipgloss.BrightMagenta}, {hex: "#00FFFF", ansi: lipgloss.BrightCyan},
			{hex: "#FFB000", ansi: lipgloss.BrightYellow}, {hex: "#FF8080", ansi: lipgloss.BrightRed}, {hex: "#80FF80", ansi: lipgloss.BrightGreen},
		},
	},
}

// Theme is the resolved design system for one terminal.
type Theme struct {
	Name string
	Dark bool
	// Custom is set when the theme comes from a user theme file.
	Custom bool
	// Flat themes draw panels without borders, on layered backgrounds
	// (Paint). High contrast and low-color terminals keep the borders.
	Flat    bool
	Profile colorprofile.Profile
	Icons   Icons
	S       Styles

	// Raw colors, for components that compose their own styles.
	Fg, Muted, Faint, Border, BorderFocus, Accent color.Color
	SelBg, Surface, ProdBg                        color.Color

	// tints are the SGR sequences of the background layers ("" = none).
	tints [tintCount]string
}

// Tint is a background layer of a flat theme.
type Tint int

// Tints, from the main area outwards.
const (
	TintNone Tint = iota
	TintCanvas
	TintSunken
	TintRaised
	// Cards: a healthy one, one at risk, one that is broken, and the one
	// under the cursor.
	TintCard
	TintWarn
	TintBad
	TintCursor
	tintCount
)

// Styles are the semantic styles of a theme.
type Styles struct {
	Base, Muted, Faint, Accent, Bold, Emphasis, Code lipgloss.Style
	Health                                           [5]lipgloss.Style

	Header, HeaderLogo, HeaderKey, HeaderValue, HeaderCrumb lipgloss.Style
	HeaderProd, HeaderProdBold                              lipgloss.Style
	BadgeProd, BadgeReadOnly                                lipgloss.Style

	Border, BorderFocus          lipgloss.Style
	PanelTitle, PanelTitleFocus  lipgloss.Style
	TabActive, TabInactive       lipgloss.Style
	TableHeader, TableHeaderSort lipgloss.Style
	Selected, SelectedDim        lipgloss.Style
	Marked                       lipgloss.Style
	// Grip is the border being dragged to resize panels.
	Grip lipgloss.Style
	// Spark is the default color of sparklines (health colors otherwise).
	Spark lipgloss.Style
	// ChartArea is the body of an area chart under its Spark edge: the
	// accent blended into the canvas on flat themes, Spark elsewhere.
	ChartArea lipgloss.Style

	HelpKey, HelpDesc, HelpSep lipgloss.Style
	// KeyCap is a key in the help bar, on its own small background.
	KeyCap lipgloss.Style

	// Pill is the logo; TabPill the active tab (TabActive in low color).
	Pill, TabPill lipgloss.Style
	// Rail is the focus bar on the left edge of the focused flat panel.
	Rail lipgloss.Style

	Surface, SurfaceMuted, SurfaceTitle, SurfaceBorder lipgloss.Style
	Danger, DangerBold, Match, Badge                   lipgloss.Style
	ToastInfo, ToastSuccess, ToastWarn, ToastError     lipgloss.Style

	InputPrompt, InputText, InputPlaceholder, InputCursor lipgloss.Style

	YAMLKey, YAMLString, YAMLNumber, YAMLBool, YAMLComment, YAMLPunct lipgloss.Style
	DiffAdd, DiffDel, DiffHunk                                        lipgloss.Style

	// LogSource are the prefix styles of log sources, by index modulo 6.
	LogSource [6]lipgloss.Style
	// LogSystem is the style of messages from Vigie in a log stream.
	LogSystem lipgloss.Style
	// Severity are the styles of security severities, indexed by
	// security.Severity (info, low, medium, high, critical).
	Severity [5]lipgloss.Style
}

// New resolves a theme. name is one of Names() or "auto"/"" (dark or light
// from the terminal background, isDark). iconMode is one of the Icons* modes.
func New(name string, profile colorprofile.Profile, isDark bool, iconMode string) (*Theme, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	switch name {
	case "", Auto:
		name = Light
		if isDark {
			name = Dark
		}
	}
	p, ok := palettes[name]
	if !ok {
		return nil, fmt.Errorf("unknown theme %q (want one of %s)", name, strings.Join(Names(), ", "))
	}
	t := &Theme{Name: name, Dark: name != Light, Profile: profile, Icons: NewIcons(iconMode)}
	t.build(p)
	return t, nil
}

// MustNew is New for built-in names; it falls back to the dark theme.
func MustNew(name string, profile colorprofile.Profile, isDark bool, iconMode string) *Theme {
	t, err := New(name, profile, isDark, iconMode)
	if err != nil {
		t, _ = New(Dark, profile, isDark, iconMode)
	}
	return t
}

// Next returns the name of the built-in theme after the current one.
func (t *Theme) Next() string { return NextIn(t.Name, Names()) }

// NextIn returns the name after cur in a cycle of theme names (the first
// one when cur is not in it).
func NextIn(cur string, names []string) string {
	for i, n := range names {
		if n == cur {
			return names[(i+1)%len(names)]
		}
	}
	return names[0]
}

// Colorless reports whether the profile has no colors at all.
func (t *Theme) Colorless() bool {
	return t.Profile != colorprofile.Unknown && t.Profile <= colorprofile.ASCII
}

// LowColor reports whether the profile has at most 16 colors: components
// then rely on attributes (reverse, bold) rather than backgrounds.
func (t *Theme) LowColor() bool {
	return t.Profile != colorprofile.Unknown && t.Profile <= colorprofile.ANSI
}

func (t *Theme) color(s spec) color.Color {
	if _, none := s.val.(lipgloss.NoColor); none {
		return s.val
	}
	switch {
	case t.Profile >= colorprofile.TrueColor || t.Profile == colorprofile.Unknown:
		return s.truecolor()
	case t.Profile == colorprofile.ANSI256:
		return colorprofile.ANSI256.Convert(s.truecolor())
	case t.Profile == colorprofile.ANSI:
		if s.ansi == nil {
			return colorprofile.ANSI.Convert(s.truecolor())
		}
		return s.ansi
	default:
		return lipgloss.NoColor{}
	}
}

func (t *Theme) build(p palette) {
	c := t.color
	t.Fg, t.Muted, t.Faint = c(p.fg), c(p.muted), c(p.faint)
	t.Border, t.BorderFocus, t.Accent = c(p.border), c(p.borderFocus), c(p.accent)
	t.SelBg, t.Surface, t.ProdBg = c(p.selBg), c(p.surface), c(p.prodBg)
	t.Flat = !t.LowColor() && p.canvas.set()
	t.tints = [tintCount]string{}
	if t.Flat {
		for tn, sp := range map[Tint]spec{TintCanvas: p.canvas, TintSunken: p.sunken, TintRaised: p.raised} {
			t.tints[tn] = layerSeq(c(sp), c(p.fg))
		}
		for tn, m := range map[Tint]struct {
			of spec
			by float64
		}{TintCard: {p.fg, .05}, TintWarn: {p.warn, .14}, TintBad: {p.bad, .16}, TintCursor: {p.accent, .2}} {
			if col, ok := blend(m.of, p.canvas, m.by); ok {
				if t.Profile == colorprofile.ANSI256 {
					col = colorprofile.ANSI256.Convert(col)
				}
				t.tints[tn] = layerSeq(col, c(p.fg))
			}
		}
	}

	n := lipgloss.NewStyle
	s := &t.S
	s.Base = n()
	s.Muted = n().Foreground(c(p.muted))
	s.Faint = n().Foreground(c(p.faint))
	s.Accent = n().Foreground(c(p.accent))
	s.Bold = n().Bold(true)
	s.Emphasis = n().Bold(true)
	if p.emphasis.set() {
		s.Emphasis = s.Emphasis.Foreground(c(p.emphasis))
	}
	s.Code = n().Foreground(c(p.code))
	s.Health[render.HealthUnknown] = n()
	s.Health[render.HealthOK] = n().Foreground(c(p.ok))
	s.Health[render.HealthWarn] = n().Foreground(c(p.warn))
	s.Health[render.HealthBad] = n().Foreground(c(p.bad))
	s.Health[render.HealthDone] = n().Foreground(c(p.done))

	s.Header = n().Background(c(p.headerBg)).Foreground(c(p.headerFg))
	s.HeaderLogo = s.Header.Foreground(c(p.accent)).Bold(true)
	s.HeaderKey = s.Header.Foreground(c(p.muted))
	s.HeaderValue = s.Header.Foreground(c(p.headerFg)).Bold(true)
	s.HeaderCrumb = s.Header.Foreground(c(p.accent))
	s.HeaderProd = n().Background(c(p.prodBg)).Foreground(c(p.prodFg))
	s.HeaderProdBold = s.HeaderProd.Bold(true)
	s.BadgeProd = n().Background(c(p.prodFg)).Foreground(c(p.prodBg)).Bold(true)
	s.BadgeReadOnly = n().Background(c(p.warn)).Foreground(c(p.headerBg)).Bold(true)

	s.Border = n().Foreground(c(p.border))
	s.BorderFocus = n().Foreground(c(p.borderFocus))
	s.PanelTitle = n().Foreground(c(p.muted)).Bold(true)
	s.PanelTitleFocus = n().Foreground(c(p.fg)).Bold(true)
	s.TabActive = n().Foreground(c(p.accent)).Bold(true).Underline(true)
	s.TabInactive = n().Foreground(c(p.muted))
	s.TableHeader = n().Foreground(c(p.muted)).Bold(true)
	s.TableHeaderSort = n().Foreground(c(p.accent)).Bold(true)
	s.Selected = n().Background(c(p.selBg)).Foreground(c(p.selFg))
	s.SelectedDim = n().Background(c(p.selBgDim))
	s.Marked = n().Foreground(c(p.accent)).Bold(true)
	s.Grip = n().Foreground(c(p.accent)).Bold(true)
	s.Spark = n().Foreground(c(p.accent))
	s.ChartArea = s.Spark
	if t.Flat {
		if mix, ok := blend(p.accent, p.canvas, 0.6); ok {
			s.ChartArea = n().Foreground(c(spec{val: mix}))
		}
	}

	s.HelpKey = n().Foreground(c(p.accent)).Bold(true)
	s.HelpDesc = n().Foreground(c(p.muted))
	s.HelpSep = n().Foreground(c(p.border))
	s.KeyCap = n().Foreground(c(p.fg)).Bold(true)
	if p.keycap.set() {
		s.KeyCap = s.KeyCap.Background(c(p.keycap))
	}
	s.Pill = n().Background(c(p.accent)).Foreground(c(p.headerBg)).Bold(true)
	s.TabPill = n().Background(c(p.selBg)).Foreground(c(p.selFg)).Bold(true)
	s.Rail = n().Foreground(c(p.accent))

	s.Surface = n().Background(c(p.surface)).Foreground(c(p.surfaceFg))
	s.SurfaceMuted = s.Surface.Foreground(c(p.muted))
	s.SurfaceTitle = s.Surface.Foreground(c(p.fg)).Bold(true)
	s.SurfaceBorder = s.Surface.Foreground(c(p.borderFocus))
	s.Danger = n().Foreground(c(p.bad))
	s.DangerBold = n().Foreground(c(p.bad)).Bold(true)
	s.Match = n().Foreground(c(p.match)).Bold(true)
	s.Badge = n().Foreground(c(p.muted)).Italic(true)
	s.ToastInfo = n().Foreground(c(p.accent))
	s.ToastSuccess = n().Foreground(c(p.ok))
	s.ToastWarn = n().Foreground(c(p.warn))
	s.ToastError = n().Foreground(c(p.bad))

	s.InputPrompt = n().Foreground(c(p.accent)).Bold(true)
	s.InputText = n().Foreground(c(p.fg))
	s.InputPlaceholder = n().Foreground(c(p.faint))
	s.InputCursor = n().Reverse(true)

	s.YAMLKey = n().Foreground(c(p.yKey))
	s.YAMLString = n().Foreground(c(p.yString))
	s.YAMLNumber = n().Foreground(c(p.yNumber))
	s.YAMLBool = n().Foreground(c(p.yBool))
	s.YAMLComment = n().Foreground(c(p.yComment)).Italic(true)
	s.YAMLPunct = n().Foreground(c(p.muted))
	s.DiffAdd = n().Foreground(c(p.ok))
	s.DiffDel = n().Foreground(c(p.bad))
	s.DiffHunk = n().Foreground(c(p.accent))

	for i := range s.LogSource {
		s.LogSource[i] = n().Foreground(c(p.src[i]))
	}
	s.LogSystem = n().Foreground(c(p.muted)).Italic(true)
	s.Severity = [5]lipgloss.Style{
		n().Foreground(c(p.faint)),          // info
		n().Foreground(c(p.muted)),          // low
		n().Foreground(c(p.warn)),           // medium
		n().Foreground(c(p.bad)),            // high
		n().Foreground(c(p.bad)).Bold(true), // critical
	}

	if t.Profile != colorprofile.Unknown && t.Profile <= colorprofile.ANSI {
		// Few or no colors: rely on attributes, which every terminal renders.
		s.Selected = n().Reverse(true)
		s.SelectedDim = n().Underline(true)
		s.HeaderProd = n().Reverse(true).Bold(true)
		s.HeaderProdBold = s.HeaderProd
		s.BadgeProd = n().Bold(true)
		s.BadgeReadOnly = n().Bold(true)
		s.TabActive = n().Bold(true).Underline(true)
		s.TabPill = s.TabActive
		s.KeyCap = n().Bold(true)
		s.Pill = n().Reverse(true).Bold(true)
		s.Muted = s.Muted.Faint(t.Profile <= colorprofile.ASCII)
	}
}

// blend mixes t of color a into color b (both truecolor), for derived
// shades; ok is false when either has no color.
func blend(a, b spec, t float64) (color.Color, bool) {
	ca, cb := a.truecolor(), b.truecolor()
	if _, none := ca.(lipgloss.NoColor); none || ca == nil {
		return nil, false
	}
	if _, none := cb.(lipgloss.NoColor); none || cb == nil {
		return nil, false
	}
	ar, ag, ab, _ := ca.RGBA()
	br, bg, bb, _ := cb.RGBA()
	mix := func(x, y uint32) uint8 { return uint8((t*float64(x) + (1-t)*float64(y)) / 257) }
	return color.RGBA{R: mix(ar, br), G: mix(ag, bg), B: mix(ab, bb), A: 0xff}, true
}

// layerSeq is the SGR sequence of a background layer: its color, and the
// theme's text color, so unstyled text stays readable whatever the
// terminal's own colors ("" for no layer).
func layerSeq(bg, fg color.Color) string {
	if _, none := bg.(lipgloss.NoColor); none || bg == nil {
		return ""
	}
	r := lipgloss.NewStyle().Background(bg).Foreground(fg).Render(" ")
	if i := strings.IndexByte(r, ' '); i > 0 {
		return r[:i]
	}
	return ""
}

// Paint lays a background layer under a block of exactly w columns: every
// line is padded to w and the layer is restored after each reset, so the
// styles inside keep their colors and their own backgrounds (selection).
// Themes without layers return the block unchanged.
func (t *Theme) Paint(block string, w int, tn Tint) string {
	if tn <= TintNone || tn >= tintCount || t.tints[tn] == "" {
		return block
	}
	seq := t.tints[tn]
	lines := strings.Split(block, "\n")
	var b strings.Builder
	b.Grow(len(block) + len(lines)*(len(seq)*2+8))
	for i, l := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(seq)
		l = strings.ReplaceAll(l, "\x1b[m", "\x1b[m"+seq)
		l = strings.ReplaceAll(l, "\x1b[0m", "\x1b[0m"+seq)
		b.WriteString(l)
		if pad := w - ansi.StringWidth(l); pad > 0 {
			b.WriteString(strings.Repeat(" ", pad))
		}
		b.WriteString("\x1b[m")
	}
	return b.String()
}

// HealthStyle returns the style of a health state.
func (t *Theme) HealthStyle(h render.Health) lipgloss.Style {
	if int(h) < 0 || int(h) >= len(t.S.Health) {
		return t.S.Health[render.HealthUnknown]
	}
	return t.S.Health[h]
}

// CellStyle returns the style of a cell from its semantic attributes.
func (t *Theme) CellStyle(h render.Health, a render.Attr) lipgloss.Style {
	st := t.HealthStyle(h)
	if h == render.HealthUnknown {
		switch {
		case a.Has(render.AttrCode):
			st = t.S.Code
		case a.Has(render.AttrMuted):
			st = t.S.Muted
		}
	}
	if a.Has(render.AttrEmphasis) {
		st = st.Bold(true)
	}
	return st
}

// HealthBadge returns the colored glyph of a health state.
func (t *Theme) HealthBadge(h render.Health) string {
	return t.HealthStyle(h).Render(t.Icons.HealthGlyph(h))
}

// LogSourceStyle returns the prefix style of a log source index; negative
// indexes (lines not tied to one container) are muted.
func (t *Theme) LogSourceStyle(i int) lipgloss.Style {
	if i < 0 {
		return t.S.Muted
	}
	return t.S.LogSource[i%len(t.S.LogSource)]
}

// SeverityStyle returns the style of a security severity (0 info … 4 critical).
func (t *Theme) SeverityStyle(sev int) lipgloss.Style {
	if sev < 0 || sev >= len(t.S.Severity) {
		return t.S.Severity[0]
	}
	return t.S.Severity[sev]
}

// Origin is the small badge naming where a contribution comes from ("◇
// argo-helper", "@ argo-helper" in ASCII): "" for built-in contributions,
// which carry no badge (§9.3).
func (t *Theme) Origin(src contrib.Source) string {
	if src.IsBuiltin() {
		return ""
	}
	name := src.PluginName()
	if name == "" {
		name = src.String()
	}
	return t.Icons.Plugin + " " + name
}

// RiskStyle returns the style of a plugin permission risk level (low,
// medium, high, dangerous): dangerous is bold "bad", high "bad", medium
// "warn", low muted. Unknown levels are neutral.
func (t *Theme) RiskStyle(risk string) lipgloss.Style {
	switch risk {
	case "dangerous":
		return t.S.DangerBold
	case "high":
		return t.S.Danger
	case "medium":
		return t.HealthStyle(render.HealthWarn)
	case "low":
		return t.S.Muted
	}
	return t.S.Base
}
