package views

import (
	"context"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
)

// Secret values (§7.4): masked by default; R reveals one key for
// RevealFor (eng.SecretValue in a command), then it is masked again — also
// on selection change, tab change or when another view is pushed. Values
// live only in this struct: never logged, never in toasts.

// RevealFor is how long a revealed secret value stays visible.
const RevealFor = 30 * time.Second

// ActionCopySecret is the action that copies a secret value (param key).
const ActionCopySecret = "secret.copy-value"

type secretMsg struct {
	tab   int
	seq   int
	key   string
	value string
	err   error
}

type secretState struct {
	values  map[string]string
	until   map[string]time.Time
	loading string
	seq     int
	cancel  context.CancelFunc
	err     string
}

// clock is the wall clock: the re-mask timer is a security control and
// must not depend on the (possibly fixed) display clock of Env.Now.
var clock = time.Now

func (s *secretState) shown(k string) bool {
	_, ok := s.values[k]
	return ok
}

func (s *secretState) hide(k string) {
	delete(s.values, k)
	delete(s.until, k)
}

// mask forgets every revealed value and cancels a pending reveal.
func (s *secretState) mask() {
	s.values, s.until = nil, nil
	s.seq++
	s.loading, s.err = "", ""
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
}

func (s *secretState) reveal(env *Env, tab int, ref resource.Ref, k string) tea.Cmd {
	if s.loading == k {
		return nil
	}
	if s.cancel != nil {
		s.cancel()
	}
	s.seq++
	s.loading, s.err = k, ""
	ctx, cancel := context.WithTimeout(env.Ctx, 30*time.Second)
	s.cancel = cancel
	eng, seq := env.Engine, s.seq
	run := func() tea.Msg {
		defer cancel()
		v, err := eng.SecretValue(ctx, ref, k)
		return secretMsg{tab: tab, seq: seq, key: k, value: v, err: err}
	}
	return tea.Batch(run, msgs.Cmd(msgs.Spin{}))
}

func (s *secretState) update(tab int, msg tea.Msg) tea.Cmd {
	switch m := msg.(type) {
	case secretMsg:
		if m.tab != tab || m.seq != s.seq {
			return nil
		}
		s.loading, s.cancel = "", nil
		if m.err != nil {
			s.err = m.err.Error()
			return msgs.Cmd(msgs.Toast{Level: 3, Text: "Cannot reveal " + m.key + ": " + m.err.Error()})
		}
		if s.values == nil {
			s.values, s.until = map[string]string{}, map[string]time.Time{}
		}
		s.values[m.key] = m.value
		s.until[m.key] = clock().Add(RevealFor)
	case TickMsg:
		now := clock()
		for k, u := range s.until {
			if !now.Before(u) {
				s.hide(k)
			}
		}
	}
	return nil
}

// copySecret runs the secret.copy-value action for one key: the value goes
// to the clipboard (OSC 52) and the root clears it after RevealFor.
func copySecret(env *Env, tg Target, k string) tea.Cmd {
	kind, ok := env.Engine.LookupKind(tg.Ref.Kind)
	if !ok {
		return nil
	}
	for _, d := range env.Engine.Actions(kind) {
		if d.ID == ActionCopySecret {
			t := action.Target{Context: env.Session.Context, Kind: kind, Refs: []resource.Ref{tg.Ref}, Params: map[string]string{"key": k}}
			return msgs.Cmd(msgs.RunAction{Action: d, Target: &t})
		}
	}
	return msgs.Cmd(msgs.Toast{Level: 2, Text: "Copying secret values is not available here"})
}

// secretField renders one key of a Secret's Data section: masked, loading
// or revealed (code style, multi-line values kept), selectable.
func (t *detailsTab) secretField(lines []string, f render.Field, keyW, w int, focused bool) []string {
	th := t.env.Theme
	s := &th.S
	idx := len(t.links)
	t.links = append(t.links, len(lines))
	t.linkRef = append(t.linkRef, resource.Ref{})
	t.keys = append(t.keys, f.Key)
	selected := focused && t.sel == idx
	keyCol := s.Muted.Render(textutil.Pad(f.Key, keyW, false, th.Icons.Ellipsis)) + "  "
	pad := strings.Repeat(" ", keyW+2)
	valW := max(4, w-keyW-2)
	var vals []string
	switch v, shown := t.secrets.values[f.Key]; {
	case shown:
		for _, raw := range strings.Split(v, "\n") {
			for _, part := range textutil.Wrap(raw, valW) {
				vals = append(vals, s.Code.Render(part))
			}
			if raw == "" {
				vals = append(vals, "")
			}
		}
		if len(vals) == 0 {
			vals = []string{s.Faint.Render("(empty)")}
		}
		vals = append(vals, s.Faint.Render("visible for 30s · enter hides"))
	case t.secrets.loading == f.Key:
		vals = []string{s.Accent.Render(t.env.SpinnerFrame()) + " " + s.Muted.Render("revealing…")}
	default:
		val := f.Value
		if val == "" {
			val = th.Icons.Masked
		}
		vals = []string{s.Muted.Render(textutil.Truncate(val, valW, th.Icons.Ellipsis))}
	}
	for i, v := range vals {
		line := pad + v
		if i == 0 {
			line = keyCol + v
			if selected {
				line = s.Selected.Render(ansiStripPad(line, w))
			}
		}
		lines = append(lines, line)
	}
	return lines
}
