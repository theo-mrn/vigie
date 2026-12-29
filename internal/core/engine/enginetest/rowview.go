package enginetest

import (
	"fmt"

	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Contributions added by SeedRowView.
const (
	ViewReleases      = "argo.releases"
	TabReleaseInfo    = "argo.release-info"
	ActionReleaseUndo = "argo.release-undo"
)

// SeedRowView adds to the argo-helper plugin a view whose rows have a
// detail tab and an action of their own. Rows "api" and "web" stand for
// deployments of payments; "orphan" has no object behind it.
func (f *Fake) SeedRowView() {
	f.mu.Lock()
	defer f.mu.Unlock()
	src := contrib.Plugin(PluginArgo)
	f.plug.views = append(f.plug.views, engine.ViewInfo{ID: ViewReleases, Title: "Argo: releases", Source: src})
	f.plug.tabs = append(f.plug.tabs, engine.TabInfo{ID: TabReleaseInfo, Title: "Release",
		Kinds: []string{resource.ViewRowKind(ViewReleases).ID()}, Source: src})
	f.plug.rowActions = map[string][]action.Descriptor{resource.ViewRowKind(ViewReleases).ID(): {
		{ID: ActionReleaseUndo, Title: "Argo: undo release", Key: "U", Writes: true, Multi: true, Source: src},
	}}
}

func releaseRows(sid uint64) engine.Snapshot {
	snap := engine.Snapshot{SessionID: sid, Kind: resource.ViewRowKind(ViewReleases), Synced: true,
		Columns: []render.Column{{ID: "name", Title: "RELEASE", MinWidth: 10, Flex: 1}, {ID: "rev", Title: "REV", MinWidth: 4}},
		Refs:    map[types.UID]resource.Ref{}}
	for i, name := range []string{"api", "web", "orphan"} {
		uid := uidFor("release", name)
		snap.Rows = append(snap.Rows, render.Row{UID: uid, Name: name, Health: render.HealthOK,
			Cells: []render.Cell{{Text: name, Attr: render.AttrEmphasis}, {Text: fmt.Sprint(i + 1)}}})
		if name != "orphan" {
			snap.Refs[uid] = resource.Ref{Kind: resource.Deployments.ID(), Namespace: "payments", Name: name}
		}
	}
	return snap
}

func releaseTab(ref resource.Ref) engine.TabContent {
	return engine.TabContent{Details: render.Details{Sections: []render.Section{{Title: "Release", Fields: []render.Field{
		{Key: "Name", Value: "release of " + ref.Name},
		{Key: "Chart", Value: "generic 2.1.0"},
	}}}}}
}
