package sdk_test

import (
	"fmt"
	"os"

	"github.com/theo-mrn/vigie/pkg/sdk"
)

// A column plugin: the SYNC column of Argo CD applications.
func ExampleNew() {
	p := sdk.New("argo-helper")
	p.Column("argo.sync", func(ctx sdk.Context, objs []sdk.Object) (map[string]sdk.Cell, error) {
		out := map[string]sdk.Cell{}
		for _, o := range objs {
			status := o.Field("status.sync.status")
			health := sdk.HealthWarn
			if status == "Synced" {
				health = sdk.HealthOK
			}
			out[o.UID] = sdk.Cell{Text: status, Health: health}
		}
		return out, nil
	})
	if os.Getenv("VIGIE_PLUGIN") != "" { // started by Vigie
		if err := p.Serve(); err != nil {
			os.Exit(1)
		}
	}
	// Output:
}

// An action whose write goes through Vigie: the preview uses a dry run to
// show Vigie's own diff, and the write in Run is covered by the user's
// confirmation of the action.
func ExamplePlugin_Action() {
	p := sdk.New("ops")
	patch := sdk.MergePatch(map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{"example.com/acked": "true"}},
	})
	p.Action("ops.ack", sdk.ActionFuncs{
		Preview: func(ctx sdk.Context, t sdk.Target) (sdk.Preview, error) {
			o := t.Objects[0]
			res, err := ctx.Host().K8sPatch(ctx, t.Kind, o.Namespace, o.Name, patch, sdk.WriteOptions{DryRun: true})
			if err != nil {
				return sdk.Preview{}, err
			}
			return sdk.Preview{Summary: "Acknowledge " + o.Name, Diff: res.Diff}, nil
		},
		Run: func(ctx sdk.Context, t sdk.Target) (sdk.Result, error) {
			o := t.Objects[0]
			if _, err := ctx.Host().K8sPatch(ctx, t.Kind, o.Namespace, o.Name, patch,
				sdk.WriteOptions{Reason: "Acknowledge " + o.Name}); err != nil {
				return sdk.Result{}, err
			}
			return sdk.Result{Message: o.Name + " acknowledged"}, nil
		},
	})
	// Output:
}

// A security rule: pods must carry a "team" label.
func ExamplePlugin_Rule() {
	p := sdk.New("policy")
	p.Rule("policy.team-label", func(ctx sdk.Context, objs []sdk.Object) ([]sdk.Finding, error) {
		var out []sdk.Finding
		for _, o := range objs {
			if o.Labels()["team"] == "" {
				out = append(out, sdk.Finding{
					Severity: sdk.SeverityMedium,
					Target:   o.Ref(),
					Title:    "Pod has no team label",
					Fix:      "metadata:\n  labels:\n    team: <your-team>",
				})
			}
		}
		return out, nil
	})
	// Output:
}

func ExampleObject_Field() {
	o, _ := sdk.NewObject("pods", []byte(`{
		"metadata": {"name": "web", "labels": {"app.kubernetes.io/name": "web"}},
		"spec": {"containers": [{"image": "nginx:1.27"}]},
		"status": {"containerStatuses": [{"restartCount": 3}]}
	}`))
	fmt.Println(o.Field("spec.containers[0].image"))
	fmt.Println(o.Field("metadata.labels['app.kubernetes.io/name']"))
	fmt.Println(o.Field("status.containerStatuses[0].restartCount"))
	fmt.Printf("%q\n", o.Field("status.missing"))
	// Output:
	// nginx:1.27
	// web
	// 3
	// ""
}
