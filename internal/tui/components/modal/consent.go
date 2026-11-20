package modal

import (
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/tui/components/input"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// ConsentMsg is the answer of the consent screen: OK means the user
// approved the plugin's current permissions (eng.GrantPlugin).
type ConsentMsg struct {
	Name string
	OK   bool
}

// Risks are the permission risk levels, most dangerous first.
var Risks = []string{"dangerous", "high", "medium", "low"}

// RiskExplanation is the plain-language meaning of a risk level (§9.5).
func RiskExplanation(risk string) string {
	switch risk {
	case "dangerous":
		return "can act beyond what Vigie checks, or run code in your pods"
	case "high":
		return "can change the cluster or reach the network"
	case "medium":
		return "can read sensitive data or use your clipboard"
	case "low":
		return "reads ordinary data and talks to you"
	}
	return "unknown risk"
}

// GroupPermissions groups permissions by risk level (Risks order; unknown
// levels last).
func GroupPermissions(ps []engine.PluginPermission) [][]engine.PluginPermission {
	out := make([][]engine.PluginPermission, len(Risks)+1)
	for _, p := range ps {
		i := slices.Index(Risks, p.Risk)
		if i < 0 {
			i = len(Risks)
		}
		out[i] = append(out[i], p)
	}
	return out
}

// Sandboxed reports whether a plugin tier enforces its permissions (WASM):
// command and rpc plugins run as the user's processes (§9.5 honesty).
func Sandboxed(tier string) bool { return tier == "wasm" }

// Consent is the consent screen of a plugin (§9.5): its permissions
// grouped by risk with plain-language summaries, who signed it (or a clear
// warning when nobody did), what isolation it really has, and the new
// permissions since the last approval. Unsigned plugins and dangerous
// permissions need the plugin's name typed to approve.
type Consent struct {
	th      *theme.Theme
	info    engine.PluginInfo
	strong  bool
	update  bool // some permissions were granted before: mark the new ones
	input   input.Model
	focusOK bool
	err     string
	off     int
	bodyH   int
	total   int
}

// NewConsent builds the consent screen for a plugin.
func NewConsent(th *theme.Theme, info engine.PluginInfo) *Consent {
	c := &Consent{th: th, info: info, focusOK: true}
	for _, p := range info.Permissions {
		if p.Risk == "dangerous" {
			c.strong = true
		}
		if p.Granted {
			c.update = true
		}
	}
	if !info.Signed {
		c.strong = true
	}
	c.input = input.New(th, "› ", "")
	c.input.Surface = &th.S.Surface
	return c
}

// Strong reports whether approving needs the plugin's name typed.
func (c *Consent) Strong() bool { return c.strong }

// Name is the plugin under review.
func (c *Consent) Name() string { return c.info.Name }

func (c *Consent) reply(ok bool) tea.Cmd {
	name := c.info.Name
	return func() tea.Msg { return ConsentMsg{Name: name, OK: ok} }
}

func (c *Consent) scroll(n int) {
	c.off = max(0, min(c.off+n, c.total-c.bodyH))
}

// Update implements Modal.
func (c *Consent) Update(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case tea.MouseWheelMsg:
		switch msg.Button {
		case tea.MouseWheelDown:
			c.scroll(3)
		case tea.MouseWheelUp:
			c.scroll(-3)
		}
	case tea.PasteMsg:
		if c.strong {
			c.input.Update(msg)
		}
	case tea.KeyPressMsg:
		k := msg.String()
		switch k {
		case "esc", "ctrl+c":
			return c.reply(false), true
		case "down", "ctrl+n":
			c.scroll(1)
			return nil, false
		case "up", "ctrl+p":
			c.scroll(-1)
			return nil, false
		case "pgdown", "ctrl+d":
			c.scroll(max(1, c.bodyH-1))
			return nil, false
		case "pgup", "ctrl+u":
			c.scroll(-max(1, c.bodyH-1))
			return nil, false
		}
		if c.strong {
			if k == "enter" {
				if strings.TrimSpace(c.input.Value()) == c.info.Name {
					return c.reply(true), true
				}
				c.err = "The name does not match: type it exactly to approve."
				return nil, false
			}
			if c.input.Update(msg) {
				c.err = ""
			}
			return nil, false
		}
		switch k {
		case "y", "Y":
			return c.reply(true), true
		case "n", "N", "q":
			return c.reply(false), true
		case "j":
			c.scroll(1)
		case "k":
			c.scroll(-1)
		case "left", "right", "tab", "shift+tab", "h", "l":
			c.focusOK = !c.focusOK
		case "enter", "space":
			return c.reply(c.focusOK), true
		}
	}
	return nil, false
}

// body is the scrollable part of the screen.
func (c *Consent) body(inner int) []string {
	th := c.th
	s := &th.S
	ic := th.Icons
	in := c.info
	var lines []string
	blank := ""
	if in.Description != "" {
		lines = append(lines, wrap(th, s.Base, in.Description, inner)...)
	}
	meta := in.Tier + " plugin"
	if in.Dev {
		meta += " " + ic.Dot + " installed for development (--dev)"
	}
	lines = append(lines, on(th, s.SurfaceMuted, meta), blank)

	// Who published it.
	if in.Signed {
		who := in.SignedBy
		if who == "" {
			who = "a verified publisher"
		}
		lines = append(lines, on(th, th.HealthStyle(render.HealthOK).Bold(true), ic.Success+" Signed")+on(th, s.Base, " by "+who))
		lines = append(lines, wrap(th, s.SurfaceMuted, "  The signature was verified against the publisher's identity when the plugin was installed.", inner)...)
	} else {
		lines = append(lines, on(th, s.DangerBold, ic.Warn+" Unsigned plugin"))
		lines = append(lines, wrapIndent(th, s.Base, "Vigie cannot verify who published "+in.Name+", nor that it was not modified since. Approve it only if you know where it comes from.", inner, "  ")...)
	}
	lines = append(lines, blank)

	// What isolation it really has.
	if Sandboxed(in.Tier) {
		lines = append(lines, on(th, s.Accent, ic.Shield+" Sandboxed"))
		lines = append(lines, wrapIndent(th, s.Base, "It runs in a WebAssembly sandbox: Vigie enforces the permissions below.", inner, "  ")...)
	} else {
		lines = append(lines, on(th, th.HealthStyle(render.HealthWarn).Bold(true), ic.Shield+" Not sandboxed"))
		lines = append(lines, wrapIndent(th, s.Base, "It runs as a separate process with your user's rights. Vigie filters its environment and checks every request it makes through Vigie against the permissions below, but the process itself could still read what your user can read, such as ~/.kube/config. These permissions rely on trust.", inner, "  ")...)
	}
	lines = append(lines, blank)

	// The permissions, grouped by risk.
	newCount := 0
	for _, p := range in.Permissions {
		if !p.Granted {
			newCount++
		}
	}
	head := on(th, s.Bold, fmt.Sprintf("Permissions (%d)", len(in.Permissions)))
	if c.update && newCount > 0 {
		head += on(th, s.SurfaceMuted, " "+ic.Dot+" ") + on(th, th.HealthStyle(render.HealthWarn).Bold(true), plural(newCount, "new permission")+" since your last approval")
	}
	lines = append(lines, head)
	if len(in.Permissions) == 0 {
		lines = append(lines, on(th, s.SurfaceMuted, "  none: it only adds what its manifest declares"))
	}
	rawW := 0
	for _, p := range in.Permissions {
		rawW = max(rawW, textutil.Width(p.Raw))
	}
	rawW = min(rawW, inner/2)
	for i, group := range GroupPermissions(in.Permissions) {
		if len(group) == 0 {
			continue
		}
		risk := "unknown"
		if i < len(Risks) {
			risk = Risks[i]
		}
		lines = append(lines, on(th, th.RiskStyle(risk).Bold(true), strings.ToUpper(risk))+on(th, s.SurfaceMuted, " "+ic.Dot+" "+RiskExplanation(risk)))
		for _, p := range group {
			mark, tag := "  ", ""
			if c.update && !p.Granted {
				mark = "+ "
				tag = "  new"
			}
			sumW := max(10, inner-4-rawW-2-len(tag))
			summary := textutil.Truncate(p.Summary, sumW, ic.Ellipsis)
			l := on(th, th.HealthStyle(render.HealthWarn).Bold(true), "  "+mark) +
				on(th, s.Code, textutil.Pad(p.Raw, rawW, false, ic.Ellipsis)) + on(th, s.Base, "  "+summary)
			if tag != "" {
				l += on(th, th.HealthStyle(render.HealthWarn).Bold(true), tag)
			}
			lines = append(lines, l)
		}
	}
	return lines
}

// footer is the fixed part under the body: how to approve.
func (c *Consent) footer(inner int) []string {
	th := c.th
	s := &th.S
	lines := []string{""}
	if c.strong {
		var why []string
		if !c.info.Signed {
			why = append(why, "unsigned")
		}
		for _, p := range c.info.Permissions {
			if p.Risk == "dangerous" {
				why = append(why, "dangerous permissions")
				break
			}
		}
		lines = append(lines,
			on(th, s.Base, "Type ")+on(th, s.Bold, c.info.Name)+on(th, s.Base, " to approve")+on(th, s.SurfaceMuted, " ("+strings.Join(why, ", ")+"):"),
			c.th.S.Surface.Render("")+c.input.View(inner, true))
		if c.err != "" {
			lines = append(lines, on(th, s.Danger, c.err))
		}
		lines = append(lines, "", keyHints(th, "⏎", "approve", "esc", "cancel", "↑↓", "scroll"))
		return lines
	}
	lines = append(lines, c.buttons(), "", keyHints(th, "y", "approve", "n", "cancel", "⇆", "focus", "↑↓", "scroll"))
	return lines
}

func (c *Consent) buttons() string {
	s := &c.th.S
	btn := func(label string, focused bool) string {
		if !focused {
			return on(c.th, s.SurfaceMuted, "  "+label+"  ")
		}
		st := lipgloss.NewStyle().Background(c.th.Accent).Foreground(c.th.Surface).Bold(true)
		if c.th.LowColor() {
			st = lipgloss.NewStyle().Reverse(true).Bold(true)
		}
		return st.Render("[ " + label + " ]")
	}
	return btn("Cancel", !c.focusOK) + on(c.th, s.Base, "   ") + btn("Approve", c.focusOK)
}

// View implements Modal: nearly the whole screen.
func (c *Consent) View(maxW, maxH int) string {
	th := c.th
	w := min(maxW-2, 104)
	inner := w - 4
	body := c.body(inner)
	foot := c.footer(inner)
	c.bodyH = max(3, maxH-2-len(foot))
	c.total = len(body)
	c.scroll(0)
	end := min(len(body), c.off+c.bodyH)
	lines := append([]string{}, body[c.off:end]...)
	for len(lines) < c.bodyH {
		lines = append(lines, "")
	}
	if c.total > c.bodyH {
		more := fmt.Sprintf("%s lines %d–%d of %d · ↑↓ scroll", th.Icons.Dot, c.off+1, end, c.total)
		lines[len(lines)-1] = on(th, th.S.SurfaceMuted, textutil.Truncate(more, inner, th.Icons.Ellipsis))
	}
	lines = append(lines, foot...)
	border := th.S.BorderFocus
	if c.strong {
		border = th.HealthStyle(render.HealthWarn)
	}
	title := "Review plugin permissions " + th.Icons.Dot + " " + c.info.Name
	if c.info.Version != "" {
		title += " " + c.info.Version
	}
	return frame(th, title, border, lines, w)
}

// wrapIndent wraps text to w with an indent on every line.
func wrapIndent(th *theme.Theme, st lipgloss.Style, text string, w int, indent string) []string {
	var out []string
	for _, l := range textutil.Wrap(text, max(10, w-textutil.Width(indent))) {
		out = append(out, on(th, st, indent+l))
	}
	return out
}
