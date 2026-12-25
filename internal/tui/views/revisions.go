package views

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

const rollbackActionID = "workload.rollback"

type revViewMode int

const (
	revDiffCurrent revViewMode = iota
	revDiffPrevious
	revTemplateYAML
)

func (m revViewMode) label() string {
	switch m {
	case revDiffCurrent:
		return "diff vs current"
	case revDiffPrevious:
		return "diff vs previous"
	case revTemplateYAML:
		return "template YAML"
	default:
		return "diff vs current"
	}
}

func (m revViewMode) next() revViewMode {
	return (m + 1) % 3
}

func isRevisionTarget(tg Target) bool {
	if !tg.Valid || tg.Pseudo {
		return false
	}
	switch tg.Kind.ID() {
	case resource.Deployments.ID(), resource.StatefulSets.ID(), resource.DaemonSets.ID():
		return true
	default:
		return false
	}
}

type revisionsTab struct {
	env     *Env
	target  Target
	history engine.RevisionHistory
	lastRV  string
	sel     int
	listOff int
	mode    revViewMode
	scroll  scrollText
}

func newRevisionsTab(e *Env) *revisionsTab {
	return &revisionsTab{env: e}
}

func (t *revisionsTab) SetTarget(tg Target, changed, active bool) tea.Cmd {
	t.target = tg
	if changed {
		t.sel = 0
		t.listOff = 0
		t.scroll.offset = 0
		t.lastRV = ""
	}
	if active || changed {
		t.load()
	}
	return nil
}

func (t *revisionsTab) Activate() tea.Cmd {
	t.load()
	return nil
}

func (t *revisionsTab) Update(msg tea.Msg) tea.Cmd {
	if _, ok := msg.(TickMsg); ok && t.target.Valid {
		if !t.history.Synced || t.target.Row.ResourceVersion != t.lastRV {
			t.load()
		}
	}
	return nil
}

func (t *revisionsTab) load() {
	if !t.target.Valid {
		t.history = engine.RevisionHistory{}
		t.scroll.SetLines(nil, false)
		return
	}
	t.lastRV = t.target.Row.ResourceVersion
	t.history = t.env.Engine.Revisions(t.target.Ref)
	if len(t.history.Items) == 0 {
		t.sel = 0
		t.listOff = 0
	} else if t.sel >= len(t.history.Items) {
		t.sel = len(t.history.Items) - 1
	}
	t.rebuildDiff(true)
}

func (t *revisionsTab) currentRev() *render.Revision {
	for i := range t.history.Items {
		if t.history.Items[i].Current {
			return &t.history.Items[i]
		}
	}
	return nil
}

func (t *revisionsTab) selectedRev() *render.Revision {
	if t.sel < 0 || t.sel >= len(t.history.Items) {
		return nil
	}
	return &t.history.Items[t.sel]
}

func (t *revisionsTab) rebuildDiff(keepOffset bool) {
	rev := t.selectedRev()
	if rev == nil {
		t.scroll.SetLines(nil, false)
		return
	}
	th := t.env.Theme
	switch t.mode {
	case revTemplateYAML:
		t.scroll.numbers = true
		if strings.TrimSpace(rev.TemplateYAML) == "" {
			t.scroll.SetLines([]string{th.S.Muted.Render("(empty template)")}, keepOffset)
			return
		}
		t.scroll.SetLines(highlightYAML(th, rev.TemplateYAML), keepOffset)
	case revDiffPrevious:
		t.scroll.numbers = false
		if t.sel+1 >= len(t.history.Items) {
			t.scroll.SetLines([]string{th.S.Muted.Render("Oldest revision (no previous revision to compare).")}, keepOffset)
			return
		}
		prev := &t.history.Items[t.sel+1]
		diff := render.RevisionDiff(
			fmt.Sprintf("revision %d (previous)", prev.Number),
			fmt.Sprintf("revision %d", rev.Number),
			prev.TemplateYAML, rev.TemplateYAML,
		)
		t.scroll.SetLines(colorizeDiff(th, diff, "No template differences from previous revision."), keepOffset)
	default:
		t.scroll.numbers = false
		cur := t.currentRev()
		if cur == nil {
			t.scroll.SetLines([]string{th.S.Muted.Render("No current revision identified.")}, keepOffset)
			return
		}
		if cur.Number == rev.Number && cur.Name == rev.Name {
			t.scroll.SetLines([]string{th.S.Muted.Render("Selected revision is the current revision. Select another revision to compare, or press v for template YAML.")}, keepOffset)
			return
		}
		diff := render.RevisionDiff(
			fmt.Sprintf("revision %d (current)", cur.Number),
			fmt.Sprintf("revision %d", rev.Number),
			cur.TemplateYAML, rev.TemplateYAML,
		)
		t.scroll.SetLines(colorizeDiff(th, diff, "No template differences from current revision."), keepOffset)
	}
}

func colorizeDiff(th *theme.Theme, diff, emptyMsg string) []string {
	if strings.TrimSpace(diff) == "" {
		return []string{th.S.Muted.Render(emptyMsg)}
	}
	s := &th.S
	raw := strings.Split(strings.TrimRight(diff, "\n"), "\n")
	out := make([]string, len(raw))
	for i, l := range raw {
		var st lipgloss.Style
		switch {
		case strings.HasPrefix(l, "+++"), strings.HasPrefix(l, "---"):
			st = s.Bold
		case strings.HasPrefix(l, "+"):
			st = s.DiffAdd
		case strings.HasPrefix(l, "-"):
			st = s.DiffDel
		case strings.HasPrefix(l, "@@"):
			st = s.DiffHunk
		default:
			st = s.Muted
		}
		out[i] = st.Render(l)
	}
	return out
}

// ClaimsKey implements tabClaimer so global keys don't intercept rollback or
// diff mode switching while the Revisions tab is focused.
func (t *revisionsTab) ClaimsKey(msg tea.KeyPressMsg) bool {
	if !t.target.Valid {
		return false
	}
	switch msg.String() {
	case "u", "v", "enter":
		return true
	}
	km := t.env.Keys
	return key.Matches(msg, km.PageDown, km.PageUp)
}

func (t *revisionsTab) HandleKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	if !t.target.Valid {
		return false, nil
	}
	km := t.env.Keys
	switch {
	case msg.String() == "v":
		t.mode = t.mode.next()
		t.rebuildDiff(false)
		return true, nil
	case msg.String() == "u", key.Matches(msg, km.Enter):
		return true, t.triggerRollback()
	case key.Matches(msg, km.Down):
		if t.sel < len(t.history.Items)-1 {
			t.sel++
			t.rebuildDiff(false)
		}
		return true, nil
	case key.Matches(msg, km.Up):
		if t.sel > 0 {
			t.sel--
			t.rebuildDiff(false)
		}
		return true, nil
	case key.Matches(msg, km.PageDown, km.PageUp):
		return t.scroll.HandleKey(msg, km), nil
	case key.Matches(msg, km.Top):
		t.sel = 0
		t.listOff = 0
		t.rebuildDiff(false)
		return true, nil
	case key.Matches(msg, km.Bottom):
		if len(t.history.Items) > 0 {
			t.sel = len(t.history.Items) - 1
			t.rebuildDiff(false)
		}
		return true, nil
	}
	return false, nil
}

func (t *revisionsTab) triggerRollback() tea.Cmd {
	rev := t.selectedRev()
	if rev == nil {
		return nil
	}
	if rev.Current {
		return msgs.Cmd(msgs.Toast{Level: 1, Text: fmt.Sprintf("Revision %d is already current", rev.Number)})
	}
	for _, d := range t.env.Engine.Actions(t.target.Kind) {
		if d.ID == rollbackActionID {
			target := action.Target{
				Context: t.env.Session.Context,
				Kind:    t.target.Kind,
				Refs:    []resource.Ref{t.target.Ref},
				Params:  map[string]string{"revision": strconv.FormatInt(rev.Number, 10)},
			}
			return msgs.Cmd(msgs.RunAction{Action: d, Target: &target})
		}
	}
	return msgs.Cmd(msgs.Toast{Level: 1, Text: "Rollback action is not available"})
}

func (t *revisionsTab) HandleMouse(msg tea.MouseMsg) tea.Cmd {
	t.scroll.HandleMouse(msg)
	return nil
}

func (t *revisionsTab) View(w, h int, focused bool) string {
	th := t.env.Theme
	switch {
	case !t.target.Valid:
		return noSelection(t.env, w, h)
	case t.history.Forbidden:
		return textutil.Fit("\n"+th.S.Muted.Render(textutil.Center("Forbidden: cannot read revision history", w)), w, h)
	case t.history.Err != nil:
		return textutil.Fit(strings.Join(textutil.Wrap(th.Icons.Error+" "+t.history.Err.Error(), w), "\n"), w, h)
	case !t.history.Synced:
		return textutil.Fit("\n"+th.S.Muted.Render(textutil.Center("Loading revisions…", w)), w, h)
	case len(t.history.Items) == 0:
		return textutil.Fit("\n"+th.S.Muted.Render(textutil.Center("No revisions found", w)), w, h)
	}

	// Split height between the revision list (top) and diff/YAML pane (bottom).
	listMax := max(3, min(len(t.history.Items)+1, max(3, h/3)))
	sepH := 1
	diffH := max(1, h-listMax-sepH)
	listRows := max(1, listMax-1) // minus header row

	if t.sel < t.listOff {
		t.listOff = t.sel
	}
	if t.sel >= t.listOff+listRows {
		t.listOff = t.sel - listRows + 1
	}
	t.listOff = max(0, min(t.listOff, max(0, len(t.history.Items)-listRows)))

	var b strings.Builder
	b.WriteString(t.renderListHeader(th, w))
	now := t.env.Now()
	for i := 0; i < listRows; i++ {
		b.WriteByte('\n')
		idx := t.listOff + i
		if idx >= len(t.history.Items) {
			b.WriteString(strings.Repeat(" ", w))
			continue
		}
		line := t.renderRevisionRow(th, &t.history.Items[idx], w, now)
		if idx == t.sel {
			if focused {
				line = th.S.Selected.Render(ansiStripPad(line, w))
			} else {
				line = th.S.Surface.Render(ansiStripPad(line, w))
			}
		}
		b.WriteString(line)
	}

	// Divider line between list and diff pane showing the active view mode.
	b.WriteByte('\n')
	label := " " + t.mode.label() + " "
	if rev := t.selectedRev(); rev != nil {
		label = fmt.Sprintf(" rev %d · %s ", rev.Number, t.mode.label())
	}
	divLen := max(0, w-textutil.Width(label))
	div := label + strings.Repeat("─", divLen)
	b.WriteString(th.S.Muted.Render(textutil.Pad(div, w, false, "")))

	b.WriteByte('\n')
	b.WriteString(t.scroll.View(th, w, diffH))
	return b.String()
}

func (t *revisionsTab) renderListHeader(th *theme.Theme, w int) string {
	revW, stateW, ageW := 5, 10, 6
	rem := max(10, w-revW-stateW-ageW-4)
	imgW := rem * 3 / 5
	causeW := max(4, rem-imgW)
	hdr := fmt.Sprintf("%s %s %s %s %s",
		textutil.Pad("REV", revW, false, ""),
		textutil.Pad("STATE", stateW, false, ""),
		textutil.Pad("IMAGES", imgW, false, ""),
		textutil.Pad("CAUSE", causeW, false, ""),
		textutil.Pad("AGE", ageW, true, ""),
	)
	return th.S.Muted.Bold(true).Render(textutil.Pad(hdr, w, false, ""))
}

func (t *revisionsTab) renderRevisionRow(th *theme.Theme, rev *render.Revision, w int, now time.Time) string {
	revW, stateW, ageW := 5, 10, 6
	rem := max(10, w-revW-stateW-ageW-4)
	imgW := rem * 3 / 5
	causeW := max(4, rem-imgW)

	revCell := textutil.Pad(strconv.FormatInt(rev.Number, 10), revW, false, "")
	stateStr := ""
	if rev.Current {
		stateStr = "* current"
	}
	stateCell := textutil.Pad(stateStr, stateW, false, th.Icons.Ellipsis)
	if rev.Current {
		stateCell = th.S.Accent.Bold(true).Render(stateCell)
	} else {
		stateCell = th.S.Muted.Render(stateCell)
	}
	imagesStr := strings.Join(rev.Images, ", ")
	if imagesStr == "" {
		imagesStr = "<none>"
	}
	imgCell := textutil.Pad(imagesStr, imgW, false, th.Icons.Ellipsis)
	causeCell := textutil.Pad(rev.ChangeCause, causeW, false, th.Icons.Ellipsis)
	ageCell := textutil.Pad(render.FormatAge(rev.Created, now), ageW, true, "")

	row := fmt.Sprintf("%s %s %s %s %s",
		revCell,
		stateCell,
		imgCell,
		th.S.Muted.Render(causeCell),
		th.S.Muted.Render(ageCell),
	)
	return textutil.PadStyled(row, w)
}

func (t *revisionsTab) Status() string {
	parts := []string{t.mode.label()}
	if len(t.history.Items) > 0 {
		parts = append([]string{fmt.Sprintf("%d/%d", t.sel+1, len(t.history.Items))}, parts...)
	}
	if pos := t.scroll.Position(); pos != "" {
		parts = append(parts, pos)
	}
	return strings.Join(parts, " · ")
}

func (t *revisionsTab) KeyHelp() []key.Binding {
	km := t.env.Keys
	return []key.Binding{
		key.NewBinding(key.WithKeys("u", "enter"), key.WithHelp("u/enter", "rollback")),
		key.NewBinding(key.WithKeys("v"), key.WithHelp("v", "mode")),
		km.Down, km.PageDown,
	}
}

func (t *revisionsTab) Busy() bool { return false }
func (t *revisionsTab) Close()     {}
