package theme

import (
	"os"
	"strings"

	"github.com/theo-mrn/vigie/internal/core/render"
)

// Icon modes accepted by Options.Icons / --no-icons.
const (
	IconsAuto  = "auto"  // Unicode symbols available in every modern font
	IconsNerd  = "nerd"  // Nerd Font glyphs
	IconsASCII = "ascii" // strict ASCII (no Unicode at all)
)

// Box holds the characters used to draw panel borders.
type Box struct {
	TL, TR, BL, BR, H, V string
}

// Icons is the set of symbols used across the UI. Every glyph has the same
// display width (1 cell) in every set, so layouts never depend on the mode.
type Icons struct {
	Mode string
	Logo string
	// Health glyphs, indexed by render.Health. Shapes differ as well as
	// colors, so state never relies on color alone (§2, §6.5).
	Health   [5]string
	Cursor   string // selected row gutter
	Marked   string // multi-selected row
	Sep      string // header context separator
	Crumb    string // breadcrumb separator
	Prod     string // protected context badge
	Lock     string // read-only badge
	Shield   string // security line
	Filter   string
	Search   string
	SortAsc  string
	SortDesc string
	Ellipsis string
	Pending  string // async cell placeholder
	Link     string
	Info     string
	Success  string
	Warn     string
	Error    string
	Spinner  []string
	Box      Box
	Dot      string // help bar separator
	Bar      string // scroll indicator thumb
	Plugin   string
	Check    string   // permission granted (RBAC matrices)
	Absent   string   // permission not granted
	Masked   string   // a hidden secret value
	Follow   string   // logs: following the end
	Pause    string   // logs: paused
	Resize   string   // split being resized
	Spark    []string // sparkline levels, lowest first (1 cell each)
}

// HealthGlyph returns the glyph of a health state.
func (i *Icons) HealthGlyph(h render.Health) string {
	if int(h) < 0 || int(h) >= len(i.Health) {
		return i.Health[render.HealthUnknown]
	}
	return i.Health[h]
}

var unicodeIcons = Icons{
	Mode: IconsAuto, Logo: "⎈",
	Health: [5]string{
		render.HealthUnknown: "·", render.HealthOK: "●", render.HealthWarn: "◐",
		render.HealthBad: "✗", render.HealthDone: "○",
	},
	Cursor: "▌", Marked: "◆", Sep: "▸", Crumb: "›", Prod: "▲", Lock: "◇",
	Shield: "◈", Filter: "/", Search: "⌕", SortAsc: "↑", SortDesc: "↓", Ellipsis: "…",
	Pending: "…", Link: "→", Info: "●", Success: "✓", Warn: "▲", Error: "✗",
	Spinner: []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"},
	Box:     Box{TL: "╭", TR: "╮", BL: "╰", BR: "╯", H: "─", V: "│"},
	Dot:     "·", Bar: "┃", Plugin: "◇",
	Check: "✓", Absent: "·", Masked: "••••••••", Follow: "↓", Pause: "‖", Resize: "↔",
	Spark: []string{"▁", "▂", "▃", "▄", "▅", "▆", "▇", "█"},
}

var nerdIcons = func() Icons {
	i := unicodeIcons
	i.Mode = IconsNerd
	i.Health = [5]string{
		render.HealthUnknown: "", render.HealthOK: "", render.HealthWarn: "",
		render.HealthBad: "", render.HealthDone: "",
	}
	i.Prod = ""
	i.Lock = ""
	i.Shield = ""
	i.Filter = ""
	i.Search = ""
	i.Info = ""
	i.Success = ""
	i.Warn = ""
	i.Error = ""
	i.Link = ""
	i.Plugin = ""
	return i
}()

var asciiIcons = Icons{
	Mode: IconsASCII, Logo: "*",
	Health: [5]string{
		render.HealthUnknown: "?", render.HealthOK: "+", render.HealthWarn: "~",
		render.HealthBad: "x", render.HealthDone: "-",
	},
	Cursor: ">", Marked: "*", Sep: ">", Crumb: "/", Prod: "!", Lock: "#",
	Shield: "#", Filter: "/", Search: "?", SortAsc: "^", SortDesc: "v", Ellipsis: "~",
	Pending: ".", Link: ">", Info: "i", Success: "+", Warn: "!", Error: "x",
	Spinner: []string{"|", "/", "-", "\\"},
	Box:     Box{TL: "+", TR: "+", BL: "+", BR: "+", H: "-", V: "|"},
	Dot:     "|", Bar: "#", Plugin: "@",
	Check: "y", Absent: ".", Masked: "********", Follow: "v", Pause: "=", Resize: "<>",
	Spark: []string{"_", ".", "-", "=", "+", "*", "#", "@"},
}

// NewIcons returns the icon set for a mode. "auto" picks Nerd Font glyphs
// when VIGIE_NERD_FONT=1 (fonts cannot be detected from a terminal) and plain
// Unicode otherwise; a non-UTF-8 locale falls back to ASCII.
func NewIcons(mode string) Icons {
	switch strings.ToLower(mode) {
	case IconsNerd:
		return nerdIcons
	case IconsASCII, "none", "no":
		return asciiIcons
	}
	if os.Getenv("VIGIE_NERD_FONT") == "1" {
		return nerdIcons
	}
	if !utf8Locale() {
		return asciiIcons
	}
	return unicodeIcons
}

func utf8Locale() bool {
	for _, k := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		if v := os.Getenv(k); v != "" {
			v = strings.ToLower(v)
			return strings.Contains(v, "utf-8") || strings.Contains(v, "utf8")
		}
	}
	return true // unset locale: modern terminals are UTF-8
}

// Rail is the thin bar on the edge of a focused flat panel or of the open
// sidebar entry (| in ASCII).
func (i *Icons) Rail() string {
	if i.Mode == IconsASCII {
		return "|"
	}
	return "▏"
}

// RailThick is the open sidebar entry's marker (> in ASCII).
func (i *Icons) RailThick() string {
	if i.Mode == IconsASCII {
		return ">"
	}
	return "▍"
}
