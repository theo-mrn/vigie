package main

import (
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/theo-mrn/vigie/pkg/sdk"
	"github.com/theo-mrn/vigie/pkg/sdk/sdktest"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

const kind = "applications.argoproj.io"

func TestManifest(t *testing.T) {
	m := sdktest.LoadManifest(t, "vigie-plugin.yaml")
	if ws := m.Warnings(); len(ws) > 0 {
		t.Fatalf("manifest warnings: %v", ws)
	}
}

func TestSyncColumn(t *testing.T) {
	h := sdktest.New(t, newPlugin(), sdktest.Options{Manifest: sdktest.LoadManifest(t, "vigie-plugin.yaml")})
	apps := []sdk.Object{
		sdktest.MustObject(t, kind, `{"metadata":{"name":"payments","namespace":"argocd","uid":"a1"},
			"status":{"sync":{"status":"Synced"},"health":{"status":"Healthy"},
			"operationState":{"finishedAt":"2026-12-06T10:00:00Z"}}}`),
		sdktest.MustObject(t, kind, `{"metadata":{"name":"cart","namespace":"argocd","uid":"a2"},
			"status":{"sync":{"status":"OutOfSync"},"health":{"status":"Progressing"}}}`),
		sdktest.MustObject(t, kind, `{"metadata":{"name":"legacy","namespace":"argocd","uid":"a3"},
			"status":{"sync":{"status":"Synced"},"health":{"status":"Degraded"}}}`),
		sdktest.MustObject(t, kind, `{"metadata":{"name":"new","namespace":"argocd","uid":"a4"}}`),
	}
	cells, err := h.ComputeColumn("argo.sync", kind, apps...)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]sdk.Cell{
		"a1": {Text: "Synced", Health: sdk.HealthOK, Time: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC), Template: "Synced ({age})"},
		"a2": {Text: "OutOfSync/Progressing", Health: sdk.HealthWarn, Attrs: []sdk.Attr{sdk.Emphasis}},
		"a3": {Text: "Synced/Degraded", Health: sdk.HealthBad},
		"a4": {Text: "Unknown"},
	}
	for uid, w := range want {
		got := cells[uid]
		if got.Text != w.Text || got.Health != w.Health || got.Template != w.Template || !got.Time.Equal(w.Time) || len(got.Attrs) != len(w.Attrs) {
			t.Errorf("%s: got %+v, want %+v", uid, got, w)
		}
	}
}

func TestWithoutReadPermissionCellsAreEmpty(t *testing.T) {
	// Without k8s:read the host sends references only: the column degrades
	// to "Unknown" instead of failing.
	h := sdktest.New(t, newPlugin(), sdktest.Options{Permissions: []string{}})
	app := sdktest.MustObject(t, kind, `{"metadata":{"name":"p","uid":"a1"},"status":{"sync":{"status":"Synced"}}}`)
	cells, err := h.ComputeColumn("argo.sync", kind, app)
	if err != nil || cells["a1"].Text != "Unknown" {
		t.Fatalf("got %+v %v", cells, err)
	}
}
