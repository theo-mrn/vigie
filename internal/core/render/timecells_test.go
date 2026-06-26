package render

import (
	"strings"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// expand renders a time-relative cell the way the table does (ADR 0004).
func expand(c Cell, now time.Time) string {
	if c.Time.IsZero() {
		return c.Text
	}
	tmpl := c.Template
	if tmpl == "" {
		tmpl = AgePlaceholder
	}
	return strings.ReplaceAll(tmpl, AgePlaceholder, FormatAge(c.Time, now))
}

// TestTimeCellsStayFresh checks that every time-relative cell renders the
// same text as the renderer at render time, and a fresher one later.
func TestTimeCellsStayFresh(t *testing.T) {
	later := testNow.Add(10 * time.Minute)
	check := func(name string, c Cell, wantNow, wantLater string) {
		t.Helper()
		if c.Time.IsZero() {
			t.Fatalf("%s: cell %+v is not time-relative", name, c)
		}
		if got := expand(c, testNow); got != wantNow || c.Text != wantNow {
			t.Errorf("%s at render time: expand=%q text=%q, want %q", name, got, c.Text, wantNow)
		}
		if got := expand(c, later); got != wantLater {
			t.Errorf("%s later = %q, want %q", name, got, wantLater)
		}
	}

	pods := loadFixtures(t, "pods.yaml")
	pr := podRenderer{}
	c := cellsByID(pr.Columns(), pr.Row(findFixture(t, pods, "pods", "api-7f9c-x2").Obj, testNow))
	check("pod restarts", c["restarts"], "5 (3m ago)", "5 (13m ago)")
	if c["restarts"].Template != "5 ("+AgePlaceholder+" ago)" {
		t.Errorf("restarts template = %q", c["restarts"].Template)
	}

	cl := loadFixtures(t, "cluster.yaml")
	er := eventRenderer{}
	c = cellsByID(er.Columns(), er.Row(findFixture(t, cl, resource.Events.ID(), "api-7f9c-x2.17a").Obj, testNow))
	check("event last seen", c["last-seen"], "2m", "12m")
	check("event first seen", c["first-seen"], "60m", "70m")

	wl := loadFixtures(t, "workloads.yaml")
	cr := cronJobRenderer{}
	c = cellsByID(cr.Columns(), cr.Row(findFixture(t, wl, resource.CronJobs.ID(), "backup").Obj, testNow))
	check("cronjob last schedule", c["last-schedule"], "9h", "9h")
	if got := expand(c["last-schedule"], testNow.Add(2*time.Hour)); got != "11h" {
		t.Errorf("cronjob last schedule two hours later = %q", got)
	}

	jr := jobRenderer{}
	c = cellsByID(jr.Columns(), jr.Row(findFixture(t, wl, resource.Jobs.ID(), "running").Obj, testNow))
	check("running job duration", c["duration"], "10m", "20m")
	c = cellsByID(jr.Columns(), jr.Row(findFixture(t, wl, resource.Jobs.ID(), "migrate").Obj, testNow))
	if !c["duration"].Time.IsZero() || c["duration"].Text != "42s" {
		t.Errorf("completed job duration must be fixed: %+v", c["duration"])
	}
}

func TestCRDDateColumnIsTimeRelative(t *testing.T) {
	fx := loadFixtures(t, "crds.yaml")
	w := findFixture(t, fx, "widgets.example.com", "w1").Obj
	r := NewCRDRenderer([]PrinterColumn{
		{Name: "Created", Type: "date", JSONPath: ".metadata.creationTimestamp"},
		{Name: "Bad", Type: "date", JSONPath: ".status.phase"},
	})
	row := r.Row(w, testNow)
	if row.Cells[1].Time.IsZero() || expand(row.Cells[1], testNow) != row.Cells[1].Text {
		t.Fatalf("date cell: %+v", row.Cells[1])
	}
	if !row.Cells[2].Time.IsZero() {
		t.Errorf("invalid date must not be time-relative: %+v", row.Cells[2])
	}
}

func TestTimeCellZero(t *testing.T) {
	if c := timeCell(time.Time{}, testNow); !c.Time.IsZero() || c.Text != "<unknown>" {
		t.Fatalf("zero time cell: %+v", c)
	}
}
