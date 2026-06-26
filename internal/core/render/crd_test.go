package render

import (
	"strings"
	"sync"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func certificateRenderer(t *testing.T) (Renderer, []fixture) {
	t.Helper()
	fx := loadFixtures(t, "crds.yaml")
	crd := findFixture(t, fx, "customresourcedefinitions.apiextensions.k8s.io", "certificates.cert-manager.io")
	u, ok := crd.Obj.(*unstructured.Unstructured)
	if !ok {
		t.Fatalf("CRD fixture is %T", crd.Obj)
	}
	cols := PrinterColumnsFromCRD(u.Object, "")
	if len(cols) != 5 {
		t.Fatalf("printer columns = %+v", cols)
	}
	return NewCRDRenderer(cols), fx
}

func TestCRDRendererColumns(t *testing.T) {
	r, _ := certificateRenderer(t)
	cols := r.Columns()
	var titles []string
	for _, c := range cols {
		titles = append(titles, c.Title)
	}
	if got := strings.Join(titles, ","); got != "NAME,READY,SECRET,ISSUER,STATUS,AGE" {
		t.Fatalf("titles = %s", got)
	}
	if cols[0].ID != "name" || cols[5].ID != "age" || cols[5].Type != ColumnAge {
		t.Errorf("NAME/AGE columns: %+v %+v", cols[0], cols[5])
	}
	if !cols[3].Wide || !cols[4].Wide || cols[1].Wide {
		t.Errorf("priority > 0 must be wide: %+v", cols)
	}
	// Columns() returns a copy.
	cols[0].Title = "X"
	if r.Columns()[0].Title != "NAME" {
		t.Error("Columns must not expose internal state")
	}
}

func TestCRDRendererRows(t *testing.T) {
	r, fx := certificateRenderer(t)
	cols := r.Columns()
	ok := r.Row(findFixture(t, fx, "certificates.cert-manager.io", "api-tls").Obj, testNow)
	c := cellsByID(cols, ok)
	want := map[string]string{"name": "api-tls", "ready": "True", "secret": "api-tls", "issuer": "letsencrypt",
		"status": "Certificate is up to date and has not expired", "age": "3d"}
	for id, w := range want {
		if c[id].Text != w {
			t.Errorf("%s = %q, want %q", id, c[id].Text, w)
		}
	}
	if ok.Health != HealthOK || c["ready"].Health != HealthOK {
		t.Errorf("health = %v / %v", ok.Health, c["ready"].Health)
	}
	bad := r.Row(findFixture(t, fx, "certificates.cert-manager.io", "broken-tls").Obj, testNow)
	if bad.Health != HealthBad || bad.Cells[1].Text != "False" || bad.Cells[1].Health != HealthBad || bad.Cells[5].Text != "60m" {
		t.Errorf("broken row: %+v", bad)
	}
}

func TestCRDRendererTypes(t *testing.T) {
	fx := loadFixtures(t, "crds.yaml")
	w := findFixture(t, fx, "widgets.example.com", "w1").Obj
	r := NewCRDRenderer([]PrinterColumn{
		{Name: "Replicas", Type: "integer", JSONPath: ".spec.replicas"},
		{Name: "Ratio", Type: "number", JSONPath: ".spec.ratio"},
		{Name: "Enabled", Type: "boolean", JSONPath: ".spec.enabled"},
		{Name: "Tags", Type: "string", JSONPath: ".spec.tags"},
		{Name: "Expires", Type: "date", JSONPath: ".spec.expires"},
		{Name: "Phase", Type: "string", JSONPath: ".status.phase"},
		{Name: "Missing", Type: "string", JSONPath: ".status.nothing.here"},
		{Name: "Wrong type", Type: "integer", JSONPath: ".status.phase"},
		{Name: "Broken", Type: "string", JSONPath: ".spec[?(@"},
		{Name: "Phase", Type: "string", JSONPath: ".status.phase", Priority: 2},
	})
	cols := r.Columns()
	if len(cols) != 12 || cols[11].ID != "age" || cols[11].Type != ColumnAge {
		t.Fatalf("columns: %+v", cols)
	}
	if cols[1].Align != AlignRight || cols[2].Align != AlignRight {
		t.Errorf("numeric columns must be right-aligned")
	}
	if cols[10].ID != "phase-2" || !cols[10].Wide {
		t.Errorf("duplicate column IDs must be made unique: %+v", cols[10])
	}
	row := r.Row(w, testNow)
	want := []string{"w1", "3", "0.75", "true", `["a","b"]`, "-23h", "Running", "", "", "", "Running", "24h"}
	if len(row.Cells) != len(want) {
		t.Fatalf("cells: %+v", row.Cells)
	}
	for i, wnt := range want {
		if i == 5 {
			continue // future date: checked below
		}
		if row.Cells[i].Text != wnt {
			t.Errorf("cell %d (%s) = %q, want %q", i, cols[i].Title, row.Cells[i].Text, wnt)
		}
	}
	if row.Cells[5].Text != "<invalid>" {
		t.Errorf("future date = %q, want <invalid> like kubectl", row.Cells[5].Text)
	}
	if row.Cells[6].Health != HealthOK || row.Health != HealthOK {
		t.Errorf("phase health: %v / %v", row.Cells[6].Health, row.Health)
	}
	d := r.Details(w)
	var colSec *Section
	for i := range d.Sections {
		if d.Sections[i].Title == "Columns" {
			colSec = &d.Sections[i]
		}
	}
	if colSec == nil {
		t.Fatalf("no Columns section: %+v", d.Sections)
	}
	if colSec.Fields[4].Key != "Expires" || colSec.Fields[4].Value != "2026-12-07T12:00:00Z" {
		t.Errorf("date in details must be absolute: %+v", colSec.Fields)
	}
}

func TestCRDRendererNoColumns(t *testing.T) {
	r := NewCRDRenderer(nil)
	cols := r.Columns()
	if len(cols) != 2 || cols[0].Title != "NAME" || cols[1].Title != "AGE" {
		t.Fatalf("columns: %+v", cols)
	}
	fx := loadFixtures(t, "crds.yaml")
	row := r.Row(findFixture(t, fx, "widgets.example.com", "w1").Obj, testNow)
	if row.Cells[0].Text != "w1" || row.Cells[1].Text != "24h" {
		t.Errorf("row: %+v", row.Cells)
	}
}

func TestCRDRendererConcurrent(t *testing.T) {
	r, fx := certificateRenderer(t)
	obj := findFixture(t, fx, "certificates.cert-manager.io", "api-tls").Obj
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 200 {
				if row := r.Row(obj, testNow); row.Cells[1].Text != "True" {
					t.Errorf("concurrent row: %+v", row.Cells)
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestUnstructuredHealth(t *testing.T) {
	cases := []struct {
		name string
		obj  map[string]any
		want Health
	}{
		{"ready true", map[string]any{"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}}, HealthOK},
		{"ready false", map[string]any{"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "False"}}}}, HealthBad},
		{"ready unknown", map[string]any{"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "Unknown"}}}}, HealthWarn},
		{"available", map[string]any{"status": map[string]any{"conditions": []any{map[string]any{"type": "Available", "status": "True"}}}}, HealthOK},
		{"ready wins over available", map[string]any{"status": map[string]any{"conditions": []any{
			map[string]any{"type": "Available", "status": "True"}, map[string]any{"type": "Ready", "status": "False"},
		}}}, HealthBad},
		{"argo health", map[string]any{"status": map[string]any{"health": map[string]any{"status": "Degraded"}}}, HealthBad},
		{"phase pending", map[string]any{"status": map[string]any{"phase": "Pending"}}, HealthWarn},
		{"phase succeeded", map[string]any{"status": map[string]any{"phase": "Succeeded"}}, HealthDone},
		{"phase failed", map[string]any{"status": map[string]any{"phase": "Failed"}}, HealthBad},
		{"deleting", map[string]any{"metadata": map[string]any{"deletionTimestamp": "2026-12-06T11:00:00Z"}, "status": map[string]any{"phase": "Running"}}, HealthWarn},
		{"nothing", map[string]any{"spec": map[string]any{}}, HealthUnknown},
	}
	for _, tc := range cases {
		if got := unstructuredHealth(tc.obj); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestPrinterColumnsFromCRD(t *testing.T) {
	crd := map[string]any{"spec": map[string]any{"versions": []any{
		map[string]any{"name": "v1alpha1", "served": true, "storage": false, "additionalPrinterColumns": []any{
			map[string]any{"name": "Old", "type": "string", "jsonPath": ".old"},
		}},
		map[string]any{"name": "v1", "served": true, "storage": true, "additionalPrinterColumns": []any{
			map[string]any{"name": "Phase", "type": "string", "jsonPath": ".status.phase", "priority": int64(1)},
			map[string]any{"name": "", "type": "string", "jsonPath": ".skipped"},
		}},
	}}}
	got := PrinterColumnsFromCRD(crd, "")
	if len(got) != 1 || got[0].Name != "Phase" || got[0].Priority != 1 {
		t.Errorf("storage version: %+v", got)
	}
	if got := PrinterColumnsFromCRD(crd, "v1alpha1"); len(got) != 1 || got[0].Name != "Old" {
		t.Errorf("explicit version: %+v", got)
	}
	if got := PrinterColumnsFromCRD(crd, "v2"); got != nil {
		t.Errorf("unknown version: %+v", got)
	}
}
