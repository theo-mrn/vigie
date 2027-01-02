package views

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/apps"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/logs"
	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/components/panel"
	"github.com/theo-mrn/vigie/internal/tui/components/sparkline"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// IDs of the application screens (ADR 0016): the same applications as
// cards, over time, and as the path requests take.
const (
	ViewApps     = "apps"
	ViewTimeline = "timeline"
	ViewFlow     = "flow"
)

// AppScreen is one of the application screens. They replace each other
// and keep the application under the cursor; they show the problems
// themselves, so the drawer is hidden.
type AppScreen interface {
	View
	ScreenID() string
	AppKey() string
	SelectApp(key string)
}

// NextAppScreen is the screen after id: cards, timeline, flow, cards.
func NextAppScreen(id string) string {
	all := []string{ViewApps, ViewTimeline, ViewFlow}
	return all[(slices.Index(all, id)+1)%len(all)]
}

// appsBase is what the application screens share: the report, the
// application under the cursor, and the last words of crashed pods.
type appsBase struct {
	env *Env
	id  int
	rep engine.AppsReport
	cur string // apps.Key of the application under the cursor
	// crash holds the last meaningful line of the previous instance of a
	// crashed pod, by crashKey ("" while it is being read, or none).
	crash map[string]string
}

func newAppsBase(env *Env) appsBase {
	return appsBase{env: env, id: env.NewID(), crash: map[string]string{}}
}

// crashMsg is the answer to readCrash.
type crashMsg struct {
	viewID    int
	key, line string
}

// ID implements View.
func (b *appsBase) ID() int { return b.id }

// Capturing implements View.
func (b *appsBase) Capturing() bool { return false }

// Busy implements View.
func (b *appsBase) Busy() bool { return !b.rep.Synced }

// Close implements View (only caches are read; log reads end by themselves).
func (b *appsBase) Close() {}

// Init implements View.
func (b *appsBase) Init() tea.Cmd { return b.reload() }

// Resume re-reads the data when the screen is back on top.
func (b *appsBase) Resume() tea.Cmd { return b.reload() }

// AppKey implements AppScreen.
func (b *appsBase) AppKey() string { return b.cur }

// SelectApp implements AppScreen.
func (b *appsBase) SelectApp(k string) { b.cur = k }

// index is the application under the cursor (0 when it is gone).
func (b *appsBase) index() int {
	return max(0, slices.IndexFunc(b.rep.Apps, func(a apps.App) bool { return apps.Key(a.Ref) == b.cur }))
}

func (b *appsBase) app() *apps.App {
	if len(b.rep.Apps) == 0 {
		return nil
	}
	return &b.rep.Apps[b.index()]
}

func (b *appsBase) moveTo(i int) {
	if n := len(b.rep.Apps); n > 0 {
		b.cur = apps.Key(b.rep.Apps[min(max(i, 0), n-1)].Ref)
	}
}

func (b *appsBase) reload() tea.Cmd {
	b.rep = b.env.Engine.Apps(b.env.Namespace)
	if b.cur == "" {
		b.moveTo(0)
	}
	return b.readCrashes()
}

// ---- last words of crashed pods -------------------------------------------

// maxCrashReads bounds the logs read by one screen at a refresh.
const maxCrashReads = 4

// crashed is the pod to read the previous logs of, for an application
// whose pods start and stop.
func crashed(a *apps.App) (apps.Pod, bool) {
	if a.Problem == nil {
		return apps.Pod{}, false
	}
	for _, p := range a.Pods {
		if p.Severity > 0 && (p.Restarts > 0 || p.Status == "CrashLoopBackOff") {
			return p, true
		}
	}
	return apps.Pod{}, false
}

func crashKey(p apps.Pod) string { return fmt.Sprintf("%s/%d", apps.Key(p.Ref), p.Restarts) }

// readCrashes reads, once per crash, the last line of the pods that crash.
func (b *appsBase) readCrashes() tea.Cmd {
	var cmds []tea.Cmd
	for i := range b.rep.Apps {
		p, ok := crashed(&b.rep.Apps[i])
		if !ok {
			continue
		}
		k := crashKey(p)
		if _, done := b.crash[k]; done {
			continue
		}
		b.crash[k] = ""
		eng, ctx, id, ref := b.env.Engine, b.env.Ctx, b.id, p.Ref
		cmds = append(cmds, func() tea.Msg {
			return crashMsg{viewID: id, key: k, line: lastWords(ctx, eng, ref)}
		})
		if len(cmds) == maxCrashReads {
			break
		}
	}
	return tea.Batch(cmds...)
}

var failureWord = regexp.MustCompile(`(?i)\b(fatal|panic|error|exception|refused|denied|failed)\b`)

// lastWords is the line that best says why the previous instance of a pod
// stopped: its last line about a failure, else its last line.
func lastWords(ctx context.Context, eng engine.Engine, pod resource.Ref) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	st, err := eng.Logs(ctx, logs.Request{Targets: []resource.Ref{pod}, Previous: true, TailLines: 40})
	if err != nil {
		return ""
	}
	defer st.Close()
	for {
		srcs := st.Sources()
		if len(srcs) > 0 && !slices.ContainsFunc(srcs, func(s logs.Source) bool {
			return s.State == logs.SourceConnecting || s.State == logs.SourceStreaming
		}) {
			break
		}
		select {
		case <-ctx.Done():
		case _, open := <-st.Notify():
			if open {
				continue
			}
		}
		break
	}
	lines, _, _ := st.Since(0)
	texts := make([]string, 0, len(lines))
	for _, l := range lines {
		if !l.System {
			texts = append(texts, l.Text)
		}
	}
	return telling(texts)
}

// telling picks, among the last lines of a container, the one that says
// most about why it stopped.
func telling(lines []string) string {
	last := ""
	for _, l := range slices.Backward(lines) {
		text := strings.TrimSpace(textutil.Clean(l))
		// The kubelet answers with this line when the logs are gone.
		if text == "" || strings.HasPrefix(text, "unable to retrieve container logs for ") {
			continue
		}
		if failureWord.MatchString(text) {
			return text
		}
		if last == "" {
			last = text
		}
	}
	return last
}

// words is the last line of an application's crashed pod ("" when unknown).
func (b *appsBase) words(a *apps.App) string {
	if p, ok := crashed(a); ok {
		return b.crash[crashKey(p)]
	}
	return ""
}

// ---- shared behavior --------------------------------------------------------

// update handles what every screen handles alike.
func (b *appsBase) update(msg tea.Msg) (tea.Cmd, bool) {
	switch m := msg.(type) {
	case TickMsg:
		return b.reload(), true
	case crashMsg:
		if m.viewID == b.id {
			b.crash[m.key] = m.line
		}
		return nil, true
	}
	return nil, false
}

// objectSelection makes the actions apply to ref.
func (b *appsBase) objectSelection(ref resource.Ref) Selection {
	k, ok := b.env.Engine.LookupKind(ref.Kind)
	if !ok {
		return refSelection(ref)
	}
	return Selection{Kind: k, HasKind: true, Refs: []resource.Ref{ref}, Current: &ref}
}

func (b *appsBase) selection() Selection {
	if a := b.app(); a != nil {
		return b.objectSelection(a.Ref)
	}
	return Selection{}
}

// objectKey handles the keys that act on an object: open, logs, actions.
func (b *appsBase) objectKey(msg tea.KeyPressMsg, sel Selection) tea.Cmd {
	km := b.env.Keys
	if key.Matches(msg, km.Back) {
		return msgs.Cmd(msgs.Pop{})
	}
	if sel.Current == nil {
		return nil
	}
	if key.Matches(msg, km.Enter) {
		return openObject(b.env, *sel.Current, "")
	}
	if sel.HasKind {
		if d, ok := km.MatchAction(msg, b.env.Engine.Actions(sel.Kind)); ok {
			return msgs.Cmd(msgs.RunAction{Action: d})
		}
	}
	switch {
	case key.Matches(msg, km.Logs) && msgs.Loggable(sel.Current.Kind):
		return msgs.Cmd(msgs.OpenLogs{Targets: []resource.Ref{*sel.Current}})
	case key.Matches(msg, km.YAML):
		return openObject(b.env, *sel.Current, TabYAML)
	case key.Matches(msg, km.Security):
		return openObject(b.env, *sel.Current, TabSecurity)
	}
	return nil
}

// objectHelp are the bindings of objectKey worth showing.
func (b *appsBase) objectHelp(sel Selection) []key.Binding {
	km := b.env.Keys
	if sel.Current == nil {
		return []key.Binding{km.Back}
	}
	out := []key.Binding{km.Enter}
	if msgs.Loggable(sel.Current.Kind) {
		out = append(out, km.Logs)
	}
	if sel.HasKind {
		for _, d := range b.env.Engine.Actions(sel.Kind) {
			if bind := km.ActionBinding(d); len(out) < 5 && bind.Enabled() && len(bind.Keys()) > 0 {
				out = append(out, bind)
			}
		}
	}
	return out
}

func appHealth(a *apps.App) render.Health {
	switch {
	case a.Severity() == problems.Critical:
		return render.HealthBad
	case a.Severity() == problems.Warning:
		return render.HealthWarn
	case a.Desired == 0:
		return render.HealthDone
	}
	return render.HealthOK
}

func podHealth(p apps.Pod) render.Health {
	switch {
	case p.Severity == problems.Critical:
		return render.HealthBad
	case p.Severity == problems.Warning || !p.Ready:
		return render.HealthWarn
	}
	return render.HealthOK
}

// name is the name of an object, with its namespace when several are shown.
func (b *appsBase) name(r resource.Ref) string {
	if b.env.Namespace == engine.AllNamespaces && r.Namespace != "" {
		return r.Namespace + "/" + r.Name
	}
	return r.Name
}

// reason is why an application has a problem: its last words, else what
// the detector says.
func (b *appsBase) reason(a *apps.App) string {
	if w := b.words(a); w != "" {
		return w
	}
	if a.Problem != nil {
		return textutil.Clean(a.Problem.Message)
	}
	return ""
}

func (b *appsBase) since(a *apps.App) string {
	if a.Problem == nil || a.Problem.Since.IsZero() {
		return ""
	}
	return "for " + render.FormatAge(a.Problem.Since, b.env.Now())
}

// appUsage is the CPU and memory of the pods of an application, summed.
type appUsage struct {
	ok       bool
	cpu, mem []float64
}

func (b *appsBase) usage(a *apps.App) appUsage {
	var u appUsage
	for _, p := range a.Pods {
		m, ok := b.env.Engine.Metrics(p.Ref)
		if !ok {
			continue
		}
		u.ok = true
		if n := len(m.History); n > len(u.cpu) { // aligned on the newest sample
			pad := make([]float64, n-len(u.cpu))
			u.cpu, u.mem = append(slices.Clone(pad), u.cpu...), append(pad, u.mem...)
		}
		off := len(u.cpu) - len(m.History)
		for i, s := range m.History {
			u.cpu[off+i] += float64(s.CPUMilli)
			u.mem[off+i] += float64(s.MemoryBytes)
		}
	}
	return u
}

func last(v []float64) int64 {
	if len(v) == 0 {
		return 0
	}
	return int64(v[len(v)-1])
}

// spark is a usage curve of exactly w columns and h lines.
func spark(th *theme.Theme, v []float64, w, h int, floor float64, health render.Health) []string {
	if len(v) > 0 && len(v) < w { // stretched to the width
		s := make([]float64, w)
		for i := range s {
			s[i] = v[i*len(v)/w]
		}
		v = s
	}
	out := sparkline.Render(v, w, h, sparkline.Scale(v, floor), sparkLevels(th))
	for i := range out {
		out[i] = areaStyle(th, health).Render(out[i])
	}
	return out
}

// card draws a block of w×h: body lines on a background that tells its
// health, a rail on the left. Themes without backgrounds get a box.
func card(th *theme.Theme, w, h int, health render.Health, selected bool, body []string) []string {
	if !th.Flat {
		title := ""
		if health == render.HealthBad || health == render.HealthWarn {
			title = th.HealthBadge(health)
		}
		return strings.Split(panel.Render(th, panel.Box{Width: w, Height: h, Title: title, Focused: selected, Body: strings.Join(body, "\n")}), "\n")
	}
	tint, rail := theme.TintCard, " "
	switch health {
	case render.HealthOK:
		rail = th.S.ChartArea.Render(th.Icons.Cursor)
	case render.HealthBad:
		tint, rail = theme.TintBad, th.HealthStyle(health).Render(th.Icons.Cursor)
	case render.HealthWarn:
		tint, rail = theme.TintWarn, th.HealthStyle(health).Render(th.Icons.Cursor)
	}
	if selected {
		rail = th.S.Accent.Render(th.Icons.Cursor)
		if tint == theme.TintCard {
			tint = theme.TintCursor
		}
	}
	lines := make([]string, h)
	for i := range lines {
		lines[i] = rail
		if j := i - 1; j >= 0 && j < len(body) && i < h-1 {
			lines[i] += " " + textutil.TruncateStyled(body[j], w-4, th.Icons.Ellipsis)
		}
	}
	return strings.Split(th.Paint(strings.Join(lines, "\n"), w, tint), "\n")
}

// message is the body of a screen that has nothing to draw.
func (b *appsBase) message(w, h int) string {
	th := b.env.Theme
	text := "No application here: no Deployment, StatefulSet or DaemonSet"
	switch {
	case !b.rep.Synced:
		text = b.env.SpinnerFrame() + " Loading applications…"
	case len(b.rep.Unreadable) > 0:
		text = "Not readable with your permissions: " + strings.Join(b.rep.Unreadable, ", ")
	}
	return th.Paint(textutil.Fit("\n  "+th.S.Muted.Render(text), w, h), w, theme.TintCanvas)
}

// summary is "2 failing · 1 to watch · 4 healthy · 3 pods outside applications".
func (b *appsBase) summary() string {
	th := b.env.Theme
	n := map[render.Health]int{}
	for i := range b.rep.Apps {
		n[appHealth(&b.rep.Apps[i])]++
	}
	var parts []string
	for _, p := range []struct {
		h    render.Health
		text string
	}{{render.HealthBad, "failing"}, {render.HealthWarn, "to watch"}, {render.HealthOK, "healthy"}, {render.HealthDone, "scaled to zero"}} {
		if n[p.h] > 0 {
			parts = append(parts, th.HealthStyle(p.h).Render(fmt.Sprintf("%s %d %s", th.Icons.HealthGlyph(p.h), n[p.h], p.text)))
		}
	}
	if b.rep.Loose > 0 {
		parts = append(parts, th.S.Faint.Render(plural(b.rep.Loose, "pod")+" outside applications"))
	}
	if len(b.rep.Unreadable) > 0 {
		parts = append(parts, th.S.Faint.Render("not readable: "+strings.Join(b.rep.Unreadable, ", ")))
	}
	return strings.Join(parts, "   ")
}

// ---- cards -------------------------------------------------------------------

// AppsView shows one card per application, the ones in trouble first and
// larger: what is wrong, since when, which pods.
type AppsView struct {
	appsBase
	offset int
	cards  []appCard // of the last frame, by application
}

type appCard struct {
	rect
	row int
}

const (
	bigCardW, bigCardH     = 58, 9
	smallCardW, smallCardH = 30, 6
	cardGap                = 2
)

// NewAppsView returns the cards of the current namespace.
func NewAppsView(env *Env) *AppsView { return &AppsView{appsBase: newAppsBase(env)} }

// Title implements View.
func (v *AppsView) Title() string { return "Apps" }

// ScreenID implements AppScreen.
func (v *AppsView) ScreenID() string { return ViewApps }

// Selection implements View.
func (v *AppsView) Selection() Selection { return v.selection() }

// KeyHelp implements View.
func (v *AppsView) KeyHelp() []key.Binding { return v.objectHelp(v.selection()) }

// Update implements View.
func (v *AppsView) Update(msg tea.Msg) (View, tea.Cmd) {
	if cmd, ok := v.update(msg); ok {
		return v, cmd
	}
	km := v.env.Keys
	switch m := msg.(type) {
	case tea.KeyPressMsg:
		i := v.index()
		switch {
		case m.String() == "left":
			v.moveTo(i - 1)
		case m.String() == "right":
			v.moveTo(i + 1)
		case key.Matches(m, km.Up):
			v.moveRow(-1)
		case key.Matches(m, km.Down):
			v.moveRow(1)
		case key.Matches(m, km.PageUp):
			v.moveRow(-3)
		case key.Matches(m, km.PageDown):
			v.moveRow(3)
		case key.Matches(m, km.Top):
			v.moveTo(0)
		case key.Matches(m, km.Bottom):
			v.moveTo(len(v.rep.Apps) - 1)
		default:
			cmd := v.objectKey(m, v.selection())
			return v, cmd
		}
	case tea.MouseWheelMsg:
		if m.Button == tea.MouseWheelUp {
			v.moveRow(-1)
		} else {
			v.moveRow(1)
		}
	case tea.MouseClickMsg:
		for i, c := range v.cards {
			if c.contains(m.X, m.Y) {
				v.moveTo(i)
			}
		}
	}
	return v, nil
}

// moveRow moves d rows of cards up or down, to the nearest card.
func (v *AppsView) moveRow(d int) {
	i := v.index()
	if i >= len(v.cards) {
		return
	}
	from := v.cards[i]
	want := min(max(from.row+d, 0), v.cards[len(v.cards)-1].row)
	best, dist := i, 1<<30
	for j, c := range v.cards {
		if gap := abs(c.x + c.w/2 - from.x - from.w/2); c.row == want && gap < dist {
			best, dist = j, gap
		}
	}
	v.moveTo(best)
}

func abs(n int) int { return max(n, -n) }

// layout places the cards for a width: rows of large cards for the
// applications in trouble, then rows of small ones.
func (v *AppsView) layout(w int) (total int) {
	v.cards = v.cards[:0]
	big := 0
	for i := range v.rep.Apps {
		if v.rep.Apps[i].Severity() > 0 {
			big++
		}
	}
	y, row := 0, 0
	place := func(n, minW, maxCols, h int) {
		cols := min(maxCols, max(1, (w+cardGap)/(minW+cardGap)))
		if n < cols && n > 0 && h == bigCardH {
			cols = n
		}
		for i := range n {
			c := i % cols
			x0, x1 := c*(w+cardGap)/cols, (c+1)*(w+cardGap)/cols-cardGap
			v.cards = append(v.cards, appCard{rect: rect{x: x0, y: y, w: x1 - x0, h: h}, row: row})
			if c == cols-1 || i == n-1 {
				y += h + 1
				row++
			}
		}
	}
	place(big, bigCardW, 3, bigCardH)
	place(len(v.rep.Apps)-big, smallCardW, 6, smallCardH)
	return max(0, y-1)
}

// View implements View.
func (v *AppsView) View(w, h int) string {
	if w <= 0 || h <= 0 {
		return ""
	}
	if len(v.rep.Apps) == 0 {
		return v.message(w, h)
	}
	th := v.env.Theme
	const top = 2 // the summary line and a blank one
	iw, ih := max(1, w-4), max(1, h-top)
	total := v.layout(iw)
	c := v.cards[v.index()]
	if c.y < v.offset {
		v.offset = c.y
	}
	if c.y+c.h > v.offset+ih {
		v.offset = c.y + c.h - ih
	}
	v.offset = max(0, min(v.offset, total-ih))

	lines := make([]string, ih)
	for i := range v.cards {
		c := &v.cards[i]
		if c.y+c.h > v.offset && c.y < v.offset+ih { // others cost nothing
			for j, l := range v.card(&v.rep.Apps[i], c.w, c.h, i == v.index()) {
				if y := c.y - v.offset + j; y >= 0 && y < ih {
					lines[y] = textutil.PadStyled(lines[y], c.x) + l
				}
			}
		}
		c.x, c.y = c.x+2, c.y-v.offset+top // on screen, for the mouse
	}
	body := v.summary()
	if hidden := total - v.offset - ih; hidden > 0 {
		body = spread(body, th.S.Faint.Render(th.Icons.SortDesc+" more below"), iw, th.Icons.Ellipsis)
	}
	return th.Paint(textutil.Fit("  "+body+"\n\n  "+strings.Join(lines, "\n  "), w, h), w, theme.TintCanvas)
}

func (v *AppsView) card(a *apps.App, w, h int, selected bool) []string {
	th := v.env.Theme
	s := &th.S
	iw := w - 4
	health := appHealth(a)
	name := s.Bold.Render(v.name(a.Ref))
	u := v.usage(a)
	half := (iw - 3) / 2
	if a.Severity() == 0 {
		body := []string{spread(name, v.podDots(a, iw/2), iw, th.Icons.Ellipsis)}
		if !u.ok {
			return card(th, w, h, health, selected, append(body, "", "", s.Faint.Render("no metrics")))
		}
		body = append(body, spark(th, u.cpu, iw, 2, 10, health)...)
		return card(th, w, h, health, selected, append(body,
			spread(formatCPU(last(u.cpu))+s.Muted.Render(" cpu"), formatMemory(last(u.mem)), iw, th.Icons.Ellipsis)))
	}
	pr := a.Problem
	st := th.HealthStyle(health)
	detail := textutil.Clean(pr.Message)
	why := v.reason(a)
	if why == detail {
		detail = ""
	}
	body := []string{
		spread(name+"   "+st.Bold(true).Render(pr.Status), s.Muted.Render(v.since(a)), iw, th.Icons.Ellipsis),
		textutil.TruncateStyled(why, iw, th.Icons.Ellipsis),
		s.Muted.Render(textutil.Truncate(detail, iw, th.Icons.Ellipsis)),
		"",
		v.podNames(a, iw),
	}
	if u.ok {
		cell := func(label, val string, series []float64, floor float64, cw int) string {
			head := s.Muted.Render(label+" ") + val + " "
			room := cw - textutil.StyledWidth(head)
			if room < 4 {
				return textutil.PadStyled(head, cw)
			}
			return textutil.PadStyled(head+spark(th, series, room, 1, floor, health)[0], cw)
		}
		body = append(body, cell("CPU", formatCPU(last(u.cpu)), u.cpu, 10, half)+"   "+
			cell("Memory", formatMemory(last(u.mem)), u.mem, 16<<20, half))
	} else {
		body = append(body, s.Faint.Render("no metrics"))
	}
	if selected {
		var keys []string
		for _, b := range v.objectHelp(v.selection()) {
			keys = append(keys, s.Bold.Render(b.Help().Key)+" "+s.Muted.Render(b.Help().Desc))
		}
		body = append(body, textutil.TruncateStyled(strings.Join(keys, "   "), iw, th.Icons.Ellipsis))
	}
	return card(th, w, h, health, selected, body)
}

// podDots is one glyph per pod, or a count when they do not fit.
func (v *AppsView) podDots(a *apps.App, w int) string {
	th := v.env.Theme
	if a.Desired == 0 && len(a.Pods) == 0 {
		return th.S.Faint.Render("scaled to zero")
	}
	if 2*len(a.Pods) > w || len(a.Pods) == 0 {
		return th.S.Muted.Render(fmt.Sprintf("%d/%d ready", a.Ready, a.Desired))
	}
	out := make([]string, len(a.Pods))
	for i, p := range a.Pods {
		out[i] = th.HealthBadge(podHealth(p))
	}
	return strings.Join(out, " ")
}

// podNames lists the pods by the end of their name: "✗ qjvl2  ● 2wxh7".
func (v *AppsView) podNames(a *apps.App, w int) string {
	th := v.env.Theme
	out := th.S.Muted.Render(fmt.Sprintf("%d/%d ready", a.Ready, a.Desired))
	for i, p := range a.Pods {
		short := strings.TrimPrefix(strings.TrimPrefix(p.Ref.Name, a.Ref.Name), "-")
		short = short[strings.LastIndexByte(short, '-')+1:]
		next := "   " + th.HealthBadge(podHealth(p)) + " " + short
		if textutil.StyledWidth(out+next)+6 > w && i < len(a.Pods)-1 {
			return out + th.S.Faint.Render(fmt.Sprintf("   +%d", len(a.Pods)-i))
		}
		out += next
	}
	return out
}

var _ AppScreen = (*AppsView)(nil)
