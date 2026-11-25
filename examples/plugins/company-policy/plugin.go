package main

import (
	"fmt"
	"strings"

	"github.com/theo-mrn/vigie/pkg/sdk"
)

// Registry is the only registry images may come from.
const Registry = "registry.internal"

const teamLabel = "team"

func newPlugin() *sdk.Plugin {
	p := sdk.New("company-policy", sdk.WithVersion("0.1.0"))
	p.Rule("policy.team-label", teamLabelRule)
	p.Rule("policy.internal-registry", registryRule)
	return p
}

// teamLabelRule flags workloads without a non-empty "team" label. Pods
// owned by a controller are skipped: the finding belongs on the controller,
// which is checked too, and reporting every replica would only add noise.
func teamLabelRule(ctx sdk.Context, objs []sdk.Object) ([]sdk.Finding, error) {
	var out []sdk.Finding
	for _, o := range objs {
		if o.Kind == "pods" && o.Has("metadata.ownerReferences[0]") {
			continue
		}
		if strings.TrimSpace(o.Labels()[teamLabel]) != "" {
			continue
		}
		out = append(out, sdk.Finding{
			Severity: sdk.SeverityMedium,
			Target:   o.Ref(),
			Title:    fmt.Sprintf("%s has no %q label", o.Name, teamLabel),
			Detail:   "Every workload must name its owning team so incidents can be routed.",
			Fix:      "metadata:\n  labels:\n    team: <your-team>",
		})
	}
	return out, nil
}

// registryRule flags every container (init and ephemeral included) whose
// image does not come from Registry.
func registryRule(ctx sdk.Context, objs []sdk.Object) ([]sdk.Finding, error) {
	var out []sdk.Finding
	for _, o := range objs {
		spec := "spec"
		if o.Kind == "deployments.apps" {
			spec = "spec.template.spec"
		}
		for _, list := range []string{"initContainers", "containers", "ephemeralContainers"} {
			for i := 0; ; i++ {
				c := fmt.Sprintf("%s.%s[%d]", spec, list, i)
				if !o.Has(c) {
					break
				}
				image := o.Field(c + ".image")
				if fromRegistry(image) {
					continue
				}
				name := o.Field(c + ".name")
				out = append(out, sdk.Finding{
					Severity: sdk.SeverityHigh,
					Target:   o.Ref(),
					Title:    fmt.Sprintf("container %s uses image %s from outside %s", name, displayImage(image), Registry),
					Detail:   "Only images mirrored and scanned in " + Registry + " may run in the cluster.",
					Fix:      fmt.Sprintf("image: %s/%s", Registry, repository(image)),
				})
			}
		}
	}
	return out, nil
}

// fromRegistry reports whether image is hosted on Registry. The registry is
// the part before the first "/", and only when it looks like a host (as
// Docker resolves it): "registry.internal.evil.io/x" and
// "evil.io/registry.internal/x" do not match.
func fromRegistry(image string) bool {
	host, _, found := strings.Cut(image, "/")
	if !found {
		return false
	}
	return host == Registry || strings.HasPrefix(host, Registry+":")
}

// repository is the image without its registry host, for the suggested fix.
func repository(image string) string {
	if host, rest, found := strings.Cut(image, "/"); found && (strings.ContainsAny(host, ".:") || host == "localhost") {
		return rest
	}
	return image
}

func displayImage(image string) string {
	if image == "" {
		return "(none)"
	}
	return image
}
