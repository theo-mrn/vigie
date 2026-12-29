package table

import (
	"strings"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/render"
)

// The columns of a plugin stay on screen in a list of custom resources,
// before the ones the resource declares and the end of a long status.
func TestCustomResourcePluginColumnsFirst(t *testing.T) {
	plugin := contrib.Source("plugin:cnpg")
	cols := []render.Column{
		{ID: "name", Title: "NAME", MinWidth: 16, Flex: 2},
		{ID: "instances", Title: "INSTANCES", MinWidth: 9, Flex: 1},
		{ID: "status", Title: "STATUS", MinWidth: 6, Flex: 1},
		{ID: "primary", Title: "PRIMARY", MinWidth: 7, Flex: 1},
		{ID: "wal", Title: "WAL ARCHIVE", MinWidth: 11, Source: plugin},
		{ID: "backup", Title: "LAST BACKUP", MinWidth: 11, Source: plugin},
	}
	row := render.Row{UID: "a", Name: "orders-db"}
	for _, s := range []string{"orders-db", "2", "Waiting for the instances to become active", "orders-db-2", "failing 20d", "never"} {
		row.Cells = append(row.Cells, render.Text(s))
	}
	m := newTable(t, 76, 10)
	m.SetData(cols, []render.Row{row})
	if out := strings.Join(plain(m.View()), "\n"); strings.Contains(out, "LAST BACKUP") {
		t.Fatalf("only custom resources give way:\n%s", out)
	}
	m.SetCustom(true)
	out := strings.Join(plain(m.View()), "\n")
	for _, want := range []string{"orders-db", "Waiting for", "failing 20d", "LAST BACKUP", "never"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q hidden:\n%s", want, out)
		}
	}
	// With every namespace listed, the namespace stays too.
	m = newTable(t, 80, 10)
	m.SetAllNamespaces(true)
	m.SetCustom(true)
	row.Namespace = "orders-prod"
	row.Cells[5] = render.Text("never, failing for 20d") // cut rather than hidden
	m.SetData(cols, []render.Row{row})
	out = strings.Join(plain(m.View()), "\n")
	for _, want := range []string{"orders-prod", "orders-db", "failing 20d", "never"} {
		if !strings.Contains(out, want) {
			t.Errorf("all namespaces: %q hidden:\n%s", want, out)
		}
	}
}

// A time-relative cell is measured as it is displayed, not by its raw text.
func TestTemplateCellWidth(t *testing.T) {
	cols := []render.Column{
		{ID: "name", Title: "NAME", MinWidth: 16, Flex: 2},
		{ID: "sync", Title: "SYNC", MinWidth: 4, Source: contrib.Source("plugin:x")},
		{ID: "backup", Title: "BACKUP", MinWidth: 4, Source: contrib.Source("plugin:x")},
	}
	at := now.Add(-12 * time.Minute)
	row := render.Row{UID: "a", Name: "db", Cells: []render.Cell{
		render.Text("db"),
		{Text: "Synced", Time: at, Template: "Synced · {age}"},
		{Text: at.Format(time.RFC3339), Time: at, Template: "{age} ago"},
	}}
	m := newTable(t, 60, 5)
	m.SetData(cols, []render.Row{row})
	if out := strings.Join(plain(m.View()), "\n"); !strings.Contains(out, "Synced · 12m") {
		t.Errorf("cell cut:\n%s", out)
	}
	if w := widthOf(&m, "backup"); w > 9 {
		t.Errorf("backup is %d wide for %q", w, "12m ago")
	}
}
