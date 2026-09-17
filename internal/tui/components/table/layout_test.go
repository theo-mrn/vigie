package table

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func widthOf(m *Model, id string) int {
	ws := m.Widths()
	for i, c := range m.Columns() {
		if c.ID == id {
			return ws[i]
		}
	}
	return -1
}

// TestContentAwareStatusNotTruncated is the motivating case: at 80 columns
// with the seed, STATUS ("CrashLoopBackOff") and RESTARTS ("37 (40s ago)")
// keep their full text; NAME, the flexible column, absorbs the shortage.
func TestContentAwareStatusNotTruncated(t *testing.T) {
	f := enginetest.New(enginetest.WithNow(now))
	k, _ := f.LookupKind(resource.Pods.ID())
	cases := []struct {
		ns   string
		w    int
		want []string
	}{
		// An 80-column terminal: the table is 76 wide (detail panel collapsed).
		{engine.AllNamespaces, 76, []string{"CrashLoopBackOff", "ImagePullBackOff", "ContainerCreating"}},
		// NAME ≥ STATUS > … > SEC > metrics: the SEC badge and CPU/MEM give
		// way so names stay readable.
		{"payments", 76, []string{"CrashLoopBackOff", "37 (40s ago)", "55m", "worker-ttkck2rkg-kghgf"}},
		{"payments", 100, []string{"CrashLoopBackOff", "37 (40s ago)", "1C 1H 1M 1L", "55m"}},
		{"checkout", 76, []string{"ImagePullBackOff", "ContainerCreating"}},
		{engine.AllNamespaces, 110, []string{"CrashLoopBackOff", "37 (40s ago)", "ContainerCreating", "3 (4m ago)"}},
	}
	for _, tc := range cases {
		snap := f.List(engine.Query{Kind: k, Namespace: tc.ns})
		m := newTable(t, tc.w, 30)
		m.SetAllNamespaces(tc.ns == engine.AllNamespaces)
		m.SetData(snap.Columns, snap.Rows)
		out := strings.Join(plain(m.View()), "\n")
		for _, want := range tc.want {
			if !strings.Contains(out, want) {
				t.Errorf("ns %q width %d: %q truncated or hidden:\n%s", tc.ns, tc.w, want, out)
			}
		}
	}
}

func TestContentAwareShrinksOversizedMinWidth(t *testing.T) {
	m := newTable(t, 120, 5)
	c := []render.Column{
		{ID: "name", Title: "NAME", MinWidth: 20, Flex: 3},
		{ID: "restarts", Title: "RESTARTS", MinWidth: 20, Align: render.AlignRight},
		{ID: "status", Title: "STATUS", MinWidth: 30, Flex: 1},
	}
	rows := []render.Row{{UID: "a", Name: "a", Cells: []render.Cell{render.Text("api"), render.Text("0"), render.Text("Running")}}}
	m.SetData(c, rows)
	if got := widthOf(&m, "restarts"); got != len("RESTARTS")+1 {
		t.Errorf("fixed column must take its natural width (title), got %d", got)
	}
	ws := m.Widths()
	total := gutter + colGap*2
	for _, w := range ws {
		total += w
	}
	if total != 120 {
		t.Errorf("widths %v do not fill the table (%d)", ws, total)
	}
	if widthOf(&m, "name") <= widthOf(&m, "status") {
		t.Errorf("remaining space must follow Flex: %v", ws)
	}
}

func TestContentAwareFlexTruncatedFirst(t *testing.T) {
	m := newTable(t, 56, 5)
	c := []render.Column{
		{ID: "name", Title: "NAME", MinWidth: 20, Flex: 1},
		{ID: "status", Title: "STATUS", MinWidth: 10},
		{ID: "restarts", Title: "RESTARTS", MinWidth: 8, Align: render.AlignRight},
	}
	rows := []render.Row{{UID: "a", Name: "a", Cells: []render.Cell{
		render.Text("a-very-long-pod-name-that-does-not-fit-anywhere"), render.Text("CrashLoopBackOff"), render.Text("37 (40s ago)"),
	}}}
	m.SetData(c, rows)
	line := plain(m.View())[1]
	if !strings.Contains(line, "CrashLoopBackOff") || !strings.Contains(line, "37 (40s ago)") || !strings.Contains(line, "…") {
		t.Fatalf("flex column must be the one truncated: %q", line)
	}
	if m.HiddenColumns() != 0 {
		t.Fatalf("nothing should be dropped at 56 columns")
	}
}

func TestPendingReservesMinWidth(t *testing.T) {
	m := newTable(t, 80, 4)
	c := []render.Column{
		{ID: "name", Title: "NAME", MinWidth: 10, Flex: 1},
		{ID: SecurityColumnID, Title: "SEC", MinWidth: 8},
	}
	rows := []render.Row{
		{UID: "a", Name: "a", Cells: []render.Cell{render.Text("a"), {Pending: true}}},
		{UID: "b", Name: "b", Cells: []render.Cell{render.Text("b"), {Pending: true}}},
	}
	m.SetData(c, rows)
	before := widthOf(&m, SecurityColumnID)
	rows[0].Cells[1] = render.Cell{Text: "2C 1H", Health: render.HealthBad}
	m.SetData(c, rows)
	if after := widthOf(&m, SecurityColumnID); before != 8 || after != before {
		t.Fatalf("pending column jumped: %d → %d", before, after)
	}
	out := plain(m.View())
	if !strings.Contains(out[1], "2C 1H") || !strings.Contains(out[2], "…") {
		t.Fatalf("badge or placeholder missing: %q", out)
	}
}

func TestBadgeColorsPerSeverity(t *testing.T) {
	m := newTable(t, 60, 3)
	c := []render.Column{{ID: "name", Title: "NAME", MinWidth: 10, Flex: 1}, {ID: SecurityColumnID, Title: "SEC", MinWidth: 8}}
	m.SetData(c, []render.Row{
		{UID: "z", Name: "z", Cells: []render.Cell{render.Text("z"), render.Text("-")}},
		{UID: "a", Name: "a", Cells: []render.Cell{render.Text("a"), {Text: "2C 1M", Health: render.HealthBad}}},
	})
	line := strings.Split(m.View(), "\n")[2] // not the selected row
	if !strings.Contains(ansi.Strip(line), "2C 1M") {
		t.Fatalf("badge text missing: %q", ansi.Strip(line))
	}
	crit := m.th.HealthStyle(render.HealthBad).Bold(true).Render("2C")
	med := m.th.HealthStyle(render.HealthWarn).Render("1M")
	if !strings.Contains(line, crit) || !strings.Contains(line, med) {
		t.Fatalf("badge parts must be styled per severity: %q", line)
	}
}

func TestTimeRelativeCells(t *testing.T) {
	clock := now
	th := newTable(t, 60, 5).th
	m := New(th, func() time.Time { return clock })
	m.SetSize(60, 5)
	c := []render.Column{
		{ID: "name", Title: "NAME", MinWidth: 10, Flex: 1},
		{ID: "restarts", Title: "RESTARTS", MinWidth: 8, Align: render.AlignRight},
		{ID: "seen", Title: "LAST SEEN", MinWidth: 9, Align: render.AlignRight},
	}
	mk := func(name string, restarts int, last time.Duration, seen time.Duration) render.Row {
		r := render.Row{UID: enginetest.UID(name), Name: name, Cells: []render.Cell{
			render.Text(name), render.Text("0"), {Text: render.FormatAge(now.Add(-seen), now), Time: now.Add(-seen)},
		}}
		if restarts > 0 {
			r.Cells[1] = render.Cell{
				Text:     strconv.Itoa(restarts) + " (" + render.FormatAge(now.Add(-last), now) + " ago)",
				Template: strconv.Itoa(restarts) + " (" + render.AgePlaceholder + " ago)",
				Time:     now.Add(-last),
			}
		}
		return r
	}
	rows := []render.Row{mk("a", 14, 3*time.Minute, 5*time.Minute), mk("b", 2, time.Hour, time.Minute), mk("c", 0, 0, 2*time.Hour)}
	m.SetData(c, rows)
	if out := strings.Join(plain(m.View()), "\n"); !strings.Contains(out, "14 (3m ago)") || !strings.Contains(out, "5m") {
		t.Fatalf("render-time text: %s", out)
	}
	clock = now.Add(10 * time.Minute)
	out := strings.Join(plain(m.View()), "\n")
	if !strings.Contains(out, "14 (13m ago)") || !strings.Contains(out, "15m") || !strings.Contains(out, "130m") {
		t.Fatalf("time cells must be recomputed at display time: %s", out)
	}
	// Pure ages sort by time: most recent first.
	m.SortBy("seen", false)
	if got := names(&m); strings.Join(got, ",") != "b,a,c" {
		t.Errorf("sort by LAST SEEN = %v", got)
	}
	// "N ({age} ago)" sorts by the count.
	m.SortBy("restarts", true)
	if got := names(&m); strings.Join(got, ",") != "a,b,c" {
		t.Errorf("sort by RESTARTS desc = %v", got)
	}
}

// TestColumnPriorities checks the order in which columns give way as the
// table narrows: wide < metrics < SEC < AGE < RESTARTS < READY < STATUS,
// and that STATUS is never truncated while a lower-priority column shows.
func TestColumnPriorities(t *testing.T) {
	f := enginetest.New(enginetest.WithNow(now))
	k, _ := f.LookupKind(resource.Pods.ID())
	snap := f.List(engine.Query{Kind: k, Namespace: "payments"})
	rank := map[string]int{"status": 1, "ready": 2, "restarts": 3, "age": 5, SecurityColumnID: 6,
		enginetest.MetricsCPUColumnID: 7, enginetest.MetricsMemColumnID: 7}
	for w := 50; w <= 160; w++ {
		m := newTable(t, w, 10)
		m.SetData(snap.Columns, snap.Rows)
		ws := m.Widths()
		shown := map[string]int{}
		for i, c := range m.Columns() {
			if ws[i] > 0 {
				shown[c.ID] = ws[i]
			}
		}
		if _, ok := shown["name"]; !ok {
			t.Fatalf("width %d: NAME hidden", w)
		}
		for id, r := range rank {
			if _, ok := shown[id]; !ok {
				continue
			}
			for other, ro := range rank {
				if ro < r {
					if _, ok := shown[other]; !ok {
						t.Errorf("width %d: %s shown but more important %s hidden (%v)", w, id, other, shown)
					}
				}
			}
			if r > 1 && shown["status"] < len("CrashLoopBackOff") {
				t.Errorf("width %d: STATUS truncated to %d while %s shows", w, shown["status"], id)
			}
		}
	}
}
