package problems

import (
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// ArgoApplications is the kind ID of Argo CD applications, which report
// health and sync status instead of conditions.
const ArgoApplications = "applications.argoproj.io"

// CustomKinds are the custom resources whose health is checked when the
// cluster serves them: the controllers most clusters run, all of which
// report a Ready condition (or, for Argo CD, a health status).
var CustomKinds = []string{
	ArgoApplications,
	"certificates.cert-manager.io",
	"issuers.cert-manager.io",
	"clusterissuers.cert-manager.io",
	"clusters.postgresql.cnpg.io",
	"helmreleases.helm.toolkit.fluxcd.io",
	"kustomizations.kustomize.toolkit.fluxcd.io",
	"externalsecrets.external-secrets.io",
	"secretstores.external-secrets.io",
	"clustersecretstores.external-secrets.io",
}

func (d *detector) custom() {
	for _, c := range d.in.Custom {
		for _, u := range c.Items {
			var p Problem
			var ok bool
			if c.Kind.ID() == ArgoApplications {
				p, ok = d.argoApp(u)
			} else {
				p, ok = d.readyCondition(u)
			}
			if !ok {
				continue
			}
			p.Ref = ref(c.Kind, u.GetNamespace(), u.GetName(), u.GetUID())
			d.report(p)
		}
	}
}

// argoApp reads status.health, status.sync and the last operation.
func (d *detector) argoApp(u *unstructured.Unstructured) (Problem, bool) {
	health := str(u.Object, "status", "health", "status")
	healthMsg := str(u.Object, "status", "health", "message")
	if phase := str(u.Object, "status", "operationState", "phase"); phase == "Failed" || phase == "Error" {
		return Problem{
			Severity: Critical, Status: "Sync" + phase,
			Message: oneLine(str(u.Object, "status", "operationState", "message")),
			Since:   timeAt(u.Object, "status", "operationState", "finishedAt"),
		}, true
	}
	if msg := argoConditionError(u); msg != "" {
		return Problem{Severity: Critical, Status: "ComparisonError", Message: msg}, true
	}
	switch health {
	case "Degraded":
		return Problem{Severity: Critical, Status: "Degraded", Message: oneLine(healthMsg)}, true
	case "Missing":
		return Problem{Severity: Warning, Status: "Missing", Message: firstNonEmpty(oneLine(healthMsg), "resources are not created yet")}, true
	case "Unknown":
		return Problem{Severity: Warning, Status: "Health unknown", Message: oneLine(healthMsg)}, true
	}
	if str(u.Object, "status", "sync", "status") == "OutOfSync" {
		return Problem{Severity: Warning, Status: "OutOfSync", Message: "the live state differs from git"}, true
	}
	return Problem{}, false
}

func argoConditionError(u *unstructured.Unstructured) string {
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conds {
		m, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if t, _ := m["type"].(string); strings.HasSuffix(t, "Error") {
			msg, _ := m["message"].(string)
			return oneLine(t + ": " + msg)
		}
	}
	return ""
}

// readyCondition reports a Ready condition that has been False past the
// grace period (issuance and reconciliation briefly flip it), or a Stalled
// condition (Flux): the controller gave up.
func (d *detector) readyCondition(u *unstructured.Unstructured) (Problem, bool) {
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	var out Problem
	found := false
	for _, c := range conds {
		m, ok := c.(map[string]any)
		if !ok {
			continue
		}
		t, _ := m["type"].(string)
		status, _ := m["status"].(string)
		reason, _ := m["reason"].(string)
		msg, _ := m["message"].(string)
		since := parseTime(m["lastTransitionTime"])
		switch {
		case t == "Stalled" && status == "True":
			return Problem{Severity: Critical, Status: firstNonEmpty(reason, "Stalled"), Message: oneLine(msg), Since: since}, true
		case t == "Ready" && status == "False" && d.pastGrace(since):
			out, found = Problem{Severity: Critical, Status: "NotReady", Message: oneLine(msg), Since: since}, true
			if reason != "" {
				out.Status = "NotReady · " + reason
			}
		case t == "Ready" && status == "Unknown" && d.pastGrace(since):
			out, found = Problem{Severity: Warning, Status: "Ready unknown", Message: oneLine(msg), Since: since}, true
		}
	}
	return out, found
}

func str(obj map[string]any, path ...string) string {
	s, _, _ := unstructured.NestedString(obj, path...)
	return s
}

func timeAt(obj map[string]any, path ...string) time.Time {
	return parseTime(str(obj, path...))
}

func parseTime(v any) time.Time {
	s, _ := v.(string)
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// kindID maps an apiVersion and Kind to a kind ID ("pods",
// "deployments.apps"). Well-known kinds use their registered ID; others
// follow the usual lower-case plural ("Application" →
// "applications.argoproj.io").
func kindID(apiVersion, kind string) string {
	group := ""
	if i := strings.IndexByte(apiVersion, '/'); i >= 0 {
		group = apiVersion[:i]
	}
	for _, k := range resource.Builtins() {
		if k.GVK.Kind == kind && k.GVR.Group == group {
			return k.ID()
		}
	}
	plural := strings.ToLower(resource.Pluralize(kind))
	if group == "" {
		return plural
	}
	return plural + "." + group
}
