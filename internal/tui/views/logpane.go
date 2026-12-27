package views

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/logs"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/tui/components/input"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
)

// Log pane tuning.
const (
	// maxLogLines bounds the lines a pane keeps (view-side buffer). Older
	// lines are dropped in batches so trimming stays amortized O(1).
	maxLogLines = 20_000
	// logReadEvery throttles reads: notifications arriving faster are
	// coalesced into one batch append (§6.2, CPU ~0 when idle).
	logReadEvery = 80 * time.Millisecond
	// maxCopyBytes bounds what "c" puts in the clipboard (OSC 52).
	maxCopyBytes = 512 << 10
)

// Messages of the log pane, routed by pane ID and stream generation.
type (
	logStartedMsg struct {
		pane, gen int
		stream    logs.Stream
		err       error
	}
	logNotifyMsg struct {
		pane, gen int
		closed    bool
	}
	logReadMsg     struct{ pane, gen int }
	logEventSubMsg struct{ pane, gen int }
)

const (
	logInputNone = iota
	logInputSearch
	logInputFilter
	logInputExport
)

// logPane streams a logs.Request and renders it: bounded buffer, follow
// mode, pause, incremental search, regex filter, timestamps, wrap and
// per-source colored prefixes. LogsView shows it full screen, the detail
// panel's Logs tab in compact form.
type logPane struct {
	env     *Env
	id      int
	req     logs.Request
	compact bool

	gen      int
	stream   logs.Stream
	cancel   context.CancelFunc
	starting bool
	ended    bool // Notify closed by the engine
	err      error
	seq      uint64
	lastRead time.Time
	reading  bool // a throttled read is scheduled

	lines   []logs.Line
	dropped int // lines dropped (view buffer trimmed or ring overwritten)
	held    []logs.Line
	sources []logs.Source

	follow  bool
	paused  bool
	top     int // first displayed visible line when not following
	unseen  int // lines arrived while not following
	ts      bool
	wrap    bool
	prefix  bool
	prefSet bool // the user toggled prefixes explicitly

	filter    *logs.Filter
	filterSrc string
	filterErr string
	vis       []int // indices of lines matching the filter (nil = no filter)

	showEvents bool
	eventLines []logs.Line
	evUnsubs   []func()
	evCh       []<-chan engine.Change
	evGen      int

	search string
	needle string // lowercased search
	match  int    // index in lines of the current match, -1 none

	input     input.Model
	inputMode int
	height    int
	shownTop  int // first visible line index rendered last frame
	shownEnd  int // one past the last visible line rendered last frame
}

func newLogPane(env *Env, compact bool) *logPane {
	p := &logPane{env: env, id: env.NewID(), compact: compact, follow: true, wrap: !compact, match: -1}
	p.input = input.New(env.Theme, "/ ", "")
	return p
}

// ---- lifecycle -------------------------------------------------------------

// start (re)starts the stream of p.req; the buffer is cleared.
func (p *logPane) start() tea.Cmd {
	p.stop()
	p.reset()
	if len(p.req.Targets) == 0 {
		return nil
	}
	p.gen++
	ctx, cancel := context.WithCancel(p.env.Ctx)
	p.cancel = cancel
	p.starting = true
	eng, req, id, gen := p.env.Engine, p.req, p.id, p.gen
	run := func() tea.Msg {
		st, err := eng.Logs(ctx, req)
		return logStartedMsg{pane: id, gen: gen, stream: st, err: err}
	}
	return tea.Batch(run, msgs.Cmd(msgs.Spin{}))
}

// stop closes the stream (no goroutine survives: the pending wait returns
// when Notify is closed, and is ignored as stale).
func (p *logPane) stop() {
	p.gen++
	if p.cancel != nil {
		p.cancel()
		p.cancel = nil
	}
	if p.stream != nil {
		p.stream.Close()
		p.stream = nil
	}
	p.stopEventsSub()
	p.starting, p.reading = false, false
}

func (p *logPane) stopEventsSub() {
	p.evGen++
	for _, unsub := range p.evUnsubs {
		if unsub != nil {
			unsub()
		}
	}
	p.evUnsubs = nil
	p.evCh = nil
}

func (p *logPane) hasFilter() bool { return p.filter != nil }

func (p *logPane) reset() {
	p.lines, p.held, p.vis, p.sources, p.eventLines = nil, nil, nil, nil, nil
	p.seq, p.dropped, p.unseen, p.top = 0, 0, 0, 0
	p.err, p.ended = nil, false
	p.match = -1
	p.follow = true
	if p.hasFilter() {
		p.vis = []int{}
	}
}

// running reports whether a stream is open or opening.
func (p *logPane) running() bool { return p.stream != nil || p.starting }

func (p *logPane) wait() tea.Cmd {
	st, id, gen := p.stream, p.id, p.gen
	if st == nil {
		return nil
	}
	return func() tea.Msg {
		_, ok := <-st.Notify()
		return logNotifyMsg{pane: id, gen: gen, closed: !ok}
	}
}

// update handles the pane's asynchronous messages.
func (p *logPane) update(msg tea.Msg) tea.Cmd {
	switch m := msg.(type) {
	case logStartedMsg:
		if m.pane != p.id {
			return nil
		}
		if m.gen != p.gen {
			if m.stream != nil {
				m.stream.Close() // the user moved on while it was opening
			}
			return nil
		}
		p.starting = false
		if m.err != nil {
			p.err = m.err
			return nil
		}
		p.stream = m.stream
		p.read()
		return p.wait()
	case logNotifyMsg:
		if m.pane != p.id || m.gen != p.gen || p.stream == nil {
			return nil
		}
		if m.closed {
			p.read()
			p.ended = true
			return nil
		}
		if p.reading {
			return nil
		}
		if el := time.Since(p.lastRead); el < logReadEvery {
			p.reading = true
			id, gen := p.id, p.gen
			return tea.Tick(logReadEvery-el, func(time.Time) tea.Msg { return logReadMsg{pane: id, gen: gen} })
		}
		p.read()
		return p.wait()
	case logReadMsg:
		if m.pane != p.id || m.gen != p.gen || p.stream == nil {
			return nil
		}
		p.reading = false
		p.read()
		return p.wait()
	case logEventSubMsg:
		if m.pane != p.id || m.gen != p.evGen || !p.showEvents {
			return nil
		}
		p.reloadEvents()
		return p.waitEvents()
	}
	return nil
}

// read pulls the new lines and source states from the stream.
func (p *logPane) read() {
	if p.stream == nil {
		return
	}
	p.lastRead = time.Now()
	lines, last, dropped := p.stream.Since(p.seq)
	p.seq = last
	p.sources = p.stream.Sources()
	if dropped {
		p.dropped++
		lines = append([]logs.Line{{Source: logs.NoSource, System: true,
			Text: "some lines were dropped: the stream produced them faster than they were read"}}, lines...)
	}
	if len(lines) == 0 {
		return
	}
	if p.paused {
		p.held = append(p.held, lines...)
		if over := len(p.held) - maxLogLines; over > 0 {
			p.held = p.held[over:]
			p.dropped += over
		}
		return
	}
	p.appendLines(lines)
}

// appendLines adds lines to the buffer (filter applied incrementally) and
// trims it.
func (p *logPane) appendLines(lines []logs.Line) {
	base := len(p.lines)
	p.lines = append(p.lines, lines...)
	added := len(lines)
	if p.hasFilter() {
		added = 0
		for i := range lines {
			if p.keep(&lines[i]) {
				p.vis = append(p.vis, base+i)
				added++
			}
		}
	}
	if !p.follow {
		p.unseen += added
	}
	if len(p.lines) > maxLogLines+maxLogLines/4 {
		p.trim(len(p.lines) - maxLogLines)
	}
}

// trim drops the k oldest lines, fixing every index into the buffer.
func (p *logPane) trim(k int) {
	p.lines = append(p.lines[:0:0], p.lines[k:]...)
	p.dropped += k
	if p.vis != nil {
		j := 0
		for _, li := range p.vis {
			if li >= k {
				p.vis[j] = li - k
				j++
			}
		}
		dropped := len(p.vis) - j
		p.vis = p.vis[:j]
		p.top = max(0, p.top-dropped)
	} else {
		p.top = max(0, p.top-k)
	}
	if p.match >= 0 {
		p.match -= k
		if p.match < 0 {
			p.match = -1
		}
	}
}

func (p *logPane) keep(l *logs.Line) bool {
	return p.filter == nil || p.filter.Match(l.Text)
}

// ---- visible lines ----------------------------------------------------------

func (p *logPane) visLen() int {
	if p.vis != nil {
		return len(p.vis)
	}
	return len(p.lines)
}

func (p *logPane) visAt(i int) int {
	if p.vis != nil {
		return p.vis[i]
	}
	return i
}

// visIndexOf returns the visible position of buffer line li (or the first
// visible line after it).
func (p *logPane) visIndexOf(li int) int {
	if p.vis == nil {
		return li
	}
	for i, v := range p.vis {
		if v >= li {
			return i
		}
	}
	return len(p.vis)
}

// ---- filter & search -----------------------------------------------------------

// setFilter compiles a regex filter ("" clears). Smart case: case-insensitive
// unless the pattern has an upper-case letter. Invalid patterns keep the
// previous filter and report the error inline.
func (p *logPane) setFilter(src string) {
	if strings.TrimSpace(src) == "" {
		p.filter, p.filterSrc, p.filterErr, p.vis = nil, "", "", nil
		p.top = 0
		return
	}
	f, err := logs.CompileFilter(src)
	if err != nil {
		p.filterErr = strings.TrimPrefix(err.Error(), "error parsing regexp: ")
		return
	}
	p.filter, p.filterSrc, p.filterErr = f, src, ""
	p.vis = make([]int, 0, 256)
	for i := range p.lines {
		if f.Match(p.lines[i].Text) {
			p.vis = append(p.vis, i)
		}
	}
	p.top = 0
	p.follow = true
	p.unseen = 0
}

func (p *logPane) matches(li int) bool {
	return p.needle != "" && strings.Contains(strings.ToLower(p.lines[li].Text), p.needle)
}

// setSearch updates the incremental search and jumps to the nearest match
// from the current position (searching backwards when following).
func (p *logPane) setSearch(s string) {
	p.search, p.needle = s, strings.ToLower(s)
	p.match = -1
	if s == "" {
		return
	}
	if p.follow {
		p.findFrom(p.visLen()-1, -1)
		return
	}
	p.findFrom(p.top, 1)
}

// findFrom looks for a match from visible position i in direction d and
// shows it. It reports whether one was found.
func (p *logPane) findFrom(i, d int) bool {
	n := p.visLen()
	for k := 0; k < n; k++ {
		vi := ((i+d*k)%n + n) % n
		if li := p.visAt(vi); p.matches(li) {
			p.match = li
			p.reveal(vi)
			return true
		}
	}
	return false
}

// nextMatch moves to the next (d=1) or previous (d=-1) match.
func (p *logPane) nextMatch(d int) {
	if p.needle == "" {
		return
	}
	cur := p.visIndexOf(max(0, p.match))
	if p.match < 0 {
		cur = p.top
		if p.follow {
			cur = p.visLen()
		}
	}
	p.findFrom(cur+d, d)
}

// reveal scrolls so visible line vi is on screen (a third from the top).
func (p *logPane) reveal(vi int) {
	h := max(1, p.bodyHeight())
	if !p.follow && vi >= p.shownTop && vi < p.shownEnd && p.shownEnd > p.shownTop {
		return
	}
	p.follow = false
	p.top = max(0, vi-h/3)
	p.clampTop()
}

// ---- scrolling ----------------------------------------------------------------

func (p *logPane) bodyHeight() int {
	h := p.height
	if p.inputMode != logInputNone {
		h--
	}
	return max(1, h)
}

func (p *logPane) clampTop() {
	p.top = max(0, min(p.top, p.visLen()-1))
}

// scroll moves by n lines; scrolling up leaves follow mode, scrolling down
// to the end resumes it.
func (p *logPane) scroll(n int) {
	if p.follow {
		if n >= 0 {
			return
		}
		p.follow = false
		p.top = p.shownTop
	}
	p.top += n
	p.clampTop()
	if n > 0 && p.top+p.bodyHeight() >= p.visLen() {
		p.resumeFollow()
	}
}

func (p *logPane) resumeFollow() {
	p.follow = true
	p.unseen = 0
}

func (p *logPane) togglePause() {
	p.paused = !p.paused
	if !p.paused && len(p.held) > 0 {
		held := p.held
		p.held = nil
		p.appendLines(held)
	}
}

// prefixOn reports whether source prefixes are shown: by default only when
// the stream has several sources.
func (p *logPane) prefixOn() bool {
	if p.prefSet {
		return p.prefix
	}
	return len(p.sources) > 1
}

// ---- keys ------------------------------------------------------------------------

// capturing reports whether the search or filter input has focus.
func (p *logPane) capturing() bool { return p.inputMode != logInputNone }

// claims reports whether the pane uses a key the root would otherwise
// treat as global ("n" namespace, "c" context, "w" wide…).
func (p *logPane) claims(msg tea.KeyPressMsg) bool {
	km := p.env.Keys
	return p.capturing() || key.Matches(msg, km.LogNext, km.LogPrev, km.LogCopy, km.LogWrap, km.LogTimestamps,
		km.LogPrevious, km.LogPrefix, km.LogPause, km.LogFilter, km.LogEvents, km.LogExport)
}

// handleKey applies a key; ok is false when the pane does not use it.
func (p *logPane) handleKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	km := p.env.Keys
	if p.inputMode != logInputNone {
		return true, p.inputKey(msg)
	}
	switch {
	case key.Matches(msg, km.Filter):
		p.inputMode = logInputSearch
		p.input = input.New(p.env.Theme, "/ ", "search…")
		p.input.SetValue(p.search)
	case key.Matches(msg, km.LogFilter):
		p.inputMode = logInputFilter
		p.input = input.New(p.env.Theme, "& ", "regex or field=value filter…")
		p.input.SetValue(p.filterSrc)
	case key.Matches(msg, km.LogEvents):
		return true, p.toggleEvents()
	case key.Matches(msg, km.LogExport):
		p.inputMode = logInputExport
		p.input = input.New(p.env.Theme, "export: ", "file path…")
		p.input.SetValue(p.defaultExportPath())
	case key.Matches(msg, km.LogNext):
		p.nextMatch(1)
	case key.Matches(msg, km.LogPrev):
		p.nextMatch(-1)
	case key.Matches(msg, km.LogPause):
		p.togglePause()
	case key.Matches(msg, km.LogTimestamps):
		p.ts = !p.ts
	case key.Matches(msg, km.LogWrap):
		p.wrap = !p.wrap
	case key.Matches(msg, km.LogPrefix):
		p.prefix, p.prefSet = !p.prefixOn(), true
	case key.Matches(msg, km.LogPrevious):
		p.req.Previous = !p.req.Previous
		return true, p.start()
	case key.Matches(msg, km.LogCopy):
		return true, p.copyLines()
	case key.Matches(msg, km.Bottom):
		p.resumeFollow()
	case key.Matches(msg, km.Top):
		p.follow = false
		p.top = 0
	case key.Matches(msg, km.Down):
		p.scroll(1)
	case key.Matches(msg, km.Up):
		p.scroll(-1)
	case key.Matches(msg, km.PageDown):
		p.scroll(max(1, p.bodyHeight()/2))
	case key.Matches(msg, km.PageUp):
		p.scroll(-max(1, p.bodyHeight()/2))
	default:
		return false, nil
	}
	return true, nil
}

func (p *logPane) inputKey(msg tea.KeyPressMsg) tea.Cmd {
	switch msg.String() {
	case "esc":
		switch p.inputMode {
		case logInputSearch:
			p.setSearch("")
		case logInputFilter:
			p.setFilter("")
		}
		p.inputMode = logInputNone
		return nil
	case "enter":
		if p.inputMode == logInputFilter && p.filterErr != "" {
			return nil // keep editing an invalid pattern
		}
		if p.inputMode == logInputExport {
			path := strings.TrimSpace(p.input.Value())
			p.inputMode = logInputNone
			return p.exportLogs(path)
		}
		p.inputMode = logInputNone
		return nil
	}
	if p.input.Update(msg) {
		switch p.inputMode {
		case logInputSearch:
			p.setSearch(p.input.Value())
		case logInputFilter:
			p.setFilter(p.input.Value())
		}
	}
	return nil
}

func (p *logPane) paste(msg tea.PasteMsg) {
	if p.inputMode == logInputNone {
		return
	}
	if p.input.Update(msg) {
		switch p.inputMode {
		case logInputSearch:
			p.setSearch(p.input.Value())
		case logInputFilter:
			p.setFilter(p.input.Value())
		}
	}
}

func (p *logPane) handleMouse(msg tea.MouseMsg) {
	if w, ok := msg.(tea.MouseWheelMsg); ok {
		switch w.Button {
		case tea.MouseWheelDown:
			p.scroll(3)
		case tea.MouseWheelUp:
			p.scroll(-3)
		}
	}
}

// copyLines copies the visible (filtered) lines, most recent last.
func (p *logPane) copyLines() tea.Cmd {
	n := p.visLen()
	if n == 0 {
		return msgs.Cmd(msgs.Toast{Level: 2, Text: "No log line to copy"})
	}
	var parts []string
	size := 0
	for i := n - 1; i >= 0 && size < maxCopyBytes; i-- {
		l := &p.lines[p.visAt(i)]
		parts = append(parts, l.Text)
		size += len(l.Text) + 1
	}
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	what := "lines"
	if p.hasFilter() {
		what = "filtered lines"
	}
	return tea.Batch(tea.SetClipboard(strings.Join(parts, "\n")+"\n"),
		msgs.Cmd(msgs.Toast{Level: 1, Text: fmt.Sprintf("Copied %d %s to the clipboard", len(parts), what)}))
}

func (p *logPane) keyHelp() []key.Binding {
	km := p.env.Keys
	if p.inputMode != logInputNone {
		return []key.Binding{
			key.NewBinding(key.WithKeys("enter"), key.WithHelp(km.Label("enter"), "apply")),
			key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "clear")),
		}
	}
	pause := km.LogPause
	if p.paused {
		pause.SetHelp(pause.Help().Key, "resume")
	}
	out := []key.Binding{withDesc(km.Filter, "search")}
	if p.needle != "" {
		out = append(out, km.LogNext)
	}
	out = append(out, km.LogFilter, pause)
	if !p.follow {
		out = append(out, withDesc(km.Bottom, "follow"))
	}
	prev := km.LogPrevious
	if p.req.Previous {
		prev.SetHelp(prev.Help().Key, "current")
	}
	return append(out, prev, km.LogTimestamps, km.LogWrap)
}

func withDesc(b key.Binding, desc string) key.Binding {
	b.SetHelp(b.Help().Key, desc)
	return b
}

// ---- rendering ----------------------------------------------------------------

// sourceSummary is "3 sources · 2 streaming · 1 error" (plain).
func (p *logPane) sourceSummary() (text string, h int) {
	if len(p.sources) == 0 {
		return "", 0
	}
	counts := map[logs.SourceState]int{}
	for _, s := range p.sources {
		counts[s.State]++
	}
	parts := []string{plural(len(p.sources), "source")}
	for _, st := range []logs.SourceState{logs.SourceStreaming, logs.SourceConnecting, logs.SourceEnded, logs.SourceError} {
		if n := counts[st]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, stateWord(st)))
		}
	}
	return strings.Join(parts, " · "), counts[logs.SourceError]
}

func stateWord(st logs.SourceState) string {
	switch st {
	case logs.SourceStreaming:
		return "streaming"
	case logs.SourceConnecting:
		return "connecting"
	case logs.SourceEnded:
		return "ended"
	default:
		return "error"
	}
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// status is the mode summary for a footer: FOLLOW / PAUSED / position.
func (p *logPane) status() string {
	th := p.env.Theme
	var parts []string
	switch {
	case p.paused:
		s := th.Icons.Pause + " paused"
		if n := len(p.held); n > 0 {
			s += fmt.Sprintf(" · %d buffered", n)
		}
		parts = append(parts, s)
	case p.follow:
		parts = append(parts, th.Icons.Follow+" following")
	default:
		s := fmt.Sprintf("line %d/%d", min(p.top+1, p.visLen()), p.visLen())
		if p.unseen > 0 {
			s += fmt.Sprintf(" · %d new", p.unseen)
		}
		parts = append(parts, s)
	}
	if p.needle != "" {
		parts = append(parts, fmt.Sprintf("“%s”", p.search))
	}
	if p.dropped > 0 {
		parts = append(parts, fmt.Sprintf("%d dropped", p.dropped))
	}
	return strings.Join(parts, " · ")
}

// flags are the active toggles ("previous", "filter /re/", "wrap"…).
func (p *logPane) flags() []string {
	var out []string
	if p.req.Previous {
		out = append(out, "previous")
	}
	if p.hasFilter() {
		out = append(out, p.env.Theme.Icons.Filter+p.filterSrc+p.env.Theme.Icons.Filter)
	}
	if p.showEvents {
		out = append(out, "events")
	}
	if p.ts {
		out = append(out, "timestamps")
	}
	if !p.wrap {
		out = append(out, "nowrap")
	}
	return out
}

// prefixes computes the display prefix of every source: the container when
// all sources share one pod, the pod when each pod has one container,
// "pod/container" otherwise, led by "namespace/" when the sources span
// several namespaces; long pod names keep their distinctive end.
func (p *logPane) prefixes(maxW int) (map[int]string, int) {
	pods, ctrs, nss := map[string]int{}, map[string]bool{}, map[string]bool{}
	for _, s := range p.sources {
		pods[s.Namespace+"/"+s.Pod]++
		ctrs[s.Container] = true
		nss[s.Namespace] = true
	}
	multiNS := len(nss) > 1
	onePod := len(pods) == 1
	oneCtrEach := true
	for _, n := range pods {
		if n > 1 {
			oneCtrEach = false
		}
	}
	out := make(map[int]string, len(p.sources))
	w := 0
	for _, s := range p.sources {
		var txt string
		switch {
		case onePod:
			txt = s.Container
		case oneCtrEach:
			txt = s.Pod
		default:
			txt = s.Pod + "/" + s.Container
		}
		if multiNS && s.Namespace != "" {
			txt = s.Namespace + "/" + txt
			if textutil.Width(txt) > maxW {
				// Keep the namespace and the distinctive end of the name.
				ns := s.Namespace + "/"
				rest := strings.TrimPrefix(txt, ns)
				if room := maxW - textutil.Width(ns) - 1; room >= 6 {
					txt = ns + p.env.Theme.Icons.Ellipsis + tail(rest, room)
				}
			}
		}
		if textutil.Width(txt) > maxW {
			txt = p.env.Theme.Icons.Ellipsis + tail(txt, maxW-1)
		}
		out[s.Index] = txt
		w = max(w, textutil.Width(txt))
	}
	return out, w
}

func tail(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

// view renders the pane body in exactly w×h.
func (p *logPane) view(w, h int) string {
	th := p.env.Theme
	s := &th.S
	p.height = h
	var out []string
	if p.inputMode != logInputNone {
		line := p.input.View(w, true)
		if p.filterErr != "" && p.inputMode == logInputFilter {
			msg := " " + th.Icons.Error + " " + p.filterErr
			line = textutil.TruncateStyled(p.input.View(max(10, w-textutil.Width(msg)), true), w, "") + s.Danger.Render(msg)
		}
		out = append(out, line)
	}
	bodyH := p.bodyHeight()
	n := p.visLen()
	if n == 0 {
		out = append(out, p.emptyLines(w, bodyH)...)
		return textutil.Fit(strings.Join(out, "\n"), w, h)
	}

	showPrefix := p.prefixOn()
	pfx, pw := map[int]string(nil), 0
	if showPrefix {
		limit := 28
		if p.compact {
			limit = 16
		}
		pfx, pw = p.prefixes(min(limit, max(6, w/3)))
	}
	tsW := 0
	if p.ts {
		tsW = len("15:04:05.000") + 1
	}
	gutterW := tsW
	if showPrefix {
		gutterW += pw + 3 // "prefix │ "
	}
	textW := max(8, w-gutterW)

	// Rows of one line: gutter on the first row, indentation on the others.
	rowsOf := func(li int) []string {
		l := &p.lines[li]
		text := expandTabs(l.Text)
		parts := p.renderLineParts(l, li, text, textW)
		if len(parts) == 0 {
			parts = []string{""}
		}
		rows := make([]string, len(parts))
		for k, part := range parts {
			var g strings.Builder
			if p.ts {
				if k == 0 && !l.Time.IsZero() {
					g.WriteString(s.Faint.Render(l.Time.In(p.env.Now().Location()).Format("15:04:05.000")))
					g.WriteByte(' ')
				} else {
					g.WriteString(strings.Repeat(" ", tsW))
				}
			}
			if showPrefix {
				label := ""
				if k == 0 && l.Source >= 0 {
					label = pfx[l.Source]
				}
				g.WriteString(th.LogSourceStyle(l.Source).Render(textutil.Pad(label, pw, false, "")))
				g.WriteString(" " + s.Faint.Render(th.Icons.Box.V) + " ")
			}
			rows[k] = g.String() + part
		}
		return rows
	}

	var rows []string
	if p.showEvents && len(p.eventLines) > 0 {
		merged := p.mergeEventsForView()
		renderEv := func(el *logs.Line) []string {
			text := expandTabs(el.Text)
			parts := p.renderLineParts(el, -2, text, textW)
			outRows := make([]string, len(parts))
			for k, part := range parts {
				var g strings.Builder
				if p.ts {
					if k == 0 && !el.Time.IsZero() {
						g.WriteString(s.Faint.Render(el.Time.In(p.env.Now().Location()).Format("15:04:05.000")))
						g.WriteByte(' ')
					} else {
						g.WriteString(strings.Repeat(" ", tsW))
					}
				}
				if showPrefix {
					lbl := ""
					if k == 0 {
						lbl = "event"
					}
					g.WriteString(th.HealthStyle(render.HealthWarn).Render(textutil.Pad(lbl, pw, false, "")))
					g.WriteString(" " + s.Faint.Render(th.Icons.Box.V) + " ")
				}
				outRows[k] = g.String() + part
			}
			return outRows
		}
		allRows := make([][]string, 0, len(merged))
		for _, item := range merged {
			if item.ev != nil {
				allRows = append(allRows, renderEv(item.ev))
			} else {
				allRows = append(allRows, rowsOf(item.li))
			}
		}
		if p.follow {
			total := 0
			for i := len(allRows) - 1; i >= 0 && total < bodyH; i-- {
				total += len(allRows[i])
				rows = append(allRows[i], rows...)
			}
			if over := len(rows) - bodyH; over > 0 {
				rows = rows[over:]
			}
			p.shownTop, p.shownEnd = max(0, n-bodyH), n
			p.top = p.shownTop
		} else {
			flat := make([]string, 0, bodyH)
			for _, grp := range allRows {
				flat = append(flat, grp...)
			}
			start := min(p.top, max(0, len(flat)-1))
			end := min(len(flat), start+bodyH)
			rows = flat[start:end]
			p.shownTop, p.shownEnd = p.top, min(n, p.top+len(rows))
		}
		out = append(out, rows...)
		return textutil.Fit(strings.Join(out, "\n"), w, h)
	}
	if p.follow {
		// Bottom-anchored: walk back from the last line until the screen is full.
		start := n
		var acc [][]string
		total := 0
		for i := n - 1; i >= 0 && total < bodyH; i-- {
			r := rowsOf(p.visAt(i))
			acc = append(acc, r)
			total += len(r)
			start = i
		}
		for i := len(acc) - 1; i >= 0; i-- {
			rows = append(rows, acc[i]...)
		}
		if over := len(rows) - bodyH; over > 0 {
			rows = rows[over:]
		}
		p.shownTop, p.shownEnd = start, n
		p.top = start
	} else {
		p.clampTop()
		i := p.top
		for ; i < n && len(rows) < bodyH; i++ {
			rows = append(rows, rowsOf(p.visAt(i))...)
		}
		if len(rows) > bodyH {
			rows = rows[:bodyH]
		}
		p.shownTop, p.shownEnd = p.top, i
	}
	out = append(out, rows...)
	return textutil.Fit(strings.Join(out, "\n"), w, h)
}

// styleText styles the text part of a line: System lines muted and
// italic, search matches highlighted (the current match reversed).
func (p *logPane) styleText(l *logs.Line, li int, part string) string {
	th := p.env.Theme
	s := &th.S
	base := s.Base
	if l.System {
		base = s.LogSystem
	}
	if p.needle == "" || part == "" {
		return base.Render(part)
	}
	hl := s.Match
	if li == p.match {
		hl = s.Match.Reverse(true)
	}
	lower := strings.ToLower(part)
	var b strings.Builder
	i := 0
	for {
		j := strings.Index(lower[i:], p.needle)
		if j < 0 || len(lower) != len(part) {
			b.WriteString(base.Render(part[i:]))
			break
		}
		j += i
		b.WriteString(base.Render(part[i:j]))
		b.WriteString(hl.Render(part[j : j+len(p.needle)]))
		i = j + len(p.needle)
		if i >= len(part) {
			break
		}
	}
	return b.String()
}

func (p *logPane) emptyLines(w, h int) []string {
	th := p.env.Theme
	s := &th.S
	var head, text string
	switch {
	case errors.Is(p.err, engine.ErrNoLogTarget):
		head, text = s.Muted.Render("No logs"), "It selects no pods."
	case p.err != nil:
		head, text = s.Danger.Render(th.Icons.Error+" Cannot stream logs"), p.err.Error()
	case p.starting:
		head = s.Accent.Render(p.env.SpinnerFrame()) + " " + s.Muted.Render("Connecting…")
	case p.hasFilter() && len(p.lines) > 0:
		head = s.Muted.Render(fmt.Sprintf("No line matches %s (%d hidden)", p.filterSrc, len(p.lines)))
	case p.ended:
		head = s.Muted.Render("The stream ended without output")
	case len(p.req.Targets) == 0:
		head = s.Muted.Render("Select a pod, container or workload")
	default:
		head = s.Muted.Render("Waiting for log lines…")
		if sum, _ := p.sourceSummary(); sum != "" {
			text = sum
		}
	}
	lines := make([]string, 0, h)
	for range max(0, h/3-1) {
		lines = append(lines, "")
	}
	lines = append(lines, centerStyled(head, w))
	if text != "" {
		for _, l := range textutil.Wrap(text, max(10, w-6)) {
			lines = append(lines, s.Muted.Render(textutil.Center(l, w)))
		}
	}
	return lines
}

// expandTabs replaces tabs with spaces to the next multiple of 8 (the
// engine keeps tabs in sanitized lines; widths need them expanded).
func expandTabs(s string) string {
	if !strings.Contains(s, "\t") {
		return s
	}
	var b strings.Builder
	col := 0
	for _, r := range s {
		if r == '\t' {
			n := 8 - col%8
			b.WriteString(strings.Repeat(" ", n))
			col += n
			continue
		}
		b.WriteRune(r)
		col += textutil.Width(string(r))
	}
	return b.String()
}

// sourceStateLine renders the per-source states compactly for headers:
// "● api-x/api  ✗ api-y/api".
func (p *logPane) sourceStateLine(w int) string {
	th := p.env.Theme
	s := &th.S
	var b strings.Builder
	used := 0
	for _, src := range p.sources {
		glyph, st := th.Icons.Health[1], th.HealthStyle(1)
		switch src.State {
		case logs.SourceConnecting:
			glyph, st = th.Icons.Health[2], th.HealthStyle(2)
		case logs.SourceEnded:
			glyph, st = th.Icons.Health[4], th.HealthStyle(4)
		case logs.SourceError:
			glyph, st = th.Icons.Health[3], th.HealthStyle(3)
		}
		label := src.Pod + "/" + src.Container
		item := st.Render(glyph) + " " + th.LogSourceStyle(src.Index).Render(label)
		iw := 2 + textutil.Width(label)
		if src.State == logs.SourceError && src.Err != "" {
			item += s.Danger.Render(" (" + src.Err + ")")
			iw += textutil.Width(src.Err) + 3
		}
		if used > 0 {
			if used+2+iw > w {
				b.WriteString(s.Faint.Render("  " + th.Icons.Ellipsis))
				break
			}
			b.WriteString("  ")
			used += 2
		}
		b.WriteString(item)
		used += iw
	}
	return textutil.TruncateStyled(b.String(), w, th.Icons.Ellipsis)
}
