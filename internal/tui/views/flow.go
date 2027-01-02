package views

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/theo-mrn/vigie/internal/core/apps"
	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// Columns of the flow, in the order a request goes through them.
const (
	flowEntry = iota
	flowService
	flowApp
	flowUse
	flowCols
)

var flowTitles = [flowCols]string{"Entry", "Services", "Applications", "Uses"}

const (
	flowCardH = 4
	flowPitch = flowCardH + 1
)

type flowNode struct {
	key         string // column and object
	col, y      int
	ref         resource.Ref
	title, sub  string
	health      render.Health
	app         int // index of its application, -1: none or several
	first, slot int // layout: first application it leads to
}

type flowLink struct {
	from, to int
	guessed  bool
	broken   string // why it does not answer ("refused"), "" when fine or unknown
}

// FlowView draws the path of the requests: what lets them in, the Services,
// the applications behind them, and what those use.
type FlowView struct {
	appsBase
	node   string // key of the node under the cursor
	nodes  []flowNode
	links  []flowLink
	offset int
	hits   []rect // nodes of the last frame, on screen
}

// NewFlowView returns the flow of the current namespace.
func NewFlowView(env *Env) *FlowView { return &FlowView{appsBase: newAppsBase(env)} }

// Title implements View.
func (v *FlowView) Title() string { return "Flow" }

// ScreenID implements AppScreen.
func (v *FlowView) ScreenID() string { return ViewFlow }

// Init implements View.
func (v *FlowView) Init() tea.Cmd { return v.refresh() }

// Resume re-reads the data when the screen is back on top.
func (v *FlowView) Resume() tea.Cmd { return v.refresh() }

func (v *FlowView) refresh() tea.Cmd {
	cmd := v.reload()
	v.build()
	return cmd
}

// at is the index of the node under the cursor (-1: the flow is empty). It
// falls back to the application the previous screen had selected.
func (v *FlowView) at() int {
	if i := v.find(v.node); i >= 0 {
		return i
	}
	for i, n := range v.nodes {
		if apps.Key(n.ref) == v.cur {
			return i
		}
	}
	return min(0, len(v.nodes)-1)
}

func (v *FlowView) find(k string) int {
	return slices.IndexFunc(v.nodes, func(n flowNode) bool { return n.key == k })
}

func (v *FlowView) choose(i int) {
	if i < 0 || i >= len(v.nodes) {
		return
	}
	n := v.nodes[i]
	v.node = n.key
	if n.app >= 0 {
		v.cur = apps.Key(v.rep.Apps[n.app].Ref)
	}
}

// Selection implements View.
func (v *FlowView) Selection() Selection {
	if i := v.at(); i >= 0 {
		return v.objectSelection(v.nodes[i].ref)
	}
	return Selection{}
}

// KeyHelp implements View.
func (v *FlowView) KeyHelp() []key.Binding {
	arrows := "←→"
	if v.env.Theme.Icons.Mode == theme.IconsASCII {
		arrows = "left/right"
	}
	return append([]key.Binding{key.NewBinding(key.WithKeys("left", "right"), key.WithHelp(arrows, "follow links"))},
		v.objectHelp(v.Selection())...)
}

// Update implements View.
func (v *FlowView) Update(msg tea.Msg) (View, tea.Cmd) {
	if cmd, ok := v.update(msg); ok {
		v.build()
		return v, cmd
	}
	km := v.env.Keys
	switch m := msg.(type) {
	case tea.KeyPressMsg:
		switch {
		case m.String() == "left":
			v.follow(-1)
		case m.String() == "right":
			v.follow(1)
		case key.Matches(m, km.Up):
			v.step(-1)
		case key.Matches(m, km.Down):
			v.step(1)
		case key.Matches(m, km.PageUp):
			v.step(-4)
		case key.Matches(m, km.PageDown):
			v.step(4)
		case key.Matches(m, km.Top):
			v.step(-len(v.nodes))
		case key.Matches(m, km.Bottom):
			v.step(len(v.nodes))
		default:
			cmd := v.objectKey(m, v.Selection())
			return v, cmd
		}
	case tea.MouseWheelMsg:
		if m.Button == tea.MouseWheelUp {
			v.step(-1)
		} else {
			v.step(1)
		}
	case tea.MouseClickMsg:
		for i, r := range v.hits {
			if r.contains(m.X, m.Y) {
				v.choose(i)
			}
		}
	}
	return v, nil
}

// step moves d cards up or down in the column (nodes of a column are in
// order, one after the other).
func (v *FlowView) step(d int) {
	i := v.at()
	if i < 0 {
		return
	}
	first, end := i, i+1
	for first > 0 && v.nodes[first-1].col == v.nodes[i].col {
		first--
	}
	for end < len(v.nodes) && v.nodes[end].col == v.nodes[i].col {
		end++
	}
	v.choose(min(max(i+d, first), end-1))
}

// follow goes along a link, a broken one first; without a link, to the
// nearest card on that side.
func (v *FlowView) follow(d int) {
	i := v.at()
	if i < 0 {
		return
	}
	best := -1
	for _, l := range v.links {
		from, to := l.from, l.to
		if d < 0 {
			from, to = to, from
		}
		if from == i && (best < 0 || l.broken != "") {
			best = to
			if l.broken != "" {
				break
			}
		}
	}
	if best < 0 {
		dist := 1 << 30
		for j, n := range v.nodes {
			dc := (n.col - v.nodes[i].col) * d
			if gap := dc*10000 + abs(n.y-v.nodes[i].y); dc > 0 && gap < dist {
				best, dist = j, gap
			}
		}
	}
	v.choose(best)
}

// ---- model ---------------------------------------------------------------------

// build turns the report into cards and links.
func (v *FlowView) build() {
	rep := &v.rep
	v.nodes, v.links = v.nodes[:0], v.links[:0]
	const none = 1 << 30

	// A database behind its own Service, called by others and not open to
	// the outside, is something applications use: shown once, on the right.
	exposed, called := map[int]bool{}, map[resource.Ref]bool{}
	for _, e := range rep.Entries {
		for _, s := range e.Services {
			exposed[s] = true
		}
	}
	for i := range rep.Apps {
		for _, l := range rep.Apps[i].Uses {
			if l.Guessed {
				called[l.Ref] = true
			}
		}
	}
	store := map[int]bool{} // applications shown on the right only
	for i := range rep.Apps {
		if rep.Apps[i].Ref.Kind != resource.StatefulSets.ID() {
			continue
		}
		isCalled, isExposed := false, false
		for s, svc := range rep.Services {
			if slices.Contains(svc.Apps, i) {
				isCalled = isCalled || called[svc.Ref]
				isExposed = isExposed || exposed[s]
			}
		}
		store[i] = isCalled && !isExposed
	}

	index := map[string]int{}
	add := func(n flowNode) int {
		n.key = fmt.Sprintf("%d/%s", n.col, apps.Key(n.ref))
		if i, ok := index[n.key]; ok {
			return i
		}
		index[n.key] = len(v.nodes)
		v.nodes = append(v.nodes, n)
		return len(v.nodes) - 1
	}
	link := func(l flowLink) {
		if !slices.ContainsFunc(v.links, func(x flowLink) bool { return x.from == l.from && x.to == l.to }) {
			v.links = append(v.links, l)
		}
	}
	appNode := func(i, col int) flowNode {
		a := &rep.Apps[i]
		return flowNode{col: col, ref: a.Ref, title: v.name(a.Ref), sub: appState(a), health: appHealth(a), app: i, first: i}
	}

	appAt := map[int]int{}
	for i := range rep.Apps {
		if !store[i] {
			appAt[i] = add(appNode(i, flowApp))
		}
	}
	svcAt := map[int]int{}
	for s, svc := range rep.Services {
		n := v.serviceNode(svc, flowService)
		n.first = none
		for _, a := range svc.Apps {
			if !store[a] {
				n.first = min(n.first, a)
			}
		}
		if n.first == none && len(svc.Apps) > 0 {
			continue // only leads to stores
		}
		svcAt[s] = add(n)
		for _, a := range svc.Apps {
			if to, ok := appAt[a]; ok {
				link(flowLink{from: svcAt[s], to: to})
			}
		}
	}
	for _, e := range rep.Entries {
		n := flowNode{col: flowEntry, ref: e.Ref, title: v.name(e.Ref), sub: v.kindName(e.Ref), app: -1, first: none, health: render.HealthOK}
		if e.Ref.Kind == resource.Services.ID() && len(e.Services) == 1 {
			n.sub = map[string]string{"LoadBalancer": "load balancer", "NodePort": "node port"}[rep.Services[e.Services[0]].Type]
		}
		if len(e.Hosts) > 0 {
			n.title = textutil.Clean(e.Hosts[0])
			if len(e.Hosts) > 1 {
				n.sub += fmt.Sprintf(", +%d hosts", len(e.Hosts)-1)
			}
		}
		if len(e.Services) == 0 {
			n.sub, n.health = "leads to no Service", render.HealthWarn
		}
		for _, s := range e.Services {
			if to, ok := svcAt[s]; ok {
				n.first = min(n.first, v.nodes[to].first)
			}
		}
		from := add(n)
		for _, s := range e.Services {
			if to, ok := svcAt[s]; ok {
				link(flowLink{from: from, to: to})
			}
		}
	}
	for i := range rep.Apps {
		a := &rep.Apps[i]
		from, ok := appAt[i]
		if !ok {
			continue
		}
		// What it calls first: a call can break, a reference cannot.
		uses := slices.SortedStableFunc(slices.Values(a.Uses), func(x, y apps.Link) int {
			return cmp.Compare(btoi(y.Guessed), btoi(x.Guessed))
		})
		for _, u := range uses {
			n := flowNode{col: flowUse, ref: u.Ref, title: v.name(u.Ref), sub: v.kindName(u.Ref), app: -1, first: i, health: render.HealthOK}
			broken := ""
			if u.Guessed {
				if s := slices.IndexFunc(rep.Services, func(s apps.Service) bool { return s.Ref == u.Ref }); s >= 0 {
					n = v.serviceNode(rep.Services[s], flowUse)
					if as := rep.Services[s].Apps; len(as) == 1 && store[as[0]] {
						n = appNode(as[0], flowUse)
					}
					n.first = i
				}
				if a.Severity() > 0 {
					broken = callFailure(v.reason(a), u.Ref.Name)
				}
			}
			link(flowLink{from: from, to: add(n), guessed: u.Guessed, broken: broken})
		}
	}
	v.arrange()
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// arrange orders the cards of each column by the application they lead to
// and gives each its line, level with that application when there is room.
func (v *FlowView) arrange() {
	order := make([]int, len(v.nodes))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(i, j int) int {
		a, b := &v.nodes[i], &v.nodes[j]
		return cmp.Or(cmp.Compare(a.col, b.col), cmp.Compare(a.first, b.first))
	})
	pos := make([]int, len(order))
	sorted := make([]flowNode, len(order))
	for to, from := range order {
		sorted[to], pos[from] = v.nodes[from], to
	}
	v.nodes = sorted
	for i := range v.links {
		v.links[i].from, v.links[i].to = pos[v.links[i].from], pos[v.links[i].to]
	}
	// An application takes as many slots as the fullest column needs for it.
	need := map[int]int{}
	count := map[[2]int]int{}
	for _, n := range v.nodes {
		k := [2]int{n.col, n.first}
		count[k]++
		need[n.first] = max(need[n.first], count[k])
	}
	start, next := map[int]int{}, 0
	for _, first := range slices.Sorted(func(yield func(int) bool) {
		for k := range need {
			if !yield(k) {
				return
			}
		}
	}) {
		start[first] = next
		next += need[first]
	}
	clear(count)
	for i := range v.nodes {
		n := &v.nodes[i]
		k := [2]int{n.col, n.first}
		n.slot = start[n.first] + count[k]
		n.y = n.slot * flowPitch
		count[k]++
	}
}

func appState(a *apps.App) string {
	switch {
	case a.Problem != nil:
		return a.Problem.Status
	case a.Desired == 0:
		return "scaled to zero"
	case a.Ready < a.Desired:
		return fmt.Sprintf("%d/%d ready", a.Ready, a.Desired)
	}
	return plural(a.Ready, "pod")
}

func (v *FlowView) serviceNode(s apps.Service, col int) flowNode {
	n := flowNode{col: col, ref: s.Ref, title: v.name(s.Ref), app: -1, health: render.HealthOK}
	if len(s.Apps) == 0 {
		n.sub, n.health = "no application behind", render.HealthUnknown
		return n
	}
	if len(s.Apps) == 1 {
		n.app = s.Apps[0]
	}
	ready, desired, down := 0, 0, render.HealthWarn
	for _, a := range s.Apps {
		ready += v.rep.Apps[a].Ready
		desired += v.rep.Apps[a].Desired
		if v.rep.Apps[a].Severity() == problems.Critical {
			down = render.HealthBad
		}
	}
	n.sub = fmt.Sprintf("%d/%d ready", ready, desired)
	switch {
	case desired > 0 && ready == 0:
		n.health = down
	case ready < desired:
		n.health = render.HealthWarn
	}
	return n
}

func (v *FlowView) kindName(r resource.Ref) string {
	k, ok := v.env.Engine.LookupKind(r.Kind)
	if !ok {
		name, _, _ := strings.Cut(r.Kind, ".")
		return name
	}
	return cmp.Or(k.Singular, strings.ToLower(k.Title()))
}

var callFailures = []struct {
	re   *regexp.Regexp
	text string
}{
	{regexp.MustCompile(`(?i)refused`), "refused"},
	{regexp.MustCompile(`(?i)time[d -]*out|deadline exceeded`), "timeout"},
	{regexp.MustCompile(`(?i)no such host|name resolution|unknown host`), "not found"},
	{regexp.MustCompile(`(?i)unreachable|no route|cannot connect|can't connect|could not connect|failed to connect|connection (reset|failed|closed)`), "unreachable"},
}

// callFailure tells why a call to a Service failed, when the last words of
// an application name that Service and a connection failure.
func callFailure(words, service string) string {
	named := false
	for _, w := range strings.FieldsFunc(strings.ToLower(words), func(r rune) bool {
		return r != '-' && (r < '0' || r > '9') && (r < 'a' || r > 'z')
	}) {
		named = named || w == service
	}
	if named {
		for _, f := range callFailures {
			if f.re.MatchString(words) {
				return f.text
			}
		}
	}
	return ""
}

// ---- drawing -------------------------------------------------------------------

// View implements View.
func (v *FlowView) View(w, h int) string {
	if w <= 0 || h <= 0 {
		return ""
	}
	v.hits = v.hits[:0]
	if len(v.nodes) == 0 {
		return v.message(w, h)
	}
	th := v.env.Theme
	s := &th.S
	iw := max(1, w-4)
	sel := v.at()
	panelH := 0
	if h >= 20 {
		panelH = 7
	}
	const top = 4 // summary, blank, column titles, blank
	ih := max(1, h-top-panelH)
	total := 0
	for _, n := range v.nodes {
		total = max(total, n.y+flowCardH)
	}
	y := v.nodes[sel].y
	v.offset = max(0, min(min(v.offset, y), total-ih))
	if y+flowCardH > v.offset+ih {
		v.offset = y + flowCardH - ih
	}

	gap := min(16, max(5, iw/12))
	cardW := max(6, (iw-gap*(flowCols-1))/flowCols)
	colX := func(c int) int { return c * (cardW + gap) }

	canvas := v.canvas(sel, cardW, gap, ih)
	titles := ""
	rows := make([]string, ih)
	next := 0
	for c := range flowCols {
		titles = textutil.PadStyled(titles, colX(c)) + s.Faint.Render(textutil.Truncate(flowTitles[c], cardW, ""))
		col := make([]string, ih)
		for ; next < len(v.nodes) && v.nodes[next].col == c; next++ {
			n := &v.nodes[next]
			v.hits = append(v.hits, rect{x: colX(c) + 2, y: n.y - v.offset + top, w: cardW, h: flowCardH})
			if n.y+flowCardH <= v.offset || n.y >= v.offset+ih {
				continue
			}
			sub := s.Muted
			if n.health == render.HealthBad || n.health == render.HealthWarn {
				sub = th.HealthStyle(n.health)
			}
			text := max(1, cardW-4)
			title := n.title
			if textutil.Width(title) > text {
				title = n.ref.Name // it tells more than its namespace
			}
			for j, l := range card(th, cardW, flowCardH, n.health, next == sel, []string{
				s.Bold.Render(textutil.Truncate(title, text, th.Icons.Ellipsis)),
				sub.Render(textutil.Truncate(textutil.Clean(n.sub), text, th.Icons.Ellipsis)),
			}) {
				if at := n.y - v.offset + j; at >= 0 && at < ih {
					col[at] = l
				}
			}
		}
		for i := range rows {
			rows[i] += textutil.PadStyled(col[i], cardW)
			if c < flowCols-1 {
				rows[i] += canvas[c][i]
			}
		}
	}
	head := v.summary()
	if total-v.offset > ih {
		head = spread(head, s.Faint.Render(th.Icons.SortDesc+" more below"), iw, th.Icons.Ellipsis)
	}
	out := th.Paint(textutil.Fit("  "+head+"\n\n  "+titles+"\n\n  "+strings.Join(rows, "\n  "), w, h-panelH), w, theme.TintCanvas)
	if panelH > 0 {
		out += "\n" + v.info(sel, w, panelH)
	}
	return out
}

// Directions a link takes from a cell.
const (
	goLeft = 1 << iota
	goRight
	goUp
	goDown
)

var linkGlyphs = map[int]string{
	goLeft: "─", goRight: "─", goLeft | goRight: "─", goUp: "│", goDown: "│", goUp | goDown: "│",
	goLeft | goDown: "╮", goLeft | goUp: "╯", goRight | goDown: "╭", goRight | goUp: "╰",
	goLeft | goRight | goDown: "┬", goLeft | goRight | goUp: "┴",
	goUp | goDown | goRight: "├", goUp | goDown | goLeft: "┤", goLeft | goRight | goUp | goDown: "┼",
}

// linkCell is a cell of the space between two columns.
type linkCell struct {
	dirs   int
	rank   int // the most important link through it: 1 plain, 2 broken, 3 selected
	dashed bool
	text   string // an arrowhead or a letter of a label
	bad    bool
}

// canvas draws the links, one block per space between two columns.
func (v *FlowView) canvas(sel, cardW, gap, ih int) [flowCols - 1][]string {
	th := v.env.Theme
	ascii := th.Icons.Mode == theme.IconsASCII
	var cells [flowCols - 1][][]linkCell
	for c := range cells {
		cells[c] = make([][]linkCell, ih)
		for i := range cells[c] {
			cells[c][i] = make([]linkCell, gap)
		}
	}
	lanes := map[int]int{} // source → vertical line, one each while they last
	used := [flowCols]int{}
	arrow := "▶"
	if ascii {
		arrow = ">"
	}
	type label struct {
		c, x, y int
		text    string
	}
	var labels []label
	for _, l := range v.links {
		from, to := v.nodes[l.from], v.nodes[l.to]
		c := from.col
		rank := 1
		if l.broken != "" {
			rank = 2
		}
		if l.from == sel || l.to == sel {
			rank = 3
		}
		put := func(x, y, dirs int) *linkCell {
			if y -= v.offset; y < 0 || y >= ih {
				return &linkCell{}
			}
			k := &cells[c][y][x]
			if k.rank == 0 {
				k.dashed = true // until a plain link goes through
			}
			k.dirs |= dirs
			k.dashed = k.dashed && l.guessed
			k.bad = k.bad && k.rank > rank || l.broken != "" && rank >= k.rank
			k.rank = max(k.rank, rank)
			return k
		}
		y0, y1 := from.y+2, to.y+2
		lane, ok := lanes[l.from]
		if !ok {
			room := max(1, gap-4)
			lane = 1 + (used[c]*2)%room
			lanes[l.from] = lane
			used[c]++
		}
		if y0 == y1 {
			for x := range gap {
				put(x, y0, goLeft|goRight)
			}
		} else {
			for x := range lane {
				put(x, y0, goLeft|goRight)
			}
			turn, back, step := goDown, goUp, 1
			if y1 < y0 {
				turn, back, step = goUp, goDown, -1
			}
			put(lane, y0, goLeft|turn)
			for y := y0 + step; y != y1; y += step {
				put(lane, y, goUp|goDown)
			}
			put(lane, y1, back|goRight)
			for x := lane + 1; x < gap; x++ {
				put(x, y1, goLeft|goRight)
			}
		}
		put(gap-1, y1, 0).text = arrow
		if l.broken != "" {
			labels = append(labels, label{c, max(0, gap-1-len(l.broken)), y1 - 1 - v.offset, l.broken})
		}
	}
	for _, lb := range labels {
		if lb.y < 0 || lb.y >= ih || len(lb.text) > gap {
			continue
		}
		for i, r := range lb.text {
			cells[lb.c][lb.y][lb.x+i] = linkCell{rank: 2, bad: true, text: string(r)}
		}
	}
	var out [flowCols - 1][]string
	for c := range cells {
		out[c] = make([]string, ih)
		for y, row := range cells[c] {
			var b strings.Builder
			for _, k := range row {
				b.WriteString(v.linkStyle(k).Render(k.glyph(ascii)))
			}
			out[c][y] = b.String()
		}
	}
	return out
}

func (v *FlowView) linkStyle(k linkCell) lipgloss.Style {
	th := v.env.Theme
	switch {
	case k.bad:
		return th.HealthStyle(render.HealthBad)
	case k.rank == 3:
		return th.S.Accent
	}
	return th.S.ChartArea
}

func (k linkCell) glyph(ascii bool) string {
	switch {
	case k.text != "":
		return k.text
	case k.dirs == 0:
		return " "
	}
	g := linkGlyphs[k.dirs]
	if ascii {
		switch g {
		case "─":
			return "-"
		case "│":
			return "|"
		}
		return "+"
	}
	if k.dashed {
		switch g {
		case "─":
			return "╌"
		case "│":
			return "╎"
		}
	}
	return g
}

// info tells more about the card under the cursor.
func (v *FlowView) info(sel, w, h int) string {
	th := v.env.Theme
	s := &th.S
	n := v.nodes[sel]
	iw := max(1, w-4)
	title := s.Bold.Render(v.name(n.ref)) + "   " + s.Muted.Render(v.kindName(n.ref))
	var lines []string
	row := func(k, val string) {
		if val != "" {
			lines = append(lines, s.Muted.Render(textutil.Pad(k, 11, false, ""))+val)
		}
	}
	if a := v.nodeApp(n); a != nil {
		if a.Problem != nil {
			title += "   " + th.HealthStyle(appHealth(a)).Bold(true).Render(a.Problem.Status)
			key := "Reason"
			if v.words(a) != "" {
				key = "Last line"
			}
			row(key, v.reason(a))
			title = spread(title, s.Muted.Render(v.since(a)), iw, th.Icons.Ellipsis)
		}
		row("Pods", fmt.Sprintf("%d/%d ready", a.Ready, a.Desired))
		row("Image", textutil.Clean(a.Image))
		if u := v.usage(a); u.ok {
			row("Usage", formatCPU(last(u.cpu))+s.Muted.Render(" cpu   ")+formatMemory(last(u.mem))+s.Muted.Render(" memory"))
		}
	}
	if n.col == flowUse {
		var by []string
		for _, l := range v.links {
			if l.to == sel {
				name := v.nodes[l.from].title
				if l.guessed {
					name += s.Muted.Render(" (guessed from " + v.via(l) + ")")
				}
				by = append(by, name)
			}
		}
		lines = append([]string{s.Muted.Render(textutil.Pad("Used by", 11, false, "")) + strings.Join(by, ", ")}, lines...)
	}
	var keys []string
	for _, b := range v.objectHelp(v.Selection()) {
		keys = append(keys, s.Bold.Render(b.Help().Key)+" "+s.Muted.Render(b.Help().Desc))
	}
	body := []string{title}
	room := h - 4
	body = append(body, lines[:min(len(lines), room)]...)
	for len(body) < 1+room {
		body = append(body, "")
	}
	body = append(body, strings.Join(keys, "   "))
	for i := range body {
		body[i] = "  " + textutil.TruncateStyled(body[i], iw, th.Icons.Ellipsis)
	}
	return th.Paint(textutil.Fit("\n"+strings.Join(body, "\n"), w, h), w, theme.TintRaised)
}

func (v *FlowView) nodeApp(n flowNode) *apps.App {
	if n.app < 0 || n.app >= len(v.rep.Apps) {
		return nil
	}
	return &v.rep.Apps[n.app]
}

// via names the variable a guessed link was read from.
func (v *FlowView) via(l flowLink) string {
	a, to := v.nodeApp(v.nodes[l.from]), v.nodes[l.to]
	if a == nil {
		return ""
	}
	for _, u := range a.Uses {
		if !u.Guessed {
			continue
		}
		if u.Ref == to.ref {
			return u.Via
		}
		for _, svc := range v.rep.Services {
			if svc.Ref == u.Ref && to.app >= 0 && slices.Contains(svc.Apps, to.app) {
				return u.Via
			}
		}
	}
	return "its environment"
}

var _ AppScreen = (*FlowView)(nil)
