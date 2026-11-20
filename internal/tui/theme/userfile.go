package theme

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"gopkg.in/yaml.v3"
)

// User themes (ARCHITECTURE.md §6.5, §8 "ui.theme: <file>") are YAML files
// mapping semantic roles to colors, on top of a built-in theme:
//
//	name: nord
//	extends: dark          # dark | light | high-contrast (default: dark)
//	colors:
//	  accent: "#88C0D0"    # hex (#RRGGBB or #RGB)
//	  ok: 108              # ANSI 256 index
//	  bad: brightRed       # one of the 16 named ANSI colors
//	  surface: none        # the terminal's default color
//	  warn: { color: "#EBCB8B", ansi: yellow }  # explicit 16-color fallback
//	  logSources: ["#88C0D0", "#B48EAD"]
//
// Roles that are not set keep the value of the extended theme. See
// docs/themes/README.md for the list of roles.

// MaxThemeFileSize bounds a theme file.
const MaxThemeFileSize = 64 << 10

// Custom is a parsed user theme.
type Custom struct {
	Name    string
	Path    string
	Extends string
	p       palette
}

// role describes one semantic color of a theme file.
type role struct {
	name string
	doc  string
	get  func(p *palette) *spec
}

// roles are the keys accepted under "colors", in documentation order.
var roles = []role{
	{"fg", "default text", func(p *palette) *spec { return &p.fg }},
	{"muted", "secondary text: labels, column titles, help descriptions", func(p *palette) *spec { return &p.muted }},
	{"faint", "tertiary text: hints, counters, placeholders", func(p *palette) *spec { return &p.faint }},
	{"emphasis", "emphasized values (bold when unset)", func(p *palette) *spec { return &p.emphasis }},
	{"accent", "titles, keys, links, focus marks", func(p *palette) *spec { return &p.accent }},
	{"code", "literal values: images, IPs, selectors", func(p *palette) *spec { return &p.code }},
	{"border", "panel borders", func(p *palette) *spec { return &p.border }},
	{"borderFocus", "border of the focused panel and of dialogs", func(p *palette) *spec { return &p.borderFocus }},
	{"ok", "healthy: Running, Ready, Bound", func(p *palette) *spec { return &p.ok }},
	{"warn", "transient or degraded: Pending, near a limit", func(p *palette) *spec { return &p.warn }},
	{"bad", "problems: CrashLoopBackOff, Failed, critical findings", func(p *palette) *spec { return &p.bad }},
	{"done", "finished: Completed, Succeeded", func(p *palette) *spec { return &p.done }},
	{"selection", "background of the selected row", func(p *palette) *spec { return &p.selBg }},
	{"selectionFg", "text of the selected row", func(p *palette) *spec { return &p.selFg }},
	{"selectionDim", "background of the selection in unfocused panels and of marked rows", func(p *palette) *spec { return &p.selBgDim }},
	{"header", "background of the header line", func(p *palette) *spec { return &p.headerBg }},
	{"headerFg", "text of the header line", func(p *palette) *spec { return &p.headerFg }},
	{"prodBanner", "header background on protected (production) contexts", func(p *palette) *spec { return &p.prodBg }},
	{"prodBannerFg", "header text on protected contexts", func(p *palette) *spec { return &p.prodFg }},
	{"surface", "background of dialogs, palette and toasts", func(p *palette) *spec { return &p.surface }},
	{"surfaceFg", "text on surfaces", func(p *palette) *spec { return &p.surfaceFg }},
	{"canvas", "background of the main area (flat themes; none keeps the terminal's)", func(p *palette) *spec { return &p.canvas }},
	{"sunken", "background of the header, sidebar and bottom bars", func(p *palette) *spec { return &p.sunken }},
	{"raised", "background of secondary panels: details, dialogs", func(p *palette) *spec { return &p.raised }},
	{"keycap", "background of keys in the help bar", func(p *palette) *spec { return &p.keycap }},
	{"match", "fuzzy-match highlights", func(p *palette) *spec { return &p.match }},
	{"yamlKey", "YAML keys", func(p *palette) *spec { return &p.yKey }},
	{"yamlString", "YAML strings", func(p *palette) *spec { return &p.yString }},
	{"yamlNumber", "YAML numbers", func(p *palette) *spec { return &p.yNumber }},
	{"yamlBool", "YAML booleans and null", func(p *palette) *spec { return &p.yBool }},
	{"yamlComment", "YAML comments", func(p *palette) *spec { return &p.yComment }},
}

// logSourcesRole is the list-valued role of log source prefixes.
const logSourcesRole = "logSources"

// Roles returns the names of the color roles of a theme file, documented
// order, followed by "logSources".
func Roles() []string {
	out := make([]string, 0, len(roles)+1)
	for _, r := range roles {
		out = append(out, r.name)
	}
	return append(out, logSourcesRole)
}

// RoleDoc returns the description of a role ("" when unknown).
func RoleDoc(name string) string {
	for _, r := range roles {
		if r.name == name {
			return r.doc
		}
	}
	if name == logSourcesRole {
		return "1 to 6 distinct colors for log source prefixes (no health meaning)"
	}
	return ""
}

// IsFile reports whether a ui.theme value names a theme file rather than a
// built-in theme.
func IsFile(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" || n == Auto {
		return false
	}
	if _, ok := palettes[n]; ok {
		return false
	}
	return strings.ContainsAny(name, `/\`) || strings.HasSuffix(n, ".yaml") || strings.HasSuffix(n, ".yml")
}

// LoadFile reads and validates a theme file.
func LoadFile(path string) (*Custom, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("theme %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, MaxThemeFileSize+1))
	if err != nil {
		return nil, fmt.Errorf("theme %s: %w", path, err)
	}
	if len(data) > MaxThemeFileSize {
		return nil, fmt.Errorf("theme %s: larger than %d KiB", path, MaxThemeFileSize>>10)
	}
	return ParseCustom(data, path)
}

// ParseCustom parses a theme file's content; path names it in errors and
// gives its default name.
func ParseCustom(data []byte, path string) (*Custom, error) {
	base := filepath.Base(path)
	c := &Custom{Path: path, Extends: Dark, Name: strings.TrimSuffix(strings.TrimSuffix(base, ".yaml"), ".yml")}
	var errs themeErrors
	errs.file = base
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("theme %s: %w", base, err)
	}
	if len(doc.Content) == 0 {
		return nil, fmt.Errorf("theme %s: empty file", base)
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("theme %s:%d: the file must be a mapping (name, extends, colors)", base, root.Line)
	}
	var colors *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		switch k.Value {
		case "name":
			if v.Kind != yaml.ScalarNode || strings.TrimSpace(v.Value) == "" {
				errs.add(v, "name", "must be a non-empty string")
				continue
			}
			c.Name = strings.TrimSpace(v.Value)
		case "extends":
			ext := strings.ToLower(strings.TrimSpace(v.Value))
			if _, ok := palettes[ext]; !ok || v.Kind != yaml.ScalarNode {
				errs.add(v, "extends", fmt.Sprintf("must be one of %s, not %q", strings.Join(Names(), ", "), v.Value))
				continue
			}
			c.Extends = ext
		case "colors":
			if v.Kind != yaml.MappingNode {
				errs.add(v, "colors", "must be a mapping of role: color")
				continue
			}
			colors = v
		default:
			errs.add(k, k.Value, "unknown key"+suggest(k.Value, []string{"name", "extends", "colors"}))
		}
	}
	c.p = palettes[c.Extends]
	if colors != nil {
		parseColors(colors, &c.p, &errs)
	}
	if c.Name == Auto || isBuiltinName(c.Name) {
		c.Name += " (custom)"
	}
	if err := errs.err(); err != nil {
		return nil, err
	}
	return c, nil
}

func isBuiltinName(n string) bool { _, ok := palettes[strings.ToLower(n)]; return ok }

func parseColors(n *yaml.Node, p *palette, errs *themeErrors) {
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		key := "colors." + k.Value
		if k.Value == logSourcesRole {
			if v.Kind != yaml.SequenceNode || len(v.Content) == 0 || len(v.Content) > len(p.src) {
				errs.add(v, key, fmt.Sprintf("must be a list of 1 to %d colors", len(p.src)))
				continue
			}
			for j, item := range v.Content {
				s, err := parseSpec(item)
				if err != nil {
					errs.add(item, fmt.Sprintf("%s[%d]", key, j), err.Error())
					continue
				}
				p.src[j] = s
			}
			// Fewer colors than slots: cycle them.
			for j := len(v.Content); j < len(p.src); j++ {
				p.src[j] = p.src[j%len(v.Content)]
			}
			continue
		}
		r, ok := findRole(k.Value)
		if !ok {
			errs.add(k, key, "unknown role"+suggest(k.Value, Roles()))
			continue
		}
		s, err := parseSpec(v)
		if err != nil {
			errs.add(v, key, err.Error())
			continue
		}
		*r.get(p) = s
	}
}

func findRole(name string) (role, bool) {
	for _, r := range roles {
		if r.name == name {
			return r, true
		}
	}
	return role{}, false
}

// ansiNames are the 16 named ANSI colors (lower case, without separators).
var ansiNames = map[string]int{
	"black": 0, "red": 1, "green": 2, "yellow": 3, "blue": 4, "magenta": 5, "cyan": 6, "white": 7,
	"brightblack": 8, "gray": 8, "grey": 8, "brightred": 9, "brightgreen": 10, "brightyellow": 11,
	"brightblue": 12, "brightmagenta": 13, "brightcyan": 14, "brightwhite": 15,
}

// parseSpec reads a color: a scalar, or {color: <scalar>, ansi: <named or 0-15>}.
func parseSpec(n *yaml.Node) (spec, error) {
	if n.Kind == yaml.MappingNode {
		var s spec
		var ansiNode *yaml.Node
		for i := 0; i+1 < len(n.Content); i += 2 {
			switch n.Content[i].Value {
			case "color":
				v, err := parseColor(n.Content[i+1].Value)
				if err != nil {
					return spec{}, err
				}
				s = v
			case "ansi":
				ansiNode = n.Content[i+1]
			default:
				return spec{}, fmt.Errorf("unknown key %q (want color and ansi)", n.Content[i].Value)
			}
		}
		if !s.set() {
			return spec{}, errors.New("missing color")
		}
		if ansiNode != nil {
			v, err := parseColor(ansiNode.Value)
			if err != nil {
				return spec{}, fmt.Errorf("ansi: %w", err)
			}
			if _, basic := v.val.(colorBasic); !basic {
				return spec{}, errors.New("ansi: must be one of the 16 named colors or an index 0-15")
			}
			s.ansi = v.val
		}
		return s, nil
	}
	if n.Kind != yaml.ScalarNode {
		return spec{}, errors.New("must be a color: \"#RRGGBB\", an ANSI index 0-255 or a color name")
	}
	return parseColor(n.Value)
}

type colorBasic = ansi.BasicColor

func parseColor(v string) (spec, error) {
	v = strings.TrimSpace(v)
	low := strings.ToLower(strings.NewReplacer("-", "", "_", "", " ", "").Replace(v))
	switch {
	case v == "":
		return spec{}, errors.New("empty color")
	case strings.HasPrefix(v, "#"):
		if !validHex(v) {
			return spec{}, fmt.Errorf("invalid hex color %q (want #RRGGBB or #RGB)", v)
		}
		return spec{hex: v, ansi: colorprofile.ANSI.Convert(lipgloss.Color(v))}, nil
	case low == "none" || low == "default":
		return spec{val: lipgloss.NoColor{}, ansi: lipgloss.NoColor{}}, nil
	}
	if i, ok := ansiNames[low]; ok {
		c := lipgloss.Color(strconv.Itoa(i)) // a BasicColor
		return spec{val: c, ansi: c}, nil
	}
	i, err := strconv.Atoi(v)
	if err != nil {
		return spec{}, fmt.Errorf("unknown color %q (want \"#RRGGBB\", an ANSI index 0-255 or a name like brightBlue)", v)
	}
	if i < 0 || i > 255 {
		return spec{}, fmt.Errorf("ANSI index %d out of range 0-255", i)
	}
	c := lipgloss.Color(v) // BasicColor below 16, IndexedColor above
	a := c
	if i >= 16 {
		a = colorprofile.ANSI.Convert(c)
	}
	return spec{val: c, ansi: a}, nil
}

func validHex(v string) bool {
	if len(v) != 7 && len(v) != 4 {
		return false
	}
	for _, r := range v[1:] {
		if !strings.ContainsRune("0123456789abcdefABCDEF", r) {
			return false
		}
	}
	return true
}

// suggest returns " (did you mean x?)" for the closest name, if close.
func suggest(name string, names []string) string {
	best, bestD := "", 4
	low := strings.ToLower(name)
	for _, n := range names {
		if d := levenshtein(low, strings.ToLower(n)); d < bestD {
			best, bestD = n, d
		}
	}
	if best == "" {
		return ""
	}
	return fmt.Sprintf(" (did you mean %s?)", best)
}

func levenshtein(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

// themeErrors collects every problem of a file, with its line.
type themeErrors struct {
	file string
	list []string
}

func (e *themeErrors) add(n *yaml.Node, key, msg string) {
	e.list = append(e.list, fmt.Sprintf("%s:%d: %s: %s", e.file, n.Line, key, msg))
}

func (e *themeErrors) err() error {
	if len(e.list) == 0 {
		return nil
	}
	sort.SliceStable(e.list, func(i, j int) bool { return lineOf(e.list[i]) < lineOf(e.list[j]) })
	return fmt.Errorf("theme %s", strings.Join(e.list, "; "))
}

func lineOf(s string) int {
	parts := strings.SplitN(s, ":", 3)
	if len(parts) < 2 {
		return 0
	}
	n, _ := strconv.Atoi(parts[1])
	return n
}

// NewCustom resolves a user theme for a color profile.
func NewCustom(c *Custom, profile colorprofile.Profile, iconMode string) *Theme {
	t := &Theme{Name: c.Name, Dark: c.Extends != Light, Custom: true, Profile: profile, Icons: NewIcons(iconMode)}
	t.build(c.p)
	return t
}
