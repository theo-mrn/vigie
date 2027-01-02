// Package keys holds Vigie's keymap: the default bindings of
// ARCHITECTURE.md §6.6, user overrides by action name, and the key hints of
// engine actions (action.Descriptor.Key), which the keymap may override too.
package keys

import (
	"fmt"
	"sort"
	"strings"

	"charm.land/bubbles/v2/key"

	"github.com/theo-mrn/vigie/internal/core/action"
)

// Binding names, as used in the config file (keys: {delete: ["d"]}).
const (
	Palette     = "palette"
	Command     = "command"
	Filter      = "filter"
	Up          = "up"
	Down        = "down"
	Top         = "top"
	Bottom      = "bottom"
	PageDown    = "pageDown"
	PageUp      = "pageUp"
	Enter       = "enter"
	Back        = "back"
	NextPanel   = "nextPanel"
	Collapse    = "collapse"
	Fullscreen  = "fullscreen"
	YAML        = "yaml"
	Logs        = "logs"
	Security    = "security"
	Namespace   = "namespace"
	Context     = "context"
	Wide        = "wide"
	Help        = "help"
	Quit        = "quit"
	Problems    = "problems"
	Find        = "find"
	Apps        = "apps"
	Mark        = "mark"
	SortNext    = "sortNext"
	SortPrev    = "sortPrev"
	SortReverse = "sortReverse"
	PrevTab     = "prevTab"
	NextTab     = "nextTab"
	ClearMarks  = "clearMarks"

	// Panels: resize the split between the list and the details.
	SplitShrink = "splitShrink"
	SplitGrow   = "splitGrow"
	SplitReset  = "splitReset"
	SplitToggle = "splitToggle"

	// Logs view.
	LogPause      = "logPause"
	LogFilter     = "logFilter"
	LogNext       = "logNext"
	LogPrev       = "logPrev"
	LogTimestamps = "logTimestamps"
	LogWrap       = "logWrap"
	LogPrevious   = "logPrevious"
	LogPrefix     = "logPrefix"
	LogCopy       = "logCopy"
	LogEvents     = "logEvents"
	LogExport     = "logExport"

	// Security, secrets, port-forwards.
	Reveal = "reveal"
	Scan   = "scan"
	Stop   = "stop"
)

// Group is a titled set of bindings for the full help overlay.
type Group struct {
	Title    string
	Bindings []key.Binding
}

// KeyMap is the set of bindings of the UI. Fields are bubbles key.Bindings,
// matched with key.Matches.
type KeyMap struct {
	Palette, Command, Filter                          key.Binding
	Up, Down, Top, Bottom, PageDown, PageUp           key.Binding
	Enter, Back, NextPanel, Collapse, Fullscreen      key.Binding
	YAML, Logs, Security                              key.Binding
	Namespace, Context, Wide, Help, Quit              key.Binding
	Problems                                          key.Binding
	Find, Apps                                        key.Binding
	Mark, ClearMarks, SortNext, SortPrev, SortReverse key.Binding
	PrevTab, NextTab                                  key.Binding
	SplitShrink, SplitGrow, SplitReset, SplitToggle   key.Binding

	LogPause, LogFilter, LogNext, LogPrev                   key.Binding
	LogTimestamps, LogWrap, LogPrevious, LogPrefix, LogCopy key.Binding
	LogEvents, LogExport                                    key.Binding
	Reveal, Scan, Stop                                      key.Binding

	// actionOverrides maps an action ID ("pod.delete") or verb ("delete")
	// to the keys that trigger it.
	actionOverrides map[string][]string
	ascii           bool
}

// Default returns the keymap of ARCHITECTURE.md §6.6.
func Default() *KeyMap {
	b := func(help string, keys ...string) key.Binding {
		return key.NewBinding(key.WithKeys(keys...), key.WithHelp(keys[0], help))
	}
	km := &KeyMap{
		Palette:     b("palette", "ctrl+k"),
		Command:     b("command", ":"),
		Filter:      b("filter", "/"),
		Up:          b("up", "k", "up"),
		Down:        b("down", "j", "down"),
		Top:         b("top", "g", "home"),
		Bottom:      b("bottom", "G", "end"),
		PageDown:    b("page down", "ctrl+d", "pgdown"),
		PageUp:      b("page up", "ctrl+u", "pgup"),
		Enter:       b("open", "enter"),
		Back:        b("back", "esc"),
		NextPanel:   b("switch panel", "tab"),
		Collapse:    b("toggle details", "z"),
		Fullscreen:  b("fullscreen", "f"),
		YAML:        b("yaml", "y"),
		Logs:        b("logs", "l"),
		Security:    b("security", "!"),
		Namespace:   b("namespace", "n"),
		Context:     b("context", "c"),
		Wide:        b("wide", "w"),
		Help:        b("help", "?"),
		Quit:        b("quit", "q", "ctrl+c"),
		Problems:    b("problems", "P"),
		Find:        b("find", "ctrl+f"),
		Apps:        b("apps", "a"),
		Mark:        b("mark", "space"),
		ClearMarks:  b("clear marks", "ctrl+space"),
		SortNext:    b("sort column", "shift+right", ">"),
		SortPrev:    b("sort column", "shift+left", "<"),
		SortReverse: b("reverse sort", "o"),
		PrevTab:     b("prev tab", "[", "shift+tab"),
		NextTab:     b("next tab", "]"),
		SplitShrink: b("shrink list", "H", "alt+left", "alt+up"),
		SplitGrow:   b("grow list", "L", "alt+right", "alt+down"),
		SplitReset:  b("reset split", "="),
		SplitToggle: b("stack / side by side", "|"),

		LogPause:      b("pause", "space"),
		LogFilter:     b("regex filter", "&"),
		LogNext:       b("next match", "n"),
		LogPrev:       b("prev match", "N"),
		LogTimestamps: b("timestamps", "t"),
		LogWrap:       b("wrap", "w"),
		LogPrevious:   b("previous", "p"),
		LogPrefix:     b("prefixes", "s"),
		LogCopy:       b("copy lines", "c"),
		LogEvents:     b("events", "e"),
		LogExport:     b("export", "E"),
		Reveal:        b("reveal", "R"),
		Scan:          b("scan images", "i"),
		Stop:          b("stop", "x", "d"),
	}
	km.relabel()
	return km
}

// SetASCII makes key labels use plain words ("enter", "ctrl+k") instead of
// symbols ("⏎", "^K"), for terminals without Unicode.
func (km *KeyMap) SetASCII(v bool) {
	km.ascii = v
	km.relabel()
}

func (km *KeyMap) named() map[string]*key.Binding {
	return map[string]*key.Binding{
		Palette: &km.Palette, Command: &km.Command, Filter: &km.Filter,
		Up: &km.Up, Down: &km.Down, Top: &km.Top, Bottom: &km.Bottom,
		PageDown: &km.PageDown, PageUp: &km.PageUp, Enter: &km.Enter, Back: &km.Back,
		NextPanel: &km.NextPanel, Collapse: &km.Collapse, Fullscreen: &km.Fullscreen,
		YAML: &km.YAML, Logs: &km.Logs, Security: &km.Security,
		Namespace: &km.Namespace, Context: &km.Context, Wide: &km.Wide,
		Help: &km.Help, Quit: &km.Quit, Problems: &km.Problems, Find: &km.Find, Apps: &km.Apps, Mark: &km.Mark, ClearMarks: &km.ClearMarks,
		SortNext: &km.SortNext, SortPrev: &km.SortPrev, SortReverse: &km.SortReverse,
		PrevTab: &km.PrevTab, NextTab: &km.NextTab,
		SplitShrink: &km.SplitShrink, SplitGrow: &km.SplitGrow, SplitReset: &km.SplitReset, SplitToggle: &km.SplitToggle,
		LogPause: &km.LogPause, LogFilter: &km.LogFilter, LogNext: &km.LogNext, LogPrev: &km.LogPrev,
		LogTimestamps: &km.LogTimestamps, LogWrap: &km.LogWrap, LogPrevious: &km.LogPrevious,
		LogPrefix: &km.LogPrefix, LogCopy: &km.LogCopy, LogEvents: &km.LogEvents, LogExport: &km.LogExport,
		Reveal: &km.Reveal, Scan: &km.Scan, Stop: &km.Stop,
	}
}

// Names returns every built-in binding name, sorted.
func Names() []string {
	m := Default().named()
	out := make([]string, 0, len(m))
	for n := range m {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Apply applies user overrides. A name that is not a built-in binding is an
// action ID ("pod.delete"), an action verb ("delete", matching every
// "*.delete" action) or a global command ID ("theme.cycle"). An empty key
// list unbinds. Ctrl+C always quits. Invalid keys are skipped and reported
// in the returned error; every valid override is applied.
func (km *KeyMap) Apply(overrides map[string][]string) error {
	named := km.named()
	var errs []string
	names := make([]string, 0, len(overrides))
	for n := range overrides {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		ks := overrides[name]
		clean := make([]string, 0, len(ks))
		for _, k := range ks {
			nk := normalize(k)
			if nk == "" {
				continue
			}
			if !ValidKey(nk) {
				errs = append(errs, fmt.Sprintf("%s: invalid key %q", name, k))
				continue
			}
			if !contains(clean, nk) {
				clean = append(clean, nk)
			}
		}
		if b, ok := named[name]; ok {
			if name == Quit && !contains(clean, "ctrl+c") {
				clean = append(clean, "ctrl+c")
			}
			if len(clean) == 0 {
				b.Unbind()
				continue
			}
			b.SetKeys(clean...)
			b.SetEnabled(true)
			continue
		}
		if strings.TrimSpace(name) == "" {
			errs = append(errs, "empty binding name")
			continue
		}
		if km.actionOverrides == nil {
			km.actionOverrides = map[string][]string{}
		}
		km.actionOverrides[name] = clean
	}
	km.relabel()
	if len(errs) > 0 {
		return fmt.Errorf("keys: %s", strings.Join(errs, "; "))
	}
	return nil
}

// Bound reports whether a key belongs to a built-in binding: contributed
// command keys never shadow them.
func (km *KeyMap) Bound(k string) bool {
	for _, b := range km.named() {
		if b.Enabled() && contains(b.Keys(), k) {
			return true
		}
	}
	return false
}

// ActionKeys returns the keys that trigger an action: an override by action
// ID, else by verb (the part after the last '.'), else Descriptor.Key.
func (km *KeyMap) ActionKeys(d action.Descriptor) []string {
	if ks, ok := km.actionOverrides[d.ID]; ok {
		return ks
	}
	if i := strings.LastIndexByte(d.ID, '.'); i >= 0 {
		if ks, ok := km.actionOverrides[d.ID[i+1:]]; ok {
			return ks
		}
	}
	if d.Key == "" {
		return nil
	}
	return []string{normalize(d.Key)}
}

// ActionBinding returns a key.Binding for an action (help text = title).
func (km *KeyMap) ActionBinding(d action.Descriptor) key.Binding {
	ks := km.ActionKeys(d)
	if len(ks) == 0 {
		return key.NewBinding(key.WithDisabled())
	}
	return key.NewBinding(key.WithKeys(ks...), key.WithHelp(km.Label(ks[0]), strings.ToLower(d.Title)))
}

// MatchAction returns the first action whose keys match a key press.
func (km *KeyMap) MatchAction(k fmt.Stringer, ds []action.Descriptor) (action.Descriptor, bool) {
	s := k.String()
	for _, d := range ds {
		if contains(km.ActionKeys(d), s) {
			return d, true
		}
	}
	return action.Descriptor{}, false
}

// Groups returns the bindings grouped for the full help overlay.
func (km *KeyMap) Groups() []Group {
	return []Group{
		{Title: "Navigation", Bindings: []key.Binding{km.Up, km.Down, km.Top, km.Bottom, km.PageDown, km.PageUp, km.Enter, km.Back}},
		{Title: "List", Bindings: []key.Binding{km.Filter, km.Mark, km.ClearMarks, km.SortNext, km.SortPrev, km.SortReverse, km.Wide}},
		{Title: "Panels", Bindings: []key.Binding{
			km.NextPanel, km.Collapse, km.Fullscreen, km.PrevTab, km.NextTab, km.YAML, km.Logs, km.Security,
			km.SplitShrink, km.SplitGrow, km.SplitReset, km.SplitToggle,
		}},
		{Title: "Global", Bindings: []key.Binding{km.Palette, km.Command, km.Find, km.Namespace, km.Context, km.Problems, km.Apps, km.Help, km.Quit}},
		{Title: "Logs", Bindings: []key.Binding{
			withHelp(km.Filter, "search"), km.LogNext, km.LogPrev, km.LogFilter, km.LogPause,
			withHelp(km.Bottom, "follow"), km.LogPrevious, km.LogTimestamps, km.LogWrap, km.LogPrefix, km.LogCopy,
			km.LogEvents, km.LogExport,
		}},
		{Title: "Security", Bindings: []key.Binding{
			withHelp(km.Security, "security of selection"), km.Scan, withHelp(km.Reveal, "reveal secret key"), withHelp(km.Stop, "stop port-forward"),
		}},
	}
}

// withHelp returns a copy of b with another description.
func withHelp(b key.Binding, desc string) key.Binding {
	b.SetHelp(b.Help().Key, desc)
	return b
}

// Listed reports whether an action belongs in menus (help bar, palette,
// help overlay): internal steps ("internal.resource.edit-apply", only
// reached through Result.Next) are hidden, as are key-less "-apply" steps.
func Listed(d action.Descriptor) bool {
	if strings.HasPrefix(d.ID, "internal.") {
		return false
	}
	return d.Key != "" || !strings.HasSuffix(d.ID, "-apply")
}

// Label formats a key for display ("ctrl+k" → "^K", "enter" → "⏎").
func (km *KeyMap) Label(k string) string {
	if km.ascii {
		return k
	}
	switch k {
	case "enter":
		return "⏎"
	case "esc":
		return "esc"
	case "space":
		return "space"
	case "up":
		return "↑"
	case "down":
		return "↓"
	case "left":
		return "←"
	case "right":
		return "→"
	case "shift+right":
		return "⇧→"
	case "shift+left":
		return "⇧←"
	case "shift+tab":
		return "⇧tab"
	case "alt+left":
		return "⌥←"
	case "alt+right":
		return "⌥→"
	case "alt+up":
		return "⌥↑"
	case "alt+down":
		return "⌥↓"
	}
	if rest, ok := strings.CutPrefix(k, "ctrl+"); ok && len(rest) == 1 {
		return "^" + strings.ToUpper(rest)
	}
	return k
}

// relabel refreshes help keys after overrides so the help shows real keys.
func (km *KeyMap) relabel() {
	for _, b := range km.named() {
		ks := b.Keys()
		if len(ks) == 0 {
			continue
		}
		b.SetHelp(km.Label(ks[0]), b.Help().Desc)
	}
}

// normalize accepts the spellings users write in config files and returns
// the key as Bubble Tea spells it ("Ctrl+K" → "ctrl+k", "^o" → "ctrl+o",
// "shift+h" → "H", "PageUp" → "pgup", "alt+shift+x" → "alt+X").
func normalize(k string) string {
	if k == " " {
		return "space"
	}
	k = strings.TrimSpace(k)
	if len([]rune(k)) <= 1 {
		return k // case matters for single keys: "s" ≠ "S"
	}
	if rest, ok := strings.CutPrefix(k, "^"); ok && len([]rune(rest)) == 1 {
		return "ctrl+" + strings.ToLower(rest)
	}
	var parts []string
	base := ""
	if strings.HasSuffix(k, "++") { // "ctrl++"
		parts, base = strings.Split(strings.TrimSuffix(k, "++"), "+"), "+"
	} else {
		parts = strings.Split(k, "+")
		base, parts = parts[len(parts)-1], parts[:len(parts)-1]
	}
	mods := map[string]bool{}
	for _, p := range parts {
		mods[strings.ToLower(strings.TrimSpace(p))] = true
	}
	if len([]rune(base)) == 1 {
		switch {
		case mods["shift"] && !mods["ctrl"]:
			delete(mods, "shift") // the terminal sends the upper-case letter
			base = strings.ToUpper(base)
		case mods["ctrl"]:
			base = strings.ToLower(base)
		}
	} else {
		base = strings.ToLower(base)
		if alias, ok := keyAliases[base]; ok {
			base = alias
		}
	}
	var b strings.Builder
	for _, m := range modifierOrder {
		if mods[m] {
			b.WriteString(m + "+")
			delete(mods, m)
		}
	}
	for m := range mods { // unknown modifiers: kept, ValidKey rejects them
		b.WriteString(m + "+")
	}
	b.WriteString(base)
	return b.String()
}

// modifierOrder is the order Bubble Tea writes modifiers in.
var modifierOrder = []string{"ctrl", "alt", "shift", "meta", "hyper", "super"}

var keyAliases = map[string]string{
	"return": "enter", "escape": "esc", "pageup": "pgup", "pagedown": "pgdown",
	"del": "delete", "ins": "insert", " ": "space",
}

// namedKeys are the multi-letter key names Bubble Tea reports.
var namedKeys = map[string]bool{
	"enter": true, "esc": true, "tab": true, "space": true, "backspace": true, "delete": true,
	"insert": true, "home": true, "end": true, "pgup": true, "pgdown": true,
	"up": true, "down": true, "left": true, "right": true,
}

// ValidKey reports whether a normalized key is one Bubble Tea can report:
// modifiers then a single character, a named key or a function key.
func ValidKey(k string) bool {
	if k == "" {
		return false
	}
	if len([]rune(k)) == 1 {
		return true
	}
	base := k
	if strings.HasSuffix(k, "++") {
		base = "+"
		k = strings.TrimSuffix(k, "++")
	} else if i := strings.LastIndexByte(k, '+'); i >= 0 {
		base = k[i+1:]
		k = k[:i]
	} else {
		k = ""
	}
	if k != "" {
		for _, m := range strings.Split(k, "+") {
			if !contains(modifierOrder, m) {
				return false
			}
		}
	}
	if len([]rune(base)) == 1 || namedKeys[base] {
		return true
	}
	if n, ok := strings.CutPrefix(base, "f"); ok {
		v := 0
		if _, err := fmt.Sscanf(n, "%d", &v); err == nil && v >= 1 && v <= 63 && fmt.Sprint(v) == n {
			return true
		}
	}
	return false
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}
