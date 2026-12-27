package views

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/logs"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
)

type mergedLogItem struct {
	li int        // index into p.lines when ev == nil
	ev *logs.Line // non-nil for correlated K8s Event marker
}

// renderLineParts wraps or truncates text and applies semantic styling:
// JSON lines get token-level syntax coloring across wrap boundaries with
// search highlighting overlaid on plain byte offsets; event marker lines
// get warning/info coloring; plain lines use the fast styleText path.
func (p *logPane) renderLineParts(l *logs.Line, li int, text string, textW int) []string {
	th := p.env.Theme
	if li == -2 {
		base := th.S.Accent
		if strings.HasPrefix(text, "EVENT Warning") {
			base = th.HealthStyle(render.HealthWarn)
		}
		var parts []string
		if p.wrap {
			parts = textutil.Wrap(text, textW)
		} else {
			parts = []string{textutil.Truncate(text, textW, th.Icons.Ellipsis)}
		}
		for i, part := range parts {
			parts[i] = base.Render(part)
		}
		return parts
	}
	if !l.System {
		if toks, ok := logs.TokenizeJSON(text); ok {
			return p.renderJSONParts(text, toks, li, textW)
		}
	}
	var parts []string
	if p.wrap {
		parts = textutil.Wrap(text, textW)
	} else {
		parts = []string{textutil.Truncate(text, textW, th.Icons.Ellipsis)}
	}
	for i, part := range parts {
		parts[i] = p.styleText(l, li, part)
	}
	return parts
}

// Styles of a JSON log line.
const (
	jsonBase uint8 = iota
	jsonPunct
	jsonKey
	jsonString
	jsonNumber
	jsonBool
	jsonLvlError
	jsonLvlWarn
	jsonLvlInfo
	jsonLvlDebug
	jsonMatch
)

func (p *logPane) renderJSONParts(text string, toks []logs.JSONToken, li int, textW int) []string {
	th := p.env.Theme
	s := &th.S
	// styles holds one index into used per byte: lipgloss styles cannot be
	// compared, their indexes can.
	used := []lipgloss.Style{
		jsonBase:     s.Base,
		jsonPunct:    s.YAMLPunct,
		jsonKey:      s.YAMLKey,
		jsonString:   s.YAMLString,
		jsonNumber:   s.YAMLNumber,
		jsonBool:     s.YAMLBool,
		jsonLvlError: s.Danger.Bold(true),
		jsonLvlWarn:  th.HealthStyle(render.HealthWarn).Bold(true),
		jsonLvlInfo:  th.HealthStyle(render.HealthOK),
		jsonLvlDebug: s.Muted,
		jsonMatch:    s.Match,
	}
	styles := make([]uint8, len(text))
	for _, tk := range toks {
		st := jsonBase
		switch tk.Kind {
		case logs.JSONPunct:
			st = jsonPunct
		case logs.JSONKey:
			st = jsonKey
		case logs.JSONString:
			st = jsonString
		case logs.JSONNumber:
			st = jsonNumber
		case logs.JSONBool, logs.JSONNull:
			st = jsonBool
		case logs.JSONLevelError:
			st = jsonLvlError
		case logs.JSONLevelWarn:
			st = jsonLvlWarn
		case logs.JSONLevelInfo:
			st = jsonLvlInfo
		case logs.JSONLevelDebug:
			st = jsonLvlDebug
		}
		for i := tk.Start; i < tk.End && i < len(styles); i++ {
			styles[i] = st
		}
	}
	// Overlay search matches on plain byte coordinates (never inside ANSI escapes).
	if p.needle != "" {
		lower := strings.ToLower(text)
		if len(lower) == len(text) {
			if li == p.match {
				used[jsonMatch] = s.Match.Reverse(true)
			}
			for i := 0; i < len(lower); {
				j := strings.Index(lower[i:], p.needle)
				if j < 0 {
					break
				}
				j += i
				for k := j; k < j+len(p.needle) && k < len(styles); k++ {
					styles[k] = jsonMatch
				}
				i = j + len(p.needle)
			}
		}
	}

	if textW <= 0 {
		textW = 1
	}
	var rows []string
	var cur strings.Builder
	col := 0
	emit := func(b, e int, st uint8) {
		if e > b {
			cur.WriteString(used[st].Render(text[b:e]))
		}
	}
	flush := func() {
		rows = append(rows, cur.String())
		cur.Reset()
		col = 0
	}
	i := 0
	for i < len(text) {
		if !p.wrap && col >= textW {
			if textW > 1 {
				cur.WriteString(s.Muted.Render(th.Icons.Ellipsis))
			}
			break
		}
		r := rune(text[i])
		size := 1
		if r >= 0x80 {
			for _, rr := range text[i:] {
				r = rr
				size = len(string(rr))
				break
			}
		}
		rw := textutil.Width(string(r))
		if rw <= 0 {
			rw = 1
		}
		if p.wrap && col > 0 && col+rw > textW {
			flush()
		}
		st := styles[i]
		// Coalesce contiguous bytes sharing the same style while on the same row.
		start := i
		i += size
		col += rw
		for i < len(text) {
			if !p.wrap && col >= textW {
				break
			}
			nr := rune(text[i])
			nsize := 1
			if nr >= 0x80 {
				for _, rr := range text[i:] {
					nr = rr
					nsize = len(string(rr))
					break
				}
			}
			nrw := textutil.Width(string(nr))
			if nrw <= 0 {
				nrw = 1
			}
			if p.wrap && col+nrw > textW {
				break
			}
			if styles[i] != st {
				break
			}
			i += nsize
			col += nrw
		}
		emit(start, i, st)
	}
	if cur.Len() > 0 || len(rows) == 0 {
		rows = append(rows, cur.String())
	}
	return rows
}

func (p *logPane) toggleEvents() tea.Cmd {
	p.showEvents = !p.showEvents
	if !p.showEvents {
		p.stopEventsSub()
		p.eventLines = nil
		return nil
	}
	p.reloadEvents()
	p.stopEventsSub()
	seenNS := map[string]bool{}
	for _, ref := range p.eventRefs() {
		if seenNS[ref.Namespace] {
			continue
		}
		seenNS[ref.Namespace] = true
		ch, unsub := p.env.Engine.Subscribe(engine.Query{Kind: resource.Events, Namespace: ref.Namespace})
		p.evCh = append(p.evCh, ch)
		p.evUnsubs = append(p.evUnsubs, unsub)
	}
	return p.waitEvents()
}

func (p *logPane) waitEvents() tea.Cmd {
	if !p.showEvents || len(p.evCh) == 0 {
		return nil
	}
	id, gen := p.id, p.evGen
	cmds := make([]tea.Cmd, 0, len(p.evCh))
	for _, ch := range p.evCh {
		c := ch
		cmds = append(cmds, func() tea.Msg {
			if _, ok := <-c; !ok {
				return nil
			}
			return logEventSubMsg{pane: id, gen: gen}
		})
	}
	return tea.Batch(cmds...)
}

func (p *logPane) eventRefs() []resource.Ref {
	seen := map[string]bool{}
	var refs []resource.Ref
	add := func(r resource.Ref) {
		key := r.Kind + "/" + r.Namespace + "/" + r.Name
		if r.Name == "" || seen[key] {
			return
		}
		seen[key] = true
		refs = append(refs, r)
	}
	for _, r := range p.req.Targets {
		add(r)
	}
	for _, s := range p.sources {
		add(resource.Ref{Kind: resource.Pods.ID(), Namespace: s.Namespace, Name: s.Pod})
	}
	return refs
}

// reloadEvents pulls events from Engine.Events for targets and pod sources.
// Column lookup uses Column.ID so both the real engine and enginetest.Fake work.
func (p *logPane) reloadEvents() {
	seen := map[string]bool{}
	var out []logs.Line
	for _, ref := range p.eventRefs() {
		snap := p.env.Engine.Events(ref)
		colIdx := map[string]int{}
		for i, c := range snap.Columns {
			colIdx[strings.ToLower(c.ID)] = i
		}
		cellText := func(row render.Row, ids ...string) string {
			for _, id := range ids {
				if idx, ok := colIdx[strings.ToLower(id)]; ok && idx < len(row.Cells) {
					return row.Cells[idx].Text
				}
			}
			return ""
		}
		cellTime := func(row render.Row) (t logs.Line) {
			for _, id := range []string{"last-seen", "lastSeen"} {
				if idx, ok := colIdx[strings.ToLower(id)]; ok && idx < len(row.Cells) && !row.Cells[idx].Time.IsZero() {
					t.Time = row.Cells[idx].Time
					return
				}
			}
			t.Time = row.Created
			return
		}
		for _, row := range snap.Rows {
			evKey := ref.Namespace + "/" + row.Name + "/" + string(row.UID)
			if seen[evKey] {
				continue
			}
			seen[evKey] = true
			evType := cellText(row, "type")
			if evType == "" {
				evType = "Normal"
			}
			reason := cellText(row, "reason")
			msg := cellText(row, "message")
			count := cellText(row, "count")
			text := fmt.Sprintf("EVENT %s %s: %s", evType, reason, msg)
			if count != "" && count != "1" {
				text += fmt.Sprintf(" (x%s)", count)
			}
			el := cellTime(row)
			el.Source = logs.NoSource
			el.System = true
			el.Text = text
			out = append(out, el)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	p.eventLines = out
}

func (p *logPane) mergeEventsForView() []mergedLogItem {
	n := p.visLen()
	out := make([]mergedLogItem, 0, n+len(p.eventLines))
	ei := 0
	for i := 0; i < n; i++ {
		li := p.visAt(i)
		lt := p.lines[li].Time
		for ei < len(p.eventLines) && !lt.IsZero() && !p.eventLines[ei].Time.After(lt) {
			ev := &p.eventLines[ei]
			if !p.hasFilter() || p.filter.Match(ev.Text) {
				out = append(out, mergedLogItem{ev: ev})
			}
			ei++
		}
		out = append(out, mergedLogItem{li: li})
	}
	for ei < len(p.eventLines) {
		ev := &p.eventLines[ei]
		if !p.hasFilter() || p.filter.Match(ev.Text) {
			out = append(out, mergedLogItem{ev: ev})
		}
		ei++
	}
	return out
}

func (p *logPane) defaultExportPath() string {
	name := "logs"
	if len(p.req.Targets) > 0 && p.req.Targets[0].Name != "" {
		name = p.req.Targets[0].Name
	}
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	ts := p.env.Now().Format("20060102-150405")
	return fmt.Sprintf("%s-%s.log", b.String(), ts)
}

func (p *logPane) exportLogs(rawPath string) tea.Cmd {
	if rawPath == "" {
		return msgs.Cmd(msgs.Toast{Level: 2, Text: "Export cancelled: empty file path"})
	}
	path := rawPath
	if strings.HasPrefix(path, "~/") || path == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, strings.TrimPrefix(path, "~"))
		}
	}
	var lines []string
	if p.showEvents && len(p.eventLines) > 0 {
		for _, item := range p.mergeEventsForView() {
			if item.ev != nil {
				lines = append(lines, p.formatExportLine(item.ev))
			} else {
				lines = append(lines, p.formatExportLine(&p.lines[item.li]))
			}
		}
	} else {
		n := p.visLen()
		lines = make([]string, 0, n)
		for i := 0; i < n; i++ {
			lines = append(lines, p.formatExportLine(&p.lines[p.visAt(i)]))
		}
	}
	content := strings.Join(lines, "\n") + "\n"
	count := len(lines)
	return func() tea.Msg {
		if dir := filepath.Dir(path); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o750); err != nil {
				return msgs.Toast{Level: 3, Text: "Export failed: " + err.Error()}
			}
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			return msgs.Toast{Level: 3, Text: "Export failed: " + err.Error()}
		}
		return msgs.Toast{Level: 1, Text: fmt.Sprintf("Exported %d line(s) to %s", count, path)}
	}
}

func (p *logPane) formatExportLine(l *logs.Line) string {
	var b strings.Builder
	if p.ts && !l.Time.IsZero() {
		b.WriteString(l.Time.In(p.env.Now().Location()).Format("2006-01-02T15:04:05.000Z07:00"))
		b.WriteByte(' ')
	}
	if p.prefixOn() && l.Pod != "" {
		b.WriteByte('[')
		b.WriteString(l.Pod)
		if l.Container != "" {
			b.WriteByte('/')
			b.WriteString(l.Container)
		}
		b.WriteString("] ")
	}
	b.WriteString(l.Text)
	return b.String()
}
