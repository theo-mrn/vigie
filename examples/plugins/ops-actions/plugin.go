package main

import (
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/theo-mrn/vigie/pkg/sdk"
)

// defaultGrafana is the dashboard base URL. It must stay under the
// manifest's network permission, or Vigie refuses to open it.
const defaultGrafana = "https://grafana.example.com/d/k8s-workload"

// Annotations written by "Acknowledge".
const (
	annotationBy   = "ops.example.com/acknowledged-by"
	annotationNote = "ops.example.com/acknowledged-note"
)

func newPlugin(grafana string) *sdk.Plugin {
	p := sdk.New("ops-actions", sdk.WithVersion("0.1.0"))
	p.Action("grafana.open", sdk.ActionFuncs{
		Preview: func(ctx sdk.Context, t sdk.Target) (sdk.Preview, error) {
			return sdk.Preview{Summary: "Open " + dashboardURL(grafana, ctx.KubeContext(), t.Objects[0])}, nil
		},
		Run: func(ctx sdk.Context, t sdk.Target) (sdk.Result, error) {
			if err := ctx.Host().OpenURL(ctx, dashboardURL(grafana, ctx.KubeContext(), t.Objects[0])); err != nil {
				return sdk.Result{}, err
			}
			return sdk.Result{Message: "Opened Grafana for " + t.Objects[0].Name}, nil
		},
	})
	p.Action("ops.ack", sdk.ActionFuncs{Preview: previewAck, Run: runAck})
	return p
}

// dashboardURL points at the workload dashboard. Query values are escaped:
// object names never reach the URL unescaped.
func dashboardURL(base, kubeContext string, o sdk.Object) string {
	workload := o.Name
	if o.Kind == "pods" {
		// Use the owner (ReplicaSet → Deployment) when known.
		if owner := o.Field("metadata.ownerReferences[0].name"); owner != "" {
			workload = owner
		}
	}
	q := url.Values{}
	q.Set("var-cluster", kubeContext)
	q.Set("var-namespace", o.Namespace)
	q.Set("var-workload", workload)
	return base + "?" + q.Encode()
}

func ackPatch(by, note string) sdk.Patch {
	ann := map[string]any{annotationBy: by}
	if note != "" {
		ann[annotationNote] = note
	} else {
		ann[annotationNote] = nil // merge patch: remove a stale note
	}
	return sdk.MergePatch(map[string]any{"metadata": map[string]any{"annotations": ann}})
}

func operator() string {
	if u := os.Getenv("USER"); u != "" {
		return u
	}
	return "unknown"
}

// previewAck asks Vigie for a dry run so the confirmation shows Vigie's own
// diff of the first target, not a description the plugin made up.
func previewAck(ctx sdk.Context, t sdk.Target) (sdk.Preview, error) {
	o := t.Objects[0]
	res, err := ctx.Host().K8sPatch(ctx, t.Kind, o.Namespace, o.Name, ackPatch(operator(), t.Params["note"]),
		sdk.WriteOptions{DryRun: true})
	if err != nil {
		return sdk.Preview{}, err
	}
	summary := fmt.Sprintf("Annotate %s as acknowledged by %s", o.Name, operator())
	if len(t.Objects) > 1 {
		summary = fmt.Sprintf("Annotate %d Deployments as acknowledged by %s (diff of the first one)", len(t.Objects), operator())
	}
	return sdk.Preview{Summary: summary, Diff: res.Diff}, nil
}

// runAck writes the annotation on each confirmed target. These writes are
// covered by the user's confirmation of the action; Vigie still audits each.
func runAck(ctx sdk.Context, t sdk.Target) (sdk.Result, error) {
	var done []string
	for _, o := range t.Objects {
		_, err := ctx.Host().K8sPatch(ctx, t.Kind, o.Namespace, o.Name, ackPatch(operator(), t.Params["note"]),
			sdk.WriteOptions{Reason: "Acknowledge " + o.Namespace + "/" + o.Name})
		if err != nil {
			return sdk.Result{}, fmt.Errorf("acknowledge %s: %w", o.Name, err)
		}
		done = append(done, o.Name)
	}
	msg := "Acknowledged " + strings.Join(done, ", ")
	if err := ctx.Host().Notify(ctx, sdk.LevelSuccess, msg); err != nil {
		ctx.Logger().Warn("notify failed", "err", err)
	}
	return sdk.Result{Message: msg}, nil
}
