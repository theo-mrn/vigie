package views

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/components/chart"
	"github.com/theo-mrn/vigie/internal/tui/components/panel"
	"github.com/theo-mrn/vigie/internal/tui/components/sparkline"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// The cluster view (ADR 0010): CPU and memory of the whole cluster over a
// time window, the fill of the node disks, a table of the nodes and one of
// the fullest volume claims.
//
//	Cluster · 3 nodes · collecting since 10:00           15m  1h  2h
//	  CPU  34%  8.2 / 24 cores  min 21% · avg 30%   Memory  61%  29 / 48Gi …
//	  100%      ▂▃▅▆▅▃▂            ▁▂▃▃▂             100%
//	   50% ▃▅▆▇████████▇▆▅▄▃▄▅▆▇█████…               50% ████████████…
//	    0% ██████████████████████████…                0% ████████████…
//	       1h ago        30m        now                 1h ago      now
//	  Disk  52%  104 / 200Gi  ━━━━━━━━━━──────────  ▃▃▃▃▃▃▃▃▃▃▃▃▃▃▃▃▃▃
//	▏ Nodes (3)
//	▏    NAME          STATUS  ROLES          CPU             MEMORY   …
//	▏ ▌● kind-worker   Ready                  ━━━━━──── 38%   ━━━━━━──…
//	  Volumes (4)                                            fullest first
//	     NAMESPACE/PVC          USAGE                SIZE         NODE
//	   ◐ data/data-postgres-0   ━━━━━━━━━━━━━━━── 93%  9.3 / 10Gi   kind-worker2
//
// The data is a cache read (eng.ClusterUsage), re-read on the root's 1s
// tick only while the view is on screen: no polling of its own. When a
// source is missing (metrics-server not installed, nodes/proxy forbidden)
// its place says why instead of drawing an empty chart.

// ViewCluster is the ID of the cluster monitoring view.
const ViewCluster = "cluster"

// clusterWindows are the chart time windows, cycled with w; the history
// holds two hours.
var clusterWindows = []time.Duration{15 * time.Minute, time.Hour, 2 * time.Hour}

// clusterDefaultWindow is the window the view opens on (1h).
const clusterDefaultWindow = 1

// Cluster view geometry.
const (
	// clusterSideBySide is the view width from which the CPU and memory
	// charts sit side by side (stacked below).
	clusterSideBySide = 120
	// clusterMaxChartRows bounds the height of a chart.
	clusterMaxChartRows = 14
	// clusterColGap is the gap between table columns (as in tables).
	clusterColGap = 2
	// clusterGutter is the cursor and health glyph before a table row.
	clusterGutter = 3
)

// Usage thresholds of the cluster view. CPU and memory use those of the
// usage panels and the %CPU/L columns (warn from 80%, bad from 95%), so a
// percentage has the same color everywhere. Node disks and volume claims
// warn from 85%, the kubelet's default eviction threshold for the node
// filesystem (where internal/core/problems starts reporting a node disk),
// and are bad from 95% too: one simple rule per resource type.
const (
	usageWarnPct = 80
	diskWarnPct  = 85
	fullPct      = 95
)

// pctHealth is the health of a percentage against a warning threshold.
func pctHealth(p, warn float64) render.Health {
	switch {
	case p >= fullPct:
		return render.HealthBad
	case p >= warn:
		return render.HealthWarn
	}
	return render.HealthOK
}

// clusterFocus is the table that has the keyboard.
type clusterFocus int

const (
	focusNodes clusterFocus = iota
	focusVolumes
)

// ClusterView is the cluster monitoring screen.
type ClusterView struct {
	env    *Env
	id     int
	u      engine.ClusterUsage
	window int
	focus  clusterFocus
	// Cursors and scroll offsets of the two tables.
	nodeCur, nodeOff int
	volCur, volOff   int
	// nodeArea and volArea are where the rows of the tables were drawn in
	// the last frame (mouse).
	nodeArea, volArea rect
}

// NewClusterView returns the cluster view, on the 1h window.
func NewClusterView(env *Env) *ClusterView {
	return &ClusterView{env: env, id: env.NewID(), window: clusterDefaultWindow}
}

// ID implements View.
func (v *ClusterView) ID() int { return v.id }

// Title implements View.
func (v *ClusterView) Title() string { return "Cluster" }

// Capturing implements View.
func (v *ClusterView) Capturing() bool { return false }

// Busy implements View: the spinner turns while the first samples are
// collected.
func (v *ClusterView) Busy() bool { return v.u.Metrics == engine.SourcePending }

// Close implements View (nothing to release: the view only reads a cache).
func (v *ClusterView) Close() {}

// Init implements View.
func (v *ClusterView) Init() tea.Cmd {
	v.reload()
	return nil
}

// Resume re-reads the data when the view is back on top (it is not
// ticked while a list opened from it is on screen).
func (v *ClusterView) Resume() tea.Cmd {
	v.reload()
	return nil
}

// Window is the chart time window (tests).
func (v *ClusterView) Window() time.Duration { return clusterWindows[v.window] }

// ClaimsKey implements KeyClaimer: w cycles the window here (it toggles
// wide columns elsewhere).
func (v *ClusterView) ClaimsKey(msg tea.KeyPressMsg) bool { return msg.String() == "w" }

func (v *ClusterView) reload() {
	v.u = v.env.Engine.ClusterUsage()
	v.nodeCur = max(0, min(v.nodeCur, len(v.u.Nodes)-1))
	v.volCur = max(0, min(v.volCur, len(v.u.Volumes)-1))
	if len(v.u.Volumes) == 0 {
		v.focus = focusNodes
	}
}

// Selection implements View: the node or volume claim under the cursor,
// for the security line (no kind: actions do not apply from here).
func (v *ClusterView) Selection() Selection {
	if ref, ok := v.selected(); ok {
		return refSelection(ref)
	}
	return Selection{}
}

// selected is the object under the cursor of the focused table.
func (v *ClusterView) selected() (resource.Ref, bool) {
	switch {
	case v.focus == focusVolumes && v.volCur < len(v.u.Volumes):
		vol := v.u.Volumes[v.volCur]
		return resource.Ref{Kind: resource.PersistentVolumeClaims.ID(), Namespace: vol.Namespace, Name: vol.PVC}, true
	case v.focus == focusNodes && v.nodeCur < len(v.u.Nodes):
		return resource.Ref{Kind: resource.Nodes.ID(), Name: v.u.Nodes[v.nodeCur].Name}, true
	}
	return resource.Ref{}, false
}

// Update implements View.
func (v *ClusterView) Update(msg tea.Msg) (View, tea.Cmd) {
	switch m := msg.(type) {
	case TickMsg:
		v.reload()
	case tea.KeyPressMsg:
		cmd := v.handleKey(m)
		return v, cmd
	case tea.MouseMsg:
		v.handleMouse(m)
	}
	return v, nil
}

func (v *ClusterView) handleKey(msg tea.KeyPressMsg) tea.Cmd {
	km := v.env.Keys
	switch {
	case msg.String() == "w":
		v.window = (v.window + 1) % len(clusterWindows)
	case msg.String() == "tab" || msg.String() == "shift+tab":
		if v.focus == focusNodes && len(v.u.Volumes) > 0 {
			v.focus = focusVolumes
		} else {
			v.focus = focusNodes
		}
	case key.Matches(msg, km.Enter):
		if ref, ok := v.selected(); ok {
			return openObject(v.env, ref, "")
		}
	case key.Matches(msg, km.Back):
		return msgs.Cmd(msgs.Pop{})
	case key.Matches(msg, km.Up):
		v.move(-1)
	case key.Matches(msg, km.Down):
		v.move(1)
	case key.Matches(msg, km.PageUp):
		v.move(-10)
	case key.Matches(msg, km.PageDown):
		v.move(10)
	case key.Matches(msg, km.Top):
		v.move(-math.MaxInt32)
	case key.Matches(msg, km.Bottom):
		v.move(math.MaxInt32)
	}
	return nil
}

// move moves the cursor of the focused table by d rows.
func (v *ClusterView) move(d int) {
	if v.focus == focusVolumes {
		v.volCur = max(0, min(len(v.u.Volumes)-1, v.volCur+d))
		return
	}
	v.nodeCur = max(0, min(len(v.u.Nodes)-1, v.nodeCur+d))
}

// handleMouse selects the clicked row (and focuses its table); the wheel
// moves the cursor of the table under the mouse.
func (v *ClusterView) handleMouse(msg tea.MouseMsg) {
	m := msg.Mouse()
	var focus clusterFocus
	var area rect
	switch {
	case v.nodeArea.contains(m.X, m.Y):
		focus, area = focusNodes, v.nodeArea
	case v.volArea.contains(m.X, m.Y):
		focus, area = focusVolumes, v.volArea
	default:
		return
	}
	switch msg.(type) {
	case tea.MouseClickMsg:
		v.focus = focus
		if focus == focusNodes {
			v.nodeCur = min(len(v.u.Nodes)-1, v.nodeOff+m.Y-area.y)
		} else {
			v.volCur = min(len(v.u.Volumes)-1, v.volOff+m.Y-area.y)
		}
	case tea.MouseWheelMsg:
		v.focus = focus
		switch m.Button {
		case tea.MouseWheelUp:
			v.move(-1)
		case tea.MouseWheelDown:
			v.move(1)
		}
	}
}

// KeyHelp implements View.
func (v *ClusterView) KeyHelp() []key.Binding {
	km := v.env.Keys
	open := "open node"
	other := "volumes"
	if v.focus == focusVolumes {
		open, other = "open claim", "nodes"
	}
	out := []key.Binding{key.NewBinding(key.WithKeys("enter"), key.WithHelp(km.Label("enter"), open))}
	if len(v.u.Volumes) > 0 {
		out = append(out, key.NewBinding(key.WithKeys("tab"), key.WithHelp("tab", other)))
	}
	next := clusterWindows[(v.window+1)%len(clusterWindows)]
	move := "↑↓"
	if v.env.Theme.Icons.Mode == theme.IconsASCII {
		move = "j/k"
	}
	return append(out,
		key.NewBinding(key.WithKeys("w"), key.WithHelp("w", "window "+chart.FormatSpan(next))),
		key.NewBinding(key.WithKeys("up"), key.WithHelp(move, "move")),
		key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back")),
	)
}

// ---- data ------------------------------------------------------------------

// now is the right edge of the charts: the clock, or the newest sample
// when the clock is behind it.
func (v *ClusterView) now() time.Time {
	now := v.env.Now()
	if n := len(v.u.History); n > 0 && v.u.History[n-1].Time.After(now) {
		now = v.u.History[n-1].Time
	}
	return now
}

// pct is used in percent of total (NaN when total is unknown).
func pct(used, total int64) float64 {
	if total <= 0 {
		return math.NaN()
	}
	return float64(used) * 100 / float64(total)
}

// clusterSeries are the CPU, memory and disk percentages of the cluster
// history.
func clusterSeries(h []engine.ClusterSample) (cpu, mem, disk []chart.Sample) {
	cpu = make([]chart.Sample, len(h))
	mem = make([]chart.Sample, len(h))
	disk = make([]chart.Sample, len(h))
	for i, s := range h {
		cpu[i] = chart.Sample{Time: s.Time, Value: pct(s.CPUMilli, s.CPUAllocMilli)}
		mem[i] = chart.Sample{Time: s.Time, Value: pct(s.MemoryBytes, s.MemAllocBytes)}
		disk[i] = chart.Sample{Time: s.Time, Value: pct(s.DiskUsedBytes, s.DiskCapacityBytes)}
	}
	return cpu, mem, disk
}

// clusterDisk is the cluster disk now: the newest sample, or the sum of the
// node filesystems when there is no CPU/memory history to carry it.
func (v *ClusterView) clusterDisk() (used, capacity int64) {
	if n := len(v.u.History); n > 0 && v.u.History[n-1].DiskCapacityBytes > 0 {
		s := v.u.History[n-1]
		return s.DiskUsedBytes, s.DiskCapacityBytes
	}
	for _, nu := range v.u.Nodes {
		if nu.FS != nil {
			used += nu.FS.UsedBytes
			capacity += nu.FS.CapacityBytes
		}
	}
	return used, capacity
}

// diskSeries is the cluster disk fill over time: from the cluster history
// when it carries disk sums, else (no CPU/memory history: metrics-server
// missing) summed from the nodes' disk histories, round by round from the
// newest.
func (v *ClusterView) diskSeries() []chart.Sample {
	if n := len(v.u.History); n > 0 && v.u.History[n-1].DiskCapacityBytes > 0 {
		_, _, disk := clusterSeries(v.u.History)
		return disk
	}
	rounds := 0
	for _, nu := range v.u.Nodes {
		rounds = max(rounds, len(nu.DiskHistory))
	}
	out := make([]chart.Sample, rounds)
	for k := range out {
		var used, capacity int64
		var at time.Time
		for _, nu := range v.u.Nodes {
			i := len(nu.DiskHistory) - rounds + k
			if i < 0 {
				continue
			}
			fs := nu.DiskHistory[i]
			used += fs.UsedBytes
			capacity += fs.CapacityBytes
			if fs.Time.After(at) {
				at = fs.Time
			}
		}
		out[k] = chart.Sample{Time: at, Value: pct(used, capacity)}
	}
	return out
}

// formatCores is "2.1 / 24 cores".
func formatCores(used, total int64) string {
	t := fmt.Sprintf("%.1f", float64(total)/1000)
	if total%1000 == 0 {
		t = fmt.Sprint(total / 1000)
	}
	unit := " cores"
	if total == 1000 {
		unit = " core"
	}
	return fmt.Sprintf("%.1f / %s", float64(used)/1000, t) + unit
}

// formatBytesPair is "7.3 / 12Gi": both values in the unit of the total.
func formatBytesPair(used, total int64) string {
	unit, div := "Mi", float64(1<<20)
	switch {
	case total >= 1<<40:
		unit, div = "Ti", float64(1<<40)
	case total >= 1<<30:
		unit, div = "Gi", float64(1<<30)
	}
	num := func(b int64) string {
		f := float64(b) / div
		switch {
		case f >= 100 || f == math.Trunc(f):
			return fmt.Sprintf("%.0f", f)
		default:
			return fmt.Sprintf("%.1f", f)
		}
	}
	return num(used) + " / " + num(total) + unit
}

// formatPct is a rounded percentage ("34%").
func formatPct(p float64) string {
	if math.IsNaN(p) {
		return "-"
	}
	return fmt.Sprintf("%d%%", int(math.Round(p)))
}

// ---- drawing -----------------------------------------------------------------

// fillStyle is the style of a chart or bar: the accent while all is well,
// the health color past a threshold.
func fillStyle(th *theme.Theme, h render.Health) lipgloss.Style {
	if h == render.HealthWarn || h == render.HealthBad {
		return th.HealthStyle(h)
	}
	return th.S.Spark
}

// areaStyle is the style of the body of an area chart: a dim accent
// under the accent edge, the full health color past a threshold.
func areaStyle(th *theme.Theme, h render.Health) lipgloss.Style {
	if h == render.HealthWarn || h == render.HealthBad {
		return th.HealthStyle(h)
	}
	return th.S.ChartArea
}

// sparkLevels are the glyphs of the area charts.
func sparkLevels(th *theme.Theme) []string {
	if th.Icons.Mode == theme.IconsASCII {
		return chart.ASCIILevels
	}
	return th.Icons.Spark
}

// gapGlyph is the faint baseline where a chart has no data.
func gapGlyph(th *theme.Theme) string {
	if th.Icons.Mode == theme.IconsASCII {
		return ""
	}
	return "·"
}

// barGlyphs are the filled and track glyphs of a gauge.
func barGlyphs(th *theme.Theme) (full, track string) {
	if th.Icons.Mode == theme.IconsASCII {
		return "#", "."
	}
	return "━", "─"
}

// barFill is how many of w cells a gauge at p percent fills: a used
// resource never looks empty.
func barFill(p float64, w int) int {
	if math.IsNaN(p) || w <= 0 {
		return 0
	}
	n := int(math.Round(min(max(p, 0), 100) / 100 * float64(w)))
	if p > 0 && n == 0 {
		n = 1
	}
	return n
}

// bar is a thin gauge exactly w cells wide: the filled part in style st,
// the rest as a faint track ("━━━━────", "####....").
func bar(th *theme.Theme, p float64, w int, st lipgloss.Style) string {
	if w <= 0 {
		return ""
	}
	full, track := barGlyphs(th)
	n := barFill(p, w)
	return st.Render(strings.Repeat(full, n)) + th.S.Faint.Render(strings.Repeat(track, w-n))
}

// View implements View.
func (v *ClusterView) View(w, h int) string {
	if w <= 0 || h <= 0 {
		return ""
	}
	th := v.env.Theme
	v.nodeArea, v.volArea = rect{}, rect{}

	side := w >= clusterSideBySide
	iw := max(1, w-4) // panel inner width
	nNodes := max(1, len(v.u.Nodes))
	volMsg := v.u.Disk != engine.SourceOK || len(v.u.Volumes) == 0
	nVols := len(v.u.Volumes)
	if volMsg {
		nVols = 1
	}
	charts := v.u.Metrics == engine.SourceOK && len(v.u.History) > 0

	// Heights: the overview panel (charts and disk), the nodes panel and
	// the volumes panel, each with its title and footer lines. Charts get
	// at least 3 rows, the tables what they need, the charts the rest.
	overview := func(r int, blank, pad bool) int {
		body := 0  // the disk line is the footer line
		if blank { // a blank line between the panel and the nodes
			body++
		}
		if pad {
			body++
		}
		switch {
		case !charts:
			body += 4 // the state message
		case side:
			body += r + 2 // titles, rows, x axis
		default:
			body += 2*r + 3 // two titles, rows, one shared x axis
		}
		return body + 2
	}
	r, blank, pad := 3, true, false
	nodeRows, volRows, volShown := min(nNodes, 3), min(nVols, 2), true
	need := func() int {
		n := overview(r, blank, pad) + 3 + nodeRows
		if volShown {
			n += 3 + volRows
		}
		return n
	}
shrink:
	for need() > h {
		switch {
		case volRows > 1:
			volRows--
		case blank:
			blank = false
		case r > 2:
			r--
		case volShown:
			volShown = false
		case nodeRows > 1:
			nodeRows--
		case r > 1:
			r--
		default:
			break shrink // too short: the frame is cut by Fit
		}
	}
	for grew := true; grew; {
		grew = false
		step := 1
		if !side {
			step = 2
		}
		switch {
		case charts && r < 6 && need()+step <= h:
			r++
		case !blank && (r >= 6 || !charts) && need() < h:
			blank = true
		case charts && !pad && r >= 6 && need() < h:
			pad = true
		case nodeRows < min(nNodes, 8) && need() < h:
			nodeRows++
		case volShown && volRows < nVols && need() < h:
			volRows++
		case nodeRows < nNodes && need() < h:
			nodeRows++
		case charts && r < clusterMaxChartRows && need()+step <= h:
			r++
		default:
			continue
		}
		grew = true
	}
	ovH := overview(r, blank, pad)
	nodesH := 3 + nodeRows
	panelH := ovH
	if blank {
		panelH--
	}
	parts := []string{panel.Render(th, panel.Box{
		Width: w, Height: panelH, Title: v.headerTitle(), Right: v.windowTabs(),
		Body: v.overviewBody(iw, r, side, pad), FooterLeft: v.diskLine(iw),
	})}
	if blank {
		parts = append(parts, th.Paint(strings.Repeat(" ", w), w, theme.TintCanvas))
	}
	nodesY := ovH
	parts = append(parts, v.nodesPanel(w, nodesH, nodesY))
	if volShown {
		parts = append(parts, v.volumesPanel(w, 3+volRows, nodesY+nodesH, volMsg))
	}
	return textutil.Fit(strings.Join(parts, "\n"), w, h)
}

// headerTitle is "Cluster · 3 nodes · collecting since 10:00".
func (v *ClusterView) headerTitle() string {
	th := v.env.Theme
	s := &th.S
	dot := " " + th.Icons.Dot + " "
	t := s.PanelTitleFocus.Render("Cluster") + s.Muted.Render(dot+plural(len(v.u.Nodes), "node"))
	notReady := 0
	for _, n := range v.u.Nodes {
		if !n.Ready {
			notReady++
		}
	}
	if notReady > 0 {
		t += s.Muted.Render(dot) + th.HealthStyle(render.HealthBad).Render(fmt.Sprintf("%d not ready", notReady))
	}
	if !v.u.Since.IsZero() {
		since := v.u.Since.Local()
		layout := "15:04"
		if v.now().Sub(v.u.Since) >= 24*time.Hour {
			layout = "Jan 2 15:04"
		}
		t += s.Faint.Render(dot + "collecting since " + since.Format(layout))
	}
	return t
}

// windowTabs is the window selector, the active window highlighted:
// "15m  1h  2h".
func (v *ClusterView) windowTabs() string {
	th := v.env.Theme
	s := &th.S
	var parts []string
	for i, d := range clusterWindows {
		label := " " + chart.FormatSpan(d) + " "
		if i == v.window {
			parts = append(parts, s.TabPill.Render(label))
		} else {
			parts = append(parts, s.TabInactive.Render(label))
		}
	}
	return strings.Join(parts, "")
}

// overviewBody draws the charts, side by side or stacked, iw wide (the
// disk line is the panel's footer).
func (v *ClusterView) overviewBody(iw, rows int, side, pad bool) string {
	var lines []string
	if pad {
		lines = append(lines, "")
	}
	if v.u.Metrics != engine.SourceOK || len(v.u.History) == 0 {
		lines = append(lines, v.metricsState(iw, 4)...)
	} else {
		cpu, mem, _ := clusterSeries(v.u.History)
		last := v.u.History[len(v.u.History)-1]
		cpuT := v.chartTitle("CPU", pct(last.CPUMilli, last.CPUAllocMilli), formatCores(last.CPUMilli, last.CPUAllocMilli))
		memT := v.chartTitle("Memory", pct(last.MemoryBytes, last.MemAllocBytes), formatBytesPair(last.MemoryBytes, last.MemAllocBytes))
		if side {
			gap := 4
			lw := (iw - gap) / 2
			rw := iw - gap - lw
			left := v.chartBlock(cpuT, cpu, lw, rows, true)
			right := v.chartBlock(memT, mem, rw, rows, true)
			for i := range left {
				lines = append(lines, textutil.PadStyled(left[i], lw)+strings.Repeat(" ", gap)+right[i])
			}
		} else {
			lines = append(lines, v.chartBlock(cpuT, cpu, iw, rows, false)...)
			lines = append(lines, v.chartBlock(memT, mem, iw, rows, true)...)
		}
	}
	return strings.Join(lines, "\n")
}

// chartTitle holds what a chart title shows.
type chartTitle struct {
	name   string
	cur    float64
	detail string
	h      render.Health
}

func (v *ClusterView) chartTitle(name string, cur float64, detail string) chartTitle {
	return chartTitle{name: name, cur: cur, detail: detail, h: pctHealth(cur, usageWarnPct)}
}

// chartBlock is a chart w wide: its title line ("CPU  34%  2.1 / 6 cores"
// and the window's min/avg/max on the right), rows of area and, when
// axis is set, the time axis.
func (v *ClusterView) chartBlock(t chartTitle, series []chart.Sample, w, rows int, axis bool) []string {
	th := v.env.Theme
	s := &th.S
	now, win := v.now(), clusterWindows[v.window]
	st := fillStyle(th, t.h)
	left := s.Bold.Render(t.name) + "  " + st.Bold(true).Render(formatPct(t.cur)) + "  " + s.Muted.Render(t.detail)
	if t.h == render.HealthBad {
		left += " " + th.HealthBadge(t.h)
	}
	right := ""
	if lo, avg, hi, ok := chart.Stats(series, now, win); ok {
		dot := s.Faint.Render(" " + th.Icons.Dot + " ")
		right = s.Faint.Render("min ") + s.Muted.Render(formatPct(lo)) + dot +
			s.Faint.Render("avg ") + s.Muted.Render(formatPct(avg)) + dot +
			s.Faint.Render("max ") + s.Muted.Render(formatPct(hi))
	}
	lines := []string{spread(left, right, w, th.Icons.Ellipsis)}
	return append(lines, chart.Render(series, chart.Spec{
		Width: w, Rows: rows, Window: win, Now: now,
		Levels: sparkLevels(th), GapGlyph: gapGlyph(th), XAxis: axis,
		Paint: chart.Paint{Fill: renderFn(areaStyle(th, t.h)), Gap: renderFn(s.Faint), Axis: renderFn(s.Faint)},
	})...)
}

// renderFn adapts a style to the chart's paint functions.
func renderFn(st lipgloss.Style) func(string) string {
	return func(x string) string { return st.Render(x) }
}

// spread puts left and right on a line w wide, dropping right when both
// do not fit.
func spread(left, right string, w int, ellipsis string) string {
	lw, rw := textutil.StyledWidth(left), textutil.StyledWidth(right)
	if rw == 0 || lw+2+rw > w {
		return textutil.TruncateStyled(left, w, ellipsis)
	}
	return left + strings.Repeat(" ", w-lw-rw) + right
}

// metricsState is the message in place of the charts when there are no
// CPU/memory samples, h lines w wide.
func (v *ClusterView) metricsState(w, h int) []string {
	th := v.env.Theme
	s := &th.S
	var head, hint string
	switch v.u.Metrics {
	case engine.SourceForbidden:
		head = s.Danger.Render(th.Icons.Error + " Node metrics are forbidden")
		hint = "CPU and memory need get and list on nodes.metrics.k8s.io (metrics-server)."
	case engine.SourceUnavailable:
		head = th.HealthStyle(render.HealthWarn).Render(th.Icons.Warn + " metrics-server is not installed")
		hint = "CPU and memory come from metrics-server: install it to see their evolution."
	default:
		head = s.Accent.Render(v.env.SpinnerFrame()) + " " + s.Muted.Render("Collecting CPU and memory…")
		hint = "The first sample arrives within 15 seconds; the history builds up from now."
	}
	out := []string{"", centerStyled(head, w)}
	for _, l := range textutil.Wrap(hint, max(10, w-6)) {
		out = append(out, s.Faint.Render(textutil.Center(l, w)))
	}
	return strings.Split(textutil.Fit(strings.Join(out, "\n"), w, h), "\n")
}

// diskLine is "Disk  52%  104 / 200Gi  ━━━━━━────  ▃▃▃▃▃▃▃▃", or the
// reason there is no disk data.
func (v *ClusterView) diskLine(w int) string {
	th := v.env.Theme
	s := &th.S
	head := s.Bold.Render("Disk") + "  "
	switch v.u.Disk {
	case engine.SourceOK:
	case engine.SourcePending:
		return head + s.Faint.Render(textutil.Truncate("collecting…", w-6, th.Icons.Ellipsis))
	default:
		return head + s.Faint.Render(textutil.Truncate(v.diskReason(), w-6, th.Icons.Ellipsis))
	}
	used, capacity := v.clusterDisk()
	if capacity <= 0 {
		return head + s.Faint.Render("no filesystem reported")
	}
	p := pct(used, capacity)
	st := fillStyle(th, pctHealth(p, diskWarnPct))
	line := head + st.Bold(true).Render(formatPct(p)) + "  " + s.Muted.Render(formatBytesPair(used, capacity))
	room := w - textutil.StyledWidth(line)
	barW := min(24, (room-4)/2)
	if barW < 6 {
		return line
	}
	line += "  " + bar(th, p, barW, st)
	disk := v.diskSeries()
	win := clusterWindows[v.window]
	vals := finite(chart.Buckets(disk, min(32, room-barW-4), v.now(), win, 0))
	if len(vals) < 2 {
		return line
	}
	// Disks fill slowly: the sparkline is zoomed on the window's range
	// (at least 4 points) and the change is spelled out next to it.
	lo, hi := slices.Min(vals), slices.Max(vals)
	base := max(0, min(lo, hi-4)-0.5)
	shifted := make([]float64, len(vals))
	for i, x := range vals {
		shifted[i] = x - base
	}
	trend := "stable"
	if d := vals[len(vals)-1] - vals[0]; math.Abs(d) >= 0.1 {
		trend = fmt.Sprintf("%+.1f%% in %s", d, chart.FormatSpan(win))
	}
	spark := sparkline.Render(shifted, len(shifted), 1, hi-base, sparkLevels(th))[0]
	if textutil.StyledWidth(line)+4+len(shifted)+textutil.Width(trend) <= w {
		line += "  " + areaStyle(th, pctHealth(p, diskWarnPct)).Render(spark) + "  " + s.Faint.Render(trend)
	}
	return line
}

// diskReason says why there is no disk data, from the engine's short
// reason when it is a known one.
func (v *ClusterView) diskReason() string {
	switch v.u.DiskError {
	case "nodes/proxy is forbidden":
		return "disk usage needs the nodes/proxy permission"
	case "listing nodes is forbidden":
		return "disk usage needs the permission to list nodes"
	case "kubelet stats unreachable":
		return "the kubelet stats API is unreachable"
	case "kubelet stats not available":
		return "the kubelets do not serve stats"
	}
	reason := "disk usage needs the nodes/proxy permission"
	if v.u.Disk == engine.SourceUnavailable {
		reason = "kubelet stats are unavailable"
	}
	if v.u.DiskError != "" {
		reason += " (" + v.u.DiskError + ")"
	}
	return reason
}

// ---- tables ------------------------------------------------------------------

// seg is a styled piece of a table cell.
type seg struct {
	text string
	st   lipgloss.Style
}

// tcell is a table cell: its pieces, in order.
type tcell []seg

func (c tcell) width() int {
	n := 0
	for _, s := range c {
		n += textutil.Width(s.text)
	}
	return n
}

// tcol is a table column: its title, width and alignment.
type tcol struct {
	title string
	w     int
	right bool
}

// clusterTable draws a header and rows of cells under the theme's table
// styles: the row under the cursor selected (dimmed when the table does
// not have the keyboard), w wide.
type clusterTable struct {
	th      *theme.Theme
	cols    []tcol
	w       int
	focused bool
}

func (t clusterTable) header() string {
	s := &t.th.S
	var b strings.Builder
	b.WriteString(strings.Repeat(" ", clusterGutter))
	for i, c := range t.cols {
		if i > 0 {
			b.WriteString(strings.Repeat(" ", clusterColGap))
		}
		b.WriteString(s.TableHeader.Render(textutil.Pad(c.title, c.w, c.right, t.th.Icons.Ellipsis)))
	}
	return textutil.PadStyled(b.String(), t.w)
}

// row draws one row: the cursor gutter, a health glyph and the cells.
func (t clusterTable) row(h render.Health, cells []tcell, selected bool) string {
	th := t.th
	s := &th.S
	var rowSt lipgloss.Style
	hasRow := false
	if selected {
		rowSt, hasRow = s.SelectedDim, true
		if t.focused {
			rowSt = s.Selected
		}
	}
	style := func(st lipgloss.Style) lipgloss.Style {
		if hasRow {
			return st.Inherit(rowSt)
		}
		return st
	}
	pad := func(n int) string {
		if n <= 0 {
			return ""
		}
		if hasRow {
			return rowSt.Render(strings.Repeat(" ", n))
		}
		return strings.Repeat(" ", n)
	}
	var b strings.Builder
	if selected {
		b.WriteString(style(s.Accent).Render(th.Icons.Cursor))
	} else {
		b.WriteString(" ")
	}
	b.WriteString(style(th.HealthStyle(h)).Render(th.Icons.HealthGlyph(h)))
	b.WriteString(pad(1))
	used := clusterGutter
	for i, c := range t.cols {
		if i > 0 {
			b.WriteString(pad(clusterColGap))
			used += clusterColGap
		}
		var cell tcell
		if i < len(cells) {
			cell = cells[i]
		}
		cw := cell.width()
		if cw > c.w { // a single text cell: cut it
			txt := ""
			for _, sg := range cell {
				txt += sg.text
			}
			st := s.Base
			if len(cell) > 0 {
				st = cell[len(cell)-1].st
			}
			cell = tcell{{textutil.Truncate(txt, c.w, th.Icons.Ellipsis), st}}
			cw = cell.width()
		}
		if c.right {
			b.WriteString(pad(c.w - cw))
		}
		for _, sg := range cell {
			b.WriteString(style(sg.st).Render(sg.text))
		}
		if !c.right {
			b.WriteString(pad(c.w - cw))
		}
		used += c.w
	}
	b.WriteString(pad(t.w - used))
	return b.String()
}

// gaugeCell is a bar and its percentage ("━━━━──── 38%"), or the
// percentage alone when barW is 0; "-" without data.
func gaugeCell(th *theme.Theme, p, warn float64, barW int) tcell {
	if math.IsNaN(p) {
		return tcell{{"-", th.S.Faint}}
	}
	h := pctHealth(p, warn)
	pctSt := th.S.Base
	if h != render.HealthOK {
		pctSt = th.HealthStyle(h)
	}
	txt := textutil.Pad(formatPct(p), 4, true, "")
	if barW <= 0 {
		return tcell{{txt, pctSt}}
	}
	full, track := barGlyphs(th)
	n := barFill(p, barW)
	return tcell{{strings.Repeat(full, n), fillStyle(th, h)}, {strings.Repeat(track, barW-n), th.S.Faint}, {" " + txt, pctSt}}
}

// gaugeWidth is the width of a gauge cell with a bar barW wide.
func gaugeWidth(barW int) int {
	if barW <= 0 {
		return 4
	}
	return barW + 5
}

// trendCell is a one-row sparkline of percentages over the window.
func (v *ClusterView) trendCell(series []chart.Sample, w int, st lipgloss.Style) tcell {
	if w <= 0 || len(series) == 0 {
		return tcell{{"", v.env.Theme.S.Faint}}
	}
	vals := chart.Buckets(series, w, v.now(), clusterWindows[v.window], 0)
	// From zero to the peak, like the usage panels: the shape shows, the
	// heights compare honestly (the percentage is in the next columns).
	return tcell{{sparkline.Render(vals, w, 1, sparkline.Scale(finite(vals), 10), sparkLevels(v.env.Theme))[0], st}}
}

// finite drops the gaps (NaN) of bucketed values.
func finite(vals []float64) []float64 {
	out := make([]float64, 0, len(vals))
	for _, x := range vals {
		if !math.IsNaN(x) {
			out = append(out, x)
		}
	}
	return out
}

// nodeLayout is how the node table uses its width.
type nodeLayout struct {
	name, roles, barW, spark int
}

// layoutNodes picks the richest node table that fits iw: bars and trend
// sparklines, then shorter bars, no trends, no roles, percentages only.
// Whole node names (nameW, up to 34 columns) come before the trends: a
// layout that would cut them is used only when none keeps them whole.
func layoutNodes(iw, rolesW, nameW int) nodeLayout {
	const minName = 14
	opts := []nodeLayout{
		{roles: rolesW, barW: 10, spark: 16},
		{roles: rolesW, barW: 10, spark: 10},
		{roles: rolesW, barW: 8},
		{roles: rolesW, barW: 6},
		{barW: 6},
		{},
	}
	want := min(max(nameW, minName), 34)
	for _, need := range []int{want, minName} {
		if o, ok := fitNodes(iw, opts, need); ok {
			return o
		}
	}
	o := opts[len(opts)-1]
	o.name = max(4, iw-(clusterGutter+8+clusterColGap+3*(4+clusterColGap)))
	return o
}

// fitNodes returns the first layout of opts whose name column gets at
// least need columns in iw.
func fitNodes(iw int, opts []nodeLayout, need int) (nodeLayout, bool) {
	const statusW = 8
	for _, o := range opts {
		fixed := clusterGutter + statusW + clusterColGap + 3*(gaugeWidth(o.barW)+clusterColGap)
		if o.roles > 0 {
			fixed += o.roles + clusterColGap
		}
		if o.spark > 0 {
			fixed += 2 * (o.spark + clusterColGap)
		}
		o.name = iw - fixed
		if o.name >= need {
			// Width beyond a comfortable name goes to the trends.
			if extra := o.name - 34; extra > 0 && o.spark > 0 {
				o.spark += extra / 2
				o.name -= extra / 2 * 2
			}
			return o, true
		}
	}
	return nodeLayout{}, false
}

// nodesPanel draws the nodes table, w×h, its first line at y in the view.
func (v *ClusterView) nodesPanel(w, h, y int) string {
	th := v.env.Theme
	s := &th.S
	iw, ih := panel.Inner(w, h)
	focused := v.focus == focusNodes && !v.env.Blurred
	rolesW := 0
	for _, n := range v.u.Nodes {
		rolesW = max(rolesW, textutil.Width(strings.Join(n.Roles, ",")))
	}
	if rolesW > 0 {
		rolesW = min(max(rolesW, 5), 16)
	}
	nameW := 0
	for _, n := range v.u.Nodes {
		nameW = max(nameW, textutil.Width(n.Name))
	}
	lay := layoutNodes(iw, rolesW, nameW)
	span := chart.FormatSpan(clusterWindows[v.window])
	cols := []tcol{{title: "NAME", w: lay.name}, {title: "STATUS", w: 8}}
	if lay.roles > 0 {
		cols = append(cols, tcol{title: "ROLES", w: lay.roles})
	}
	cols = append(cols,
		tcol{title: "CPU", w: gaugeWidth(lay.barW), right: lay.barW == 0},
		tcol{title: "MEMORY", w: gaugeWidth(lay.barW), right: lay.barW == 0},
		tcol{title: "DISK", w: gaugeWidth(lay.barW), right: lay.barW == 0})
	if lay.spark > 0 {
		cols = append(cols, tcol{title: "CPU " + span, w: lay.spark}, tcol{title: "MEMORY " + span, w: lay.spark})
	}
	t := clusterTable{th: th, cols: cols, w: iw, focused: focused}

	rows := max(0, ih-1)
	v.nodeOff = scrollTo(v.nodeCur, v.nodeOff, rows, len(v.u.Nodes))
	lines := []string{t.header()}
	if len(v.u.Nodes) == 0 {
		lines = append(lines, s.Faint.Render(textutil.Center("No node in the cache yet", iw)))
	}
	for i := v.nodeOff; i < len(v.u.Nodes) && i < v.nodeOff+rows; i++ {
		lines = append(lines, t.row(v.nodeHealth(v.u.Nodes[i]), v.nodeCells(v.u.Nodes[i], lay), i == v.nodeCur))
	}
	v.nodeArea = rect{x: 0, y: y + 2, w: w, h: min(rows, len(v.u.Nodes))}

	title := s.PanelTitleFocus.Render("Nodes") + s.Muted.Render(fmt.Sprintf(" (%d)", len(v.u.Nodes)))
	if !focused {
		title = s.PanelTitle.Render("Nodes") + s.Muted.Render(fmt.Sprintf(" (%d)", len(v.u.Nodes)))
	}
	footer := ""
	if len(v.u.Nodes) > rows {
		footer = s.Faint.Render(fmt.Sprintf("%d of %d", v.nodeCur+1, len(v.u.Nodes)))
	}
	return panel.Render(th, panel.Box{Width: w, Height: h, Title: title, Footer: footer, Focused: focused, Body: strings.Join(lines, "\n")})
}

// nodeHealth is the glyph of a node row: not ready is bad, a resource past
// its threshold warns.
func (v *ClusterView) nodeHealth(n engine.NodeUsage) render.Health {
	if !n.Ready {
		return render.HealthBad
	}
	h := render.HealthOK
	worse := func(x render.Health) {
		if x == render.HealthBad || (x == render.HealthWarn && h == render.HealthOK) {
			h = x
		}
	}
	if len(n.History) > 0 {
		worse(pctHealth(pct(n.Current.MemoryBytes, n.MemAllocBytes), usageWarnPct))
	}
	if n.FS != nil {
		worse(pctHealth(pct(n.FS.UsedBytes, n.FS.CapacityBytes), diskWarnPct))
	}
	return h
}

// nodeCells are the cells of a node row.
func (v *ClusterView) nodeCells(n engine.NodeUsage, lay nodeLayout) []tcell {
	th := v.env.Theme
	s := &th.S
	status := tcell{{"Ready", th.HealthStyle(render.HealthOK)}}
	if !n.Ready {
		status = tcell{{"NotReady", th.HealthStyle(render.HealthBad)}}
	}
	cells := []tcell{{{n.Name, s.Emphasis}}, status}
	if lay.roles > 0 {
		roles := strings.Join(n.Roles, ",")
		if roles == "" {
			roles = "-"
		}
		cells = append(cells, tcell{{roles, s.Muted}})
	}
	cpu, mem := math.NaN(), math.NaN()
	if len(n.History) > 0 {
		cpu, mem = pct(n.Current.CPUMilli, n.CPUAllocMilli), pct(n.Current.MemoryBytes, n.MemAllocBytes)
	}
	disk := math.NaN()
	if n.FS != nil {
		disk = pct(n.FS.UsedBytes, n.FS.CapacityBytes)
	}
	cells = append(cells, gaugeCell(th, cpu, usageWarnPct, lay.barW), gaugeCell(th, mem, usageWarnPct, lay.barW), gaugeCell(th, disk, diskWarnPct, lay.barW))
	if lay.spark > 0 {
		cs := make([]chart.Sample, len(n.History))
		ms := make([]chart.Sample, len(n.History))
		for i, u := range n.History {
			cs[i] = chart.Sample{Time: u.Time, Value: pct(u.CPUMilli, n.CPUAllocMilli)}
			ms[i] = chart.Sample{Time: u.Time, Value: pct(u.MemoryBytes, n.MemAllocBytes)}
		}
		cells = append(cells,
			v.trendCell(cs, lay.spark, areaStyle(th, pctHealth(cpu, usageWarnPct))),
			v.trendCell(ms, lay.spark, areaStyle(th, pctHealth(mem, usageWarnPct))))
	}
	return cells
}

// volumesPanel draws the volume claims, fullest first, w×h, its first line
// at y in the view; msg is set when there is nothing to list.
func (v *ClusterView) volumesPanel(w, h, y int, msg bool) string {
	th := v.env.Theme
	s := &th.S
	iw, ih := panel.Inner(w, h)
	focused := v.focus == focusVolumes && !v.env.Blurred
	titleSt := s.PanelTitle
	if focused {
		titleSt = s.PanelTitleFocus
	}
	title := titleSt.Render("Volumes")
	if !msg {
		title += s.Muted.Render(fmt.Sprintf(" (%d)", len(v.u.Volumes)))
	}
	var lines []string
	right := ""
	switch {
	case v.u.Disk == engine.SourcePending:
		lines = []string{"", s.Accent.Render(v.env.SpinnerFrame()) + " " + s.Muted.Render("Collecting disk usage…")}
	case v.u.Disk != engine.SourceOK:
		lines = []string{"", s.Faint.Render(textutil.Truncate(strings.ToUpper(v.diskReason()[:1])+v.diskReason()[1:], iw, th.Icons.Ellipsis))}
	case len(v.u.Volumes) == 0:
		lines = []string{"", s.Faint.Render("No volume claim is mounted by a running pod")}
	default:
		right = s.Faint.Render("fullest first")
		lines = v.volumeLines(iw, ih, y, w)
	}
	footer := ""
	if !msg && len(v.u.Volumes) >= ih {
		footer = s.Faint.Render(fmt.Sprintf("%d of %d", v.volCur+1, len(v.u.Volumes)))
	}
	return panel.Render(th, panel.Box{Width: w, Height: h, Title: title, Right: right, Footer: footer, Focused: focused, Body: strings.Join(lines, "\n")})
}

// volumeLines are the header and rows of the volumes table.
func (v *ClusterView) volumeLines(iw, ih, y, w int) []string {
	th := v.env.Theme
	s := &th.S
	sizeW := 4
	nameW, nodeW := 13, 4
	for _, vol := range v.u.Volumes {
		sizeW = max(sizeW, textutil.Width(formatBytesPair(vol.UsedBytes, vol.CapacityBytes)))
		nameW = max(nameW, textutil.Width(vol.Namespace+"/"+vol.PVC))
		nodeW = max(nodeW, textutil.Width(vol.Node))
	}
	// The bar takes what the name and the node leave, within bounds.
	barW := 20
	fixed := func() int {
		return clusterGutter + gaugeWidth(barW) + sizeW + 3*clusterColGap
	}
	nameW = min(nameW, max(14, iw-fixed()-min(nodeW, 16)))
	for barW > 6 && fixed()+nameW+min(nodeW, 12) > iw {
		barW -= 2
	}
	nodeW = max(4, iw-fixed()-nameW)
	cols := []tcol{
		{title: "NAMESPACE/PVC", w: nameW},
		{title: "USAGE", w: gaugeWidth(barW)},
		{title: "SIZE", w: sizeW, right: true},
		{title: "NODE", w: nodeW},
	}
	t := clusterTable{th: th, cols: cols, w: iw, focused: v.focus == focusVolumes && !v.env.Blurred}
	rows := max(0, ih-1)
	v.volOff = scrollTo(v.volCur, v.volOff, rows, len(v.u.Volumes))
	lines := []string{t.header()}
	for i := v.volOff; i < len(v.u.Volumes) && i < v.volOff+rows; i++ {
		vol := v.u.Volumes[i]
		p := pct(vol.UsedBytes, vol.CapacityBytes)
		h := pctHealth(p, diskWarnPct)
		cells := []tcell{
			{{vol.Namespace + "/", s.Muted}, {vol.PVC, s.Emphasis}},
			gaugeCell(th, p, diskWarnPct, barW),
			{{formatBytesPair(vol.UsedBytes, vol.CapacityBytes), s.Muted}},
			{{vol.Node, s.Muted}},
		}
		lines = append(lines, t.row(h, cells, i == v.volCur))
	}
	v.volArea = rect{x: 0, y: y + 2, w: w, h: min(rows, len(v.u.Volumes))}
	return lines
}

// scrollTo keeps the cursor in sight of a table of rows lines holding n
// rows, from the previous offset.
func scrollTo(cur, off, rows, n int) int {
	if rows <= 0 {
		return 0
	}
	if cur < off {
		off = cur
	}
	if cur >= off+rows {
		off = cur - rows + 1
	}
	return max(0, min(off, n-rows))
}

var (
	_ View       = (*ClusterView)(nil)
	_ KeyClaimer = (*ClusterView)(nil)
)
