// Command releases is a test plugin, built as a WebAssembly module: a view
// whose rows have actions and a detail tab, and a problem detector.
package main

import (
	"fmt"
	"os"
	"strconv"
	"sync/atomic"

	"github.com/theo-mrn/vigie/pkg/sdk"
)

const (
	deployments = "deployments.apps"
	touched     = "releases.example.com/touched"
)

func main() {
	p := sdk.New("releases", sdk.WithVersion("1.0.0"))
	var calls atomic.Int64
	rows := func(ctx sdk.Context, req sdk.ViewRequest) ([]sdk.Row, error) {
		n := calls.Add(1)
		ds, err := ctx.Host().K8sList(ctx, deployments, sdk.ListOptions{Namespace: req.Namespace})
		if err != nil {
			return nil, err
		}
		out := []sdk.Row{{ID: "orphan", Cells: map[string]sdk.Cell{"name": {Text: "orphan"}}}}
		for _, d := range ds {
			ref := d.Ref()
			out = append(out, sdk.Row{
				ID: "release-" + d.Name, Health: sdk.HealthOK, Ref: &ref,
				Cells: map[string]sdk.Cell{"name": {Text: d.Name}, "rev": {Text: strconv.FormatInt(n, 10)}},
			})
		}
		return out, nil
	}
	p.View("releases.list", rows)
	p.View("releases.plain", rows)
	p.RowTab("releases.info", func(_ sdk.Context, r sdk.ViewRow) (sdk.Details, error) {
		return sdk.Details{Sections: []sdk.Section{{Title: r.View, Fields: []sdk.Field{
			{Key: "Row", Value: r.Row.ID},
			{Key: "Object", Value: r.Object.Name},
			{Key: "Content", Value: r.Object.Field("metadata.name")},
			// As read in a manifest: the plugin cannot tell that a node has
			// no namespace.
			{Key: "Node", Value: "n1", Link: &sdk.Ref{Kind: "nodes", Namespace: "payments", Name: "n1"}},
		}}}}, nil
	})
	patch := func(ctx sdk.Context, name, ns string) error {
		_, err := ctx.Host().K8sPatch(ctx, deployments, ns, name,
			sdk.MergePatch(map[string]any{"metadata": map[string]any{"annotations": map[string]any{touched: "yes"}}}),
			sdk.WriteOptions{Reason: "touch"})
		return err
	}
	p.Action("releases.touch", sdk.ActionFuncs{
		Run: func(ctx sdk.Context, t sdk.Target) (sdk.Result, error) {
			for _, o := range t.Objects {
				if err := patch(ctx, o.Name, o.Namespace); err != nil {
					return sdk.Result{}, err
				}
			}
			return sdk.Result{Message: fmt.Sprintf("touched %d of %d rows of %s", len(t.Objects), len(t.Rows), t.View)}, nil
		},
	})
	// Writes an object that is not behind the row, but shows it first.
	p.Action("releases.announced", sdk.ActionFuncs{
		Preview: func(ctx sdk.Context, _ sdk.Target) (sdk.Preview, error) {
			_, err := ctx.Host().K8sPatch(ctx, "deployments.apps", "payments", "other",
				sdk.MergePatch(announced), sdk.WriteOptions{DryRun: true})
			return sdk.Preview{Summary: "announce"}, err
		},
		Run: func(ctx sdk.Context, _ sdk.Target) (sdk.Result, error) {
			_, err := ctx.Host().K8sPatch(ctx, "deployments.apps", "payments", "other",
				sdk.MergePatch(announced), sdk.WriteOptions{Reason: "announced"})
			return sdk.Result{Message: "announced"}, err
		},
	})
	p.Action("releases.stray", sdk.ActionFuncs{
		Run: func(ctx sdk.Context, _ sdk.Target) (sdk.Result, error) {
			return sdk.Result{}, patch(ctx, "other", "payments")
		},
	})
	p.Command("releases.usage", func(ctx sdk.Context, _ sdk.Invocation) (sdk.Result, error) {
		ms, err := ctx.Host().K8sList(ctx, "pods.metrics.k8s.io", sdk.ListOptions{Namespace: "payments"})
		if err != nil {
			return sdk.Result{}, err
		}
		out := ""
		for _, m := range ms {
			out += m.Name + "=" + m.Field("containers[0].usage.cpu") + ";"
		}
		return sdk.Result{Message: out}, nil
	})
	p.ProblemDetector("releases.failed", func(_ sdk.Context, req sdk.ProblemsRequest) ([]sdk.Problem, error) {
		problem := func(kind, ns, name string) sdk.Problem {
			return sdk.Problem{
				Target: sdk.Ref{Kind: kind, Namespace: ns, Name: name}, Severity: sdk.ProblemCritical,
				Status: "Release failed", Message: "asked for " + strconv.Quote(req.Namespace),
			}
		}
		return []sdk.Problem{
			problem(deployments, "payments", "api"),
			problem(deployments, "elsewhere", "api"),
			problem("unknowns.example.com", "payments", "x"),
			problem(deployments, "", "no-namespace"),
		}, nil
	})
	if err := p.Serve(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

var announced = map[string]any{"metadata": map[string]any{"labels": map[string]any{"announced": "yes"}}}
