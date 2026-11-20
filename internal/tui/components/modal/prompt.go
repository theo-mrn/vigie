package modal

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/sahilm/fuzzy"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/tui/components/input"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// ParamsMsg is sent when every parameter of an action has been entered.
type ParamsMsg struct {
	Action action.Descriptor
	Target action.Target // Params filled in
}

// pickerRows is the number of choices shown at once.
const pickerRows = 8

// Prompt asks for the parameters of an action, one after the other. It
// may open while the parameters are being resolved (eng.ActionParams:
// defaults and choices from the cluster), showing a spinner, then:
//   - a free-text parameter is an input prefilled with its default;
//   - a parameter with Choices is a picker: a fuzzy filter over the
//     choices, the default preselected, enter picks;
//   - a parameter with a single choice is filled without asking.
type Prompt struct {
	th      *theme.Theme
	desc    action.Descriptor
	params  []action.Param
	target  action.Target
	step    int
	input   input.Model
	err     string
	notice  string // why the static parameters are used
	loading bool
	frame   func() string

	// Picker state (params[step].Choices set).
	matches []choiceMatch
	sel     int
	offset  int
}

type choiceMatch struct {
	idx     int   // index in Choices
	matched []int // byte offsets matched in the choice
}

// NewPrompt builds the dialog over the static parameters of d. The
// target's Params map is copied, then filled.
func NewPrompt(th *theme.Theme, d action.Descriptor, t action.Target) *Prompt {
	p := newPrompt(th, d, t)
	p.params = slices.Clone(d.Params)
	p.load()
	return p
}

// NewResolvingPrompt opens the dialog while the parameters are resolved;
// call Resolved with the result. frame returns the spinner frame.
func NewResolvingPrompt(th *theme.Theme, d action.Descriptor, t action.Target, frame func() string) *Prompt {
	p := newPrompt(th, d, t)
	p.loading, p.frame = true, frame
	return p
}

func newPrompt(th *theme.Theme, d action.Descriptor, t action.Target) *Prompt {
	params := make(map[string]string, len(d.Params))
	for k, v := range t.Params {
		params[k] = v
	}
	t.Params = params
	return &Prompt{th: th, desc: d, target: t}
}

// Loading reports whether the parameters are still being resolved.
func (p *Prompt) Loading() bool { return p.loading }

// Resolved fills the dialog with resolved parameters. On error, or when
// the resolver returns nothing, the static Descriptor.Params are used and
// the dialog says so.
func (p *Prompt) Resolved(params []action.Param, err error) {
	p.loading = false
	if err != nil || len(params) == 0 {
		params = p.desc.Params
		if err != nil {
			p.notice = "Defaults could not be resolved: " + err.Error()
		}
	}
	p.params = slices.Clone(params)
	p.step = 0
	p.skipSingleChoices()
	if p.step < len(p.params) {
		p.load()
	}
}

// Done reports whether every parameter is filled (single choices filled
// automatically); cmd then sends the ParamsMsg.
func (p *Prompt) Done() (tea.Cmd, bool) {
	if p.loading || p.step < len(p.params) {
		return nil, false
	}
	d, t := p.desc, p.target
	return func() tea.Msg { return ParamsMsg{Action: d, Target: t} }, true
}

// skipSingleChoices fills the parameters that have exactly one choice.
func (p *Prompt) skipSingleChoices() {
	for p.step < len(p.params) && len(p.params[p.step].Choices) == 1 {
		p.target.Params[p.params[p.step].Name] = p.params[p.step].Choices[0]
		p.step++
	}
}

func (p *Prompt) current() action.Param { return p.params[p.step] }

func (p *Prompt) picking() bool {
	return !p.loading && p.step < len(p.params) && len(p.current().Choices) > 0
}

func (p *Prompt) load() {
	prm := p.current()
	prompt, placeholder := "› ", ""
	if prm.Optional {
		placeholder = "optional"
	}
	if len(prm.Choices) > 0 {
		prompt, placeholder = "/ ", "type to filter "+strconv.Itoa(len(prm.Choices))+" choices"
	}
	p.input = input.New(p.th, prompt, placeholder)
	p.input.Surface = &p.th.S.Surface
	def := prm.Default
	if v, ok := p.target.Params[prm.Name]; ok {
		def = v
	}
	p.err = ""
	if len(prm.Choices) == 0 {
		p.input.SetValue(def)
		return
	}
	p.refilter()
	if i := slices.Index(prm.Choices, def); i >= 0 {
		p.sel = i
		p.ensureVisible()
	}
}

// refilter matches the filter text against the choices.
func (p *Prompt) refilter() {
	choices := p.current().Choices
	q := strings.TrimSpace(p.input.Value())
	p.matches = p.matches[:0]
	if q == "" {
		for i := range choices {
			p.matches = append(p.matches, choiceMatch{idx: i})
		}
	} else {
		for _, m := range fuzzy.Find(q, choices) {
			p.matches = append(p.matches, choiceMatch{idx: m.Index, matched: m.MatchedIndexes})
		}
	}
	p.sel, p.offset = 0, 0
}

func (p *Prompt) ensureVisible() {
	if p.sel < p.offset {
		p.offset = p.sel
	}
	if p.sel >= p.offset+pickerRows {
		p.offset = p.sel - pickerRows + 1
	}
}

func (p *Prompt) movePick(d int) {
	if len(p.matches) == 0 {
		return
	}
	p.sel = max(0, min(len(p.matches)-1, p.sel+d))
	p.ensureVisible()
}

// next stores a value and moves to the next parameter.
func (p *Prompt) next(v string) (tea.Cmd, bool) {
	p.target.Params[p.current().Name] = v
	p.err = ""
	p.step++
	p.skipSingleChoices()
	if p.step < len(p.params) {
		p.load()
		return nil, false
	}
	return p.Done()
}

// Update implements Modal.
func (p *Prompt) Update(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case tea.PasteMsg:
		if p.loading {
			return nil, false
		}
		if p.input.Update(msg) && p.picking() {
			p.refilter()
		}
	case tea.MouseWheelMsg:
		if p.picking() {
			switch msg.Button {
			case tea.MouseWheelDown:
				p.movePick(1)
			case tea.MouseWheelUp:
				p.movePick(-1)
			}
		}
	case tea.KeyPressMsg:
		switch msg.String() {
		case "esc", "ctrl+c":
			return cancel, true
		}
		if p.loading {
			return nil, false
		}
		if p.picking() {
			return p.updatePicker(msg)
		}
		if msg.String() == "enter" {
			v := strings.TrimSpace(p.input.Value())
			if v == "" && !p.current().Optional {
				p.err = "A value is required."
				return nil, false
			}
			return p.next(v)
		}
		if p.input.Update(msg) {
			p.err = ""
		}
	}
	return nil, false
}

func (p *Prompt) updatePicker(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	switch msg.String() {
	case "enter":
		if len(p.matches) == 0 {
			p.err = "No matching choice."
			return nil, false
		}
		return p.next(p.current().Choices[p.matches[p.sel].idx])
	case "down", "ctrl+n", "ctrl+j", "tab":
		p.movePick(1)
	case "up", "ctrl+p", "ctrl+k", "shift+tab":
		p.movePick(-1)
	case "pgdown":
		p.movePick(pickerRows)
	case "pgup":
		p.movePick(-pickerRows)
	default:
		if p.input.Update(msg) {
			p.err = ""
			p.refilter()
		}
	}
	return nil, false
}

// View implements Modal.
func (p *Prompt) View(maxW, _ int) string {
	th := p.th
	s := &th.S
	w := min(64, maxW-4)
	inner := w - 4
	var lines []string
	what := ""
	if len(p.target.Refs) == 1 {
		r := p.target.Refs[0]
		what = r.Name
		if r.Namespace != "" {
			what = r.Namespace + "/" + r.Name
		}
	} else {
		what = fmt.Sprintf("%d objects", len(p.target.Refs))
	}
	lines = append(lines, on(th, s.SurfaceMuted, strings.ToLower(p.target.Kind.GVK.Kind)+" ")+on(th, s.Bold, what), "")
	if p.loading {
		spin := th.Icons.Spinner[0]
		if p.frame != nil {
			spin = p.frame()
		}
		lines = append(lines, on(th, s.Accent, spin)+on(th, s.SurfaceMuted, " Resolving parameters…"), "",
			keyHints(th, "esc", "cancel"))
		return frame(th, p.desc.Title, s.BorderFocus, lines, w)
	}
	if p.notice != "" {
		lines = append(lines, wrap(th, s.Faint, p.notice, inner)...)
		lines = append(lines, "")
	}
	if p.step >= len(p.params) {
		return frame(th, p.desc.Title, s.BorderFocus, lines, w)
	}
	prm := p.current()
	label := prm.Prompt
	if label == "" {
		label = prm.Name
	}
	if len(p.params) > 1 {
		label = fmt.Sprintf("%s (%d/%d)", label, p.step+1, len(p.params))
	}
	lines = append(lines, on(th, s.Base, label), p.input.View(inner, true))
	if p.picking() {
		lines = append(lines, p.pickerLines(inner)...)
	}
	if p.err != "" {
		lines = append(lines, on(th, s.Danger, p.err))
	}
	lines = append(lines, "")
	if p.picking() {
		hint := keyHints(th, "⏎", "pick", "↑↓", "move", "esc", "cancel")
		count := plural(len(p.matches), "choice")
		if q := strings.TrimSpace(p.input.Value()); q != "" {
			count = fmt.Sprintf("%d/%d", len(p.matches), len(prm.Choices))
		}
		gap := inner - textutil.StyledWidth(hint) - textutil.Width(count)
		lines = append(lines, hint+on(th, s.Surface, strings.Repeat(" ", max(1, gap)))+on(th, s.Faint, count))
	} else {
		lines = append(lines, keyHints(th, "⏎", "continue", "esc", "cancel"))
	}
	return frame(th, p.desc.Title, s.BorderFocus, lines, w)
}

// pickerLines renders the visible choices, the selected one highlighted.
func (p *Prompt) pickerLines(w int) []string {
	th := p.th
	s := &th.S
	prm := p.current()
	if len(p.matches) == 0 {
		return []string{on(th, s.Faint, "  no match")}
	}
	var out []string
	end := min(len(p.matches), p.offset+pickerRows)
	for i := p.offset; i < end; i++ {
		m := p.matches[i]
		choice := textutil.Truncate(prm.Choices[m.idx], w-4, th.Icons.Ellipsis)
		base := s.Surface
		marker := "  "
		if i == p.sel {
			base = s.Selected
			marker = th.Icons.Cursor + " "
		}
		line := s.Accent.Inherit(base).Render(marker) + highlightChoice(choice, m.matched, s.Base.Inherit(base), s.Match.Inherit(base))
		if prm.Default == prm.Choices[m.idx] {
			line += s.Faint.Inherit(base).Render("  default")
		}
		if pad := w - textutil.StyledWidth(line); pad > 0 {
			line += base.Render(strings.Repeat(" ", pad))
		}
		out = append(out, line)
	}
	if more := len(p.matches) - end; more > 0 {
		out = append(out, on(th, s.Faint, fmt.Sprintf("  +%d more", more)))
	}
	return out
}

func highlightChoice(text string, matched []int, base, hl interface{ Render(...string) string }) string {
	if len(matched) == 0 {
		return base.Render(text)
	}
	set := map[int]bool{}
	for _, i := range matched {
		set[i] = true
	}
	var b, seg strings.Builder
	cur := false
	flush := func() {
		if seg.Len() == 0 {
			return
		}
		if cur {
			b.WriteString(hl.Render(seg.String()))
		} else {
			b.WriteString(base.Render(seg.String()))
		}
		seg.Reset()
	}
	for i, r := range text {
		if set[i] != cur {
			flush()
			cur = set[i]
		}
		seg.WriteRune(r)
	}
	flush()
	return b.String()
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.Itoa(n) + " " + word + "s"
}
