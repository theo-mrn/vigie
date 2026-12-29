package sdktest_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/theo-mrn/vigie/pkg/sdk"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
	"github.com/theo-mrn/vigie/pkg/sdk/sdktest"
)

func TestRowsAndProblems(t *testing.T) {
	m, err := manifest.Parse([]byte(`apiVersion: vigie.dev/v1
name: releases
version: 1.0.0
protocol: 1
runtime: {type: wasm, entrypoint: x.wasm}
permissions: [k8s:read:deployments.apps]
contributes:
  actions: [{id: r.undo, title: Undo, views: [r.list], multi: true}]
  detailTabs: [{id: r.info, title: Info, views: [r.list]}]
  problemDetectors: [{id: r.failed, title: Failed}]
  views:
    - {id: r.list, title: Releases, columns: [{id: name, title: NAME}]}
    - {id: r.other, title: Other, columns: [{id: name, title: NAME}]}
`))
	if err != nil {
		t.Fatal(err)
	}
	p := sdk.New("releases")
	noRows := func(sdk.Context, sdk.ViewRequest) ([]sdk.Row, error) { return nil, nil }
	p.View("r.list", noRows)
	p.View("r.other", noRows)
	p.RowTab("r.info", func(_ sdk.Context, r sdk.ViewRow) (sdk.Details, error) {
		return sdk.Details{Sections: []sdk.Section{{Title: r.View, Fields: []sdk.Field{{Key: r.Row.ID, Value: r.Object.Field("metadata.labels.team")}}}}}, nil
	})
	p.Action("r.undo", sdk.ActionFuncs{Run: func(_ sdk.Context, tg sdk.Target) (sdk.Result, error) {
		return sdk.Result{Message: fmt.Sprintf("%s: %d rows, %d objects", tg.View, len(tg.Rows), len(tg.Objects))}, nil
	}})
	p.ProblemDetector("r.failed", func(sdk.Context, sdk.ProblemsRequest) ([]sdk.Problem, error) {
		return []sdk.Problem{{Target: sdk.Ref{Kind: "deployments.apps", Namespace: "shop", Name: "api"},
			Severity: sdk.ProblemCritical, Status: "Release failed"}}, nil
	})
	h := sdktest.New(t, p, sdktest.Options{Manifest: m})
	api := h.AddObjectJSON("deployments.apps", `{"metadata":{"name":"api","namespace":"shop","uid":"u1","labels":{"team":"shop"}}}`)
	ref := api.Ref()
	rows := []sdk.Row{{ID: "api", Ref: &ref}, {ID: "orphan"}}

	d, err := h.RenderRowDetails("r.info", "r.list", rows[0])
	if err != nil || d.Sections[0].Title != "r.list" || d.Sections[0].Fields[0].Key != "api" || d.Sections[0].Fields[0].Value != "shop" {
		t.Errorf("row tab: %+v, %v", d, err)
	}
	if _, err := h.RenderRowDetails("r.info", "r.other", rows[0]); err == nil {
		t.Error("the tab is not declared for this view")
	}
	res, err := h.RunRowAction("r.undo", "r.list", rows, nil)
	if err != nil || res.Message != "r.list: 2 rows, 1 objects" {
		t.Errorf("row action: %+v, %v", res, err)
	}
	if _, err := h.RunRowAction("r.undo", "r.other", rows, nil); err == nil {
		t.Error("the action is not declared for this view")
	}
	ps, err := h.DetectProblems("r.failed", "shop")
	if err != nil || len(ps) != 1 || ps[0].Status != "Release failed" {
		t.Errorf("problems: %+v, %v", ps, err)
	}
	if _, err := h.DetectProblems("r.failed", "payments"); err == nil || !strings.Contains(err.Error(), "outside namespace") {
		t.Errorf("a problem outside the namespace: %v", err)
	}
}
