package table

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"

	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/tui/keys"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

var now = enginetest.Epoch

func newTable(t testing.TB, w, h int) Model {
	t.Helper()
	th := theme.MustNew(theme.Dark, colorprofile.TrueColor, true, theme.IconsAuto)
	m := New(th, func() time.Time { return now })
	m.SetSize(w, h)
	return m
}

func cols() []render.Column {
	return []render.Column{
		{ID: "name", Title: "NAME", MinWidth: 10, Flex: 2},
		{ID: "ready", Title: "READY", MinWidth: 5},
		{ID: "status", Title: "STATUS", MinWidth: 10, Flex: 1},
		{ID: "restarts", Title: "RESTARTS", MinWidth: 8, Align: render.AlignRight},
		{ID: "ip", Title: "IP", MinWidth: 12, Wide: true},
		{ID: "age", Title: "AGE", MinWidth: 5, Align: render.AlignRight, Type: render.ColumnAge},
	}
}

func row(ns, name, ready, status, restarts string, age time.Duration, labels map[string]string) render.Row {
	return render.Row{
		UID: enginetest.UID(ns + "/" + name), Namespace: ns, Name: name, Created: now.Add(-age), Labels: labels,
		Cells: []render.Cell{
			render.Text(name), render.Text(ready), {Text: status, Health: render.HealthOK},
			render.Text(restarts), {Text: "10.0.0.1", Attr: render.AttrCode}, render.Text("stale"),
		},
	}
}

func sample() []render.Row {
	return []render.Row{
		row("payments", "api-1", "2/2", "Running", "0", 3*24*time.Hour, map[string]string{"app": "api", "tier": "web"}),
		row("payments", "api-2", "1/2", "CrashLoopBackOff", "37 (40s ago)", 3*24*time.Hour, map[string]string{"app": "api", "tier": "web"}),
		row("payments", "worker-1", "1/1", "Running", "2", time.Hour, map[string]string{"app": "worker"}),
		row("checkout", "web-10", "1/1", "Running", "10", 5*time.Minute, map[string]string{"app": "web", "tier": "db"}),
		row("checkout", "web-9", "0/1", "Pending", "0", 20*time.Second, map[string]string{"app": "web"}),
	}
}

func names(m *Model) []string {
	out := make([]string, m.Len())
	for i := range out {
		r, _ := m.VisibleRow(i)
		out[i] = r.Name
	}
	return out
}

func plain(s string) []string { return strings.Split(ansi.Strip(s), "\n") }

func TestViewExactSizeAndAgeAtViewTime(t *testing.T) {
	m := newTable(t, 70, 8)
	m.SetData(cols(), sample())
	lines := plain(m.View())
	if len(lines) != 8 {
		t.Fatalf("got %d lines, want 8", len(lines))
	}
	for i, l := range lines {
		if w := ansi.StringWidth(l); w != 70 {
			t.Errorf("line %d has width %d: %q", i, w, l)
		}
	}
	if !strings.Contains(lines[0], "NAME") || strings.Contains(lines[0], "IP") {
		t.Errorf("header should show narrow columns only: %q", lines[0])
	}
	// AGE comes from Row.Created and the clock, not from the stale cell.
	if !strings.Contains(lines[1], "3d") || strings.Contains(lines[1], "stale") {
		t.Errorf("age not recomputed: %q", lines[1])
	}
	if !strings.Contains(lines[5], "20s") {
		t.Errorf("age of last row: %q", lines[5])
	}
}

func TestAgeOfARowWithoutDate(t *testing.T) {
	c := []render.Column{{ID: "name", Title: "NAME", MinWidth: 6}, {ID: "since", Title: "SINCE", MinWidth: 5, Type: render.ColumnAge}}
	m := newTable(t, 40, 5)
	r := render.Row{UID: "a", Name: "a", Cells: []render.Cell{{Text: "a"}, {Text: "-"}}}
	m.SetData(c, []render.Row{r})
	if out := ansi.Strip(m.View()); strings.Contains(out, "unknown") || !strings.Contains(out, "-") {
		t.Errorf("row without a date:\n%s", out)
	}
}

func TestWideAndNamespaceColumns(t *testing.T) {
	m := newTable(t, 100, 6)
	m.SetData(cols(), sample())
	m.SetWide(true)
	m.SetAllNamespaces(true)
	h := plain(m.View())[0]
	if !strings.HasPrefix(strings.TrimSpace(h), "NAMESPACE") || !strings.Contains(h, "IP") {
		t.Fatalf("header = %q", h)
	}
	if got := m.Columns()[0].ID; got != NamespaceColumnID {
		t.Fatalf("first column = %q", got)
	}
}

func TestNarrowDropsColumnsButKeepsName(t *testing.T) {
	m := newTable(t, 30, 5)
	m.SetData(cols(), sample())
	h := plain(m.View())[0]
	if !strings.Contains(h, "NAME") {
		t.Fatalf("NAME must stay: %q", h)
	}
	if m.HiddenColumns() == 0 {
		t.Fatal("expected hidden columns at width 30")
	}
	for _, l := range plain(m.View()) {
		if ansi.StringWidth(l) != 30 {
			t.Fatalf("width %d: %q", ansi.StringWidth(l), l)
		}
	}
}

func TestTruncationUnicodeWidth(t *testing.T) {
	m := newTable(t, 24, 3)
	rows := []render.Row{{UID: "u", Name: "x", Cells: []render.Cell{render.Text("日本語の名前がとても長いポッド")}}}
	m.SetData([]render.Column{{ID: "name", Title: "NAME", MinWidth: 10}}, rows)
	l := plain(m.View())[1]
	if ansi.StringWidth(l) != 24 {
		t.Fatalf("width = %d", ansi.StringWidth(l))
	}
	if !strings.Contains(l, "…") {
		t.Fatalf("expected ellipsis: %q", l)
	}
}

func TestPendingCellPlaceholder(t *testing.T) {
	m := newTable(t, 40, 3)
	rows := []render.Row{{UID: "u", Name: "x", Cells: []render.Cell{render.Text("x"), {Pending: true, Text: "secret"}}}}
	m.SetData([]render.Column{{ID: "name", Title: "NAME", MinWidth: 10}, {ID: "p", Title: "VULNS", MinWidth: 6}}, rows)
	l := plain(m.View())[1]
	if strings.Contains(l, "secret") || !strings.Contains(l, "…") {
		t.Fatalf("pending cell: %q", l)
	}
}

func TestSelectionFollowsUID(t *testing.T) {
	m := newTable(t, 70, 10)
	rows := sample()
	m.SetData(cols(), rows)
	m.SelectName("checkout", "web-10")
	// A new row is inserted before the selection and another is removed.
	updated := append([]render.Row{row("a", "aaa", "1/1", "Running", "0", time.Hour, nil)}, rows[1:]...)
	m.SetData(cols(), updated)
	if r, _ := m.Selected(); r.Name != "web-10" {
		t.Fatalf("selection jumped to %q", r.Name)
	}
	// The selected row disappears: the cursor stays at the same index.
	cur := m.Cursor()
	var without []render.Row
	for _, r := range updated {
		if r.Name != "web-10" {
			without = append(without, r)
		}
	}
	m.SetData(cols(), without)
	if m.Cursor() != cur {
		t.Fatalf("cursor moved from %d to %d", cur, m.Cursor())
	}
}

func TestSortNumericReadyAgeAndNatural(t *testing.T) {
	m := newTable(t, 80, 10)
	m.SetData(cols(), sample())

	m.SortBy("restarts", false)
	if got := names(&m); fmt.Sprint(got) != "[web-9 api-1 worker-1 web-10 api-2]" {
		t.Fatalf("restarts asc = %v", got)
	}
	m.SortBy("age", false)
	if got := names(&m); got[0] != "web-9" || got[4] != "api-2" && got[4] != "api-1" {
		t.Fatalf("age asc = %v", got)
	}
	m.SortBy("ready", false)
	if got := names(&m); got[0] != "web-9" || got[1] != "api-2" {
		t.Fatalf("ready asc = %v", got)
	}
	m.SortBy("name", false)
	if got := names(&m); fmt.Sprint(got) != "[api-1 api-2 web-9 web-10 worker-1]" {
		t.Fatalf("natural name sort = %v", got)
	}
	m.ReverseSort()
	if got := names(&m); got[0] != "worker-1" {
		t.Fatalf("reverse = %v", got)
	}
	if id, desc := m.SortState(); id != "name" || !desc {
		t.Fatalf("state = %s %v", id, desc)
	}
}

func TestSortKeyParsing(t *testing.T) {
	cases := []struct {
		a, b string
		dur  bool
	}{
		{"250m", "1", false}, {"128Mi", "1Gi", false}, {"45s", "5m", true}, {"5m12s", "1h", true}, {"3d", "2y", true},
		{"10.0.0.9", "10.0.0.10", false}, {"1/2", "2/2", false}, {"9", "10", false}, {"node-9", "node-10", false},
	}
	for _, c := range cases {
		ka, kb := parseSortKey(c.a, c.dur), parseSortKey(c.b, c.dur)
		if ka.class != kb.class || compareKeys(&ka, &kb) >= 0 {
			t.Errorf("%q should sort before %q (%+v %+v)", c.a, c.b, ka, kb)
		}
	}
	if parseSortKey("<none>", false).class != 2 {
		t.Error("<none> should be empty")
	}
}

func TestSortNextCycles(t *testing.T) {
	m := newTable(t, 80, 10)
	m.SetData(cols(), sample())
	m.SortNext()
	if id, _ := m.SortState(); id != "name" {
		t.Fatalf("first SortNext = %q", id)
	}
	m.SortPrev()
	m.SortPrev()
	if id, _ := m.SortState(); id != "restarts" {
		t.Fatalf("SortPrev wraps to = %q", id)
	}
}

func TestFuzzyFilterAcrossCells(t *testing.T) {
	m := newTable(t, 80, 10)
	m.SetData(cols(), sample())
	m.SetFilter("crash")
	if got := names(&m); fmt.Sprint(got) != "[api-2]" {
		t.Fatalf("crash = %v", got)
	}
	m.SetFilter("wrk")
	if got := names(&m); fmt.Sprint(got) != "[worker-1]" {
		t.Fatalf("fuzzy wrk = %v", got)
	}
	m.SetFilter("api run")
	if got := names(&m); fmt.Sprint(got) != "[api-1]" {
		t.Fatalf("AND terms = %v", got)
	}
	m.SetFilter("zzzz")
	if m.Len() != 0 || !strings.Contains(ansi.Strip(m.View()), "No match") {
		t.Fatal("expected empty match state")
	}
	m.SetFilter("")
	if m.Len() != 5 {
		t.Fatalf("cleared filter = %d rows", m.Len())
	}
}

func TestLabelFilter(t *testing.T) {
	m := newTable(t, 80, 10)
	m.SetData(cols(), sample())
	m.SetFilter("l:app=api")
	if got := names(&m); fmt.Sprint(got) != "[api-1 api-2]" {
		t.Fatalf("l:app=api = %v", got)
	}
	m.SetFilter("l:tier!=web,app")
	if got := names(&m); fmt.Sprint(got) != "[worker-1 web-10 web-9]" {
		t.Fatalf("l:tier!=web = %v", got)
	}
	m.SetFilter("l:tier l:app=web")
	if got := names(&m); fmt.Sprint(got) != "[web-10]" {
		t.Fatalf("exists + eq = %v", got)
	}
	m.SetFilter("l:!tier pend")
	if got := names(&m); fmt.Sprint(got) != "[web-9]" {
		t.Fatalf("not exists + fuzzy = %v", got)
	}
}

func TestMarksSurviveUpdatesAndDropWhenGone(t *testing.T) {
	m := newTable(t, 80, 10)
	rows := sample()
	m.SetData(cols(), rows)
	m.ToggleMark() // api-1, moves down
	m.ToggleMark() // api-2
	if m.MarkedCount() != 2 {
		t.Fatalf("marked = %d", m.MarkedCount())
	}
	m.SetData(cols(), rows[1:])
	if m.MarkedCount() != 1 || m.Marked()[0].Name != "api-2" {
		t.Fatalf("marks after update = %v", m.Marked())
	}
	m.ClearMarks()
	if m.MarkedCount() != 0 {
		t.Fatal("clear")
	}
}

func TestKeysAndMouse(t *testing.T) {
	m := newTable(t, 80, 4) // 3 visible rows
	m.SetData(cols(), sample())
	km := keys.Default()
	press := func(s string, code rune, mod tea.KeyMod) {
		m.HandleKey(tea.KeyPressMsg{Code: code, Text: s, Mod: mod}, km)
	}
	press("j", 'j', 0)
	press("j", 'j', 0)
	press("j", 'j', 0)
	if m.Cursor() != 3 || m.Offset() != 1 {
		t.Fatalf("cursor/offset = %d/%d", m.Cursor(), m.Offset())
	}
	press("G", 'G', 0)
	if m.Cursor() != 4 {
		t.Fatalf("G = %d", m.Cursor())
	}
	press("g", 'g', 0)
	if m.Cursor() != 0 || m.Offset() != 0 {
		t.Fatalf("g = %d/%d", m.Cursor(), m.Offset())
	}
	press("", 'd', tea.ModCtrl)
	if m.Cursor() != 1 {
		t.Fatalf("ctrl+d = %d", m.Cursor())
	}
	if !m.HandleKey(tea.KeyPressMsg{Code: tea.KeyRight, Mod: tea.ModShift}, km) {
		t.Fatal("shift+right not handled")
	}
	if id, _ := m.SortState(); id != "name" {
		t.Fatalf("sort = %q", id)
	}
	m.HandleMouse(tea.MouseClickMsg{Button: tea.MouseLeft, Y: 3}, 3)
	if m.Cursor() != m.Offset()+2 {
		t.Fatalf("click selected %d", m.Cursor())
	}
	m.HandleMouse(tea.MouseWheelMsg{Button: tea.MouseWheelDown}, 0)
	if m.Offset() != 2 {
		t.Fatalf("wheel offset = %d", m.Offset())
	}
}

func TestColorlessProfileStillShowsState(t *testing.T) {
	th := theme.MustNew(theme.Dark, colorprofile.ASCII, true, theme.IconsASCII)
	m := New(th, func() time.Time { return now })
	m.SetSize(60, 4)
	rows := sample()
	rows[1].Health = render.HealthBad
	m.SetData(cols(), rows)
	lines := plain(m.View())
	if !strings.HasPrefix(lines[1], ">") || !strings.Contains(lines[2], "x") || !strings.Contains(lines[2], "CrashLoop") {
		t.Fatalf("ascii rows:\n%s", strings.Join(lines, "\n"))
	}
}
