//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/action/builtin"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// confirmText is shown by the delete preview (builtin delete action).
const confirmText = "This cannot be undone"

// TestScenarioStartNavigateLogsDelete is the §11 scenario: start → pods of
// payments → navigation (deployments, drill into api, back) → live logs of
// deploy/risky → confirmed delete of a throwaway pod → gone from the API
// and recorded in the audit log.
func TestScenarioStartNavigateLogsDelete(t *testing.T) {
	cs := kube(t)
	a := startApp(t, appOptions{})

	// Start: the pods of payments, from the real cluster.
	start := time.Now()
	a.waitFor(clusterTimeout, "Pods (", "ns payments", "api-", "risky-", "db-0")
	t.Logf("first pod list after %s", time.Since(start).Round(time.Millisecond))
	a.snapshot("pods")

	// Navigation: deployments, Enter on api → its pods, Esc back.
	a.command("deploy")
	a.waitFor(uiTimeout, "Deployments (", "crasher", "risky")
	a.filter("api")
	a.waitFor(uiTimeout, "/ api")
	a.key("enter")
	a.waitFor(clusterTimeout, "deploy/api", "Pods (3)")
	if f := a.frame(); strings.Contains(f, "risky-") || strings.Contains(f, "db-0") {
		t.Fatalf("drill into deploy/api shows other pods:\n%s", f)
	}
	a.key("esc")
	a.waitUntil(uiTimeout, "back on the deployments", func(f string) bool {
		return strings.Contains(f, "Deployments (") && !strings.Contains(f, "deploy/api")
	})
	a.key("esc") // clear the filter
	a.waitFor(uiTimeout, "crasher", "risky")

	// Logs of deploy/risky: a new line must arrive while we watch.
	a.filter("risky")
	a.waitFor(uiTimeout, "/ risky")
	opened := time.Now().UTC().Truncate(time.Second)
	a.key("l")
	a.waitUntil(clusterTimeout, "a log line of deploy/risky", func(f string) bool {
		return strings.Contains(f, "Logs") && timeRE.MatchString(f)
	})
	a.snapshot("logs")
	// risky prints `date` every 3s: a line stamped after the logs were
	// opened can only come from the follow stream, not from the backlog.
	a.waitUntil(clusterTimeout, "a log line written after the logs were opened", func(f string) bool {
		for _, l := range timeRE.FindAllString(f, -1) {
			if logLineTime(l, opened).After(opened) {
				return true
			}
		}
		return false
	})
	a.key("esc") // close the logs
	a.waitUntil(uiTimeout, "back on the deployments", func(f string) bool {
		return strings.Contains(f, "Deployments (") && !strings.Contains(f, "Logs ·")
	})

	// Confirmed delete of a throwaway pod.
	victim := createVictim(t, cs)
	a.command("pods")
	a.waitFor(uiTimeout, "Pods (")
	a.selectOnly(victim)
	a.key("d")
	a.waitFor(uiTimeout, confirmText, victim)
	a.snapshot("confirm-delete")
	a.key("y")
	a.waitFor(uiTimeout, "Deleted pod "+ns+"/"+victim)
	waitPodGone(t, cs, victim)
	e := a.requireAuditedDelete(victim)
	if e.Source != "builtin" || e.OSUser == "" {
		t.Errorf("audit entry = %+v, want source builtin and an OS user", e)
	}
}

// TestScenarioCancelKeepsPod checks that answering "no" changes nothing and
// writes nothing to the audit log.
func TestScenarioCancelKeepsPod(t *testing.T) {
	cs := kube(t)
	a := startApp(t, appOptions{})
	victim := createVictim(t, cs)
	a.waitFor(clusterTimeout, "Pods (", "ns payments")
	a.selectOnly(victim)
	a.key("d")
	a.waitFor(uiTimeout, confirmText)
	a.key("n")
	a.waitUntil(uiTimeout, "the dialog to close", func(f string) bool { return !strings.Contains(f, confirmText) })
	if !podExists(t, cs, victim) {
		t.Fatal("pod deleted although the delete was cancelled")
	}
	if n := len(a.auditEntries()); n != 0 {
		t.Fatalf("cancelled delete wrote %d audit entries", n)
	}
}

// TestScenarioReadOnly checks --readonly: the badge is shown, delete is not
// offered (no dialog, absent from the palette), the engine refuses to plan
// it, and the pod survives.
func TestScenarioReadOnly(t *testing.T) {
	cs := kube(t)
	victim := createVictim(t, cs)
	a := startApp(t, appOptions{ReadOnly: true})
	a.waitFor(clusterTimeout, "Pods (", "READ-ONLY")
	a.selectOnly(victim)

	a.key("d")
	a.never(2*time.Second, confirmText)

	a.key("ctrl+k")
	a.typeText("delete")
	a.waitFor(uiTimeout, "› delete", "No matching command")
	a.key("esc")

	requireBlocked(t, a, victim)
	if !podExists(t, cs, victim) {
		t.Fatal("pod deleted in read-only mode")
	}
}

// TestScenarioReadOnlyContext checks a context marked readonly in the
// config (no --readonly flag).
func TestScenarioReadOnlyContext(t *testing.T) {
	cs := kube(t)
	victim := createVictim(t, cs)
	cfg := fmt.Sprintf("contexts:\n  %q:\n    readonly: true\n", e2eContext(t))
	a := startApp(t, appOptions{Config: cfg})
	a.waitFor(clusterTimeout, "Pods (", "READ-ONLY")
	a.selectOnly(victim)
	a.key("d")
	a.never(2*time.Second, confirmText)
	requireBlocked(t, a, victim)
	if !podExists(t, cs, victim) {
		t.Fatal("pod deleted on a read-only context")
	}
}

// TestScenarioProtectedContext checks a protected context: red PROD header,
// the delete requires retyping the pod name (an empty answer is refused),
// then the pod is deleted and audited.
func TestScenarioProtectedContext(t *testing.T) {
	cs := kube(t)
	victim := createVictim(t, cs)
	// A glob with env=prod: exercises both the pattern matching and the
	// "env=prod is always protected" rule.
	cfg := "contexts:\n  \"kind-*\":\n    labels: { env: prod }\n  \"" + e2eContext(t) + "\":\n    protected: true\n"
	a := startApp(t, appOptions{Config: cfg})
	a.waitFor(clusterTimeout, "Pods (", "PROD")
	a.selectOnly(victim)

	a.key("d")
	a.waitFor(uiTimeout, confirmText, "Type")
	a.snapshot("confirm-protected")
	a.key("y") // "y" is just a character of the name prompt here
	a.key("backspace")
	a.key("enter") // empty name: refused
	a.waitFor(uiTimeout, "Type")
	time.Sleep(500 * time.Millisecond) // give a wrongly accepted delete time to land
	if !podExists(t, cs, victim) {
		t.Fatal("TypeName confirmation accepted an empty answer")
	}
	a.typeText(victim)
	a.key("enter")
	a.waitFor(uiTimeout, "Deleted pod "+ns+"/"+victim)
	waitPodGone(t, cs, victim)
	a.requireAuditedDelete(victim)
}

// requireBlocked checks at the engine level that a delete of the pod
// cannot be planned (read-only guard rails).
func requireBlocked(t *testing.T, a *app, name string) {
	t.Helper()
	k, ok := a.eng.LookupKind(resource.Pods.ID())
	if !ok {
		k = resource.Pods
	}
	for _, d := range a.eng.Actions(k) {
		if d.ID == builtin.IDDelete {
			t.Errorf("read-only: Actions(pods) still lists %s", builtin.IDDelete)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := a.eng.Plan(ctx, builtin.IDDelete, action.Target{
		Context: a.context, Kind: k,
		Refs: []resource.Ref{{Kind: k.ID(), Namespace: ns, Name: name}},
	})
	if err == nil && p.Blocked == "" {
		t.Fatalf("read-only: delete plan is not blocked: %+v", p)
	}
	if err == nil {
		// A blocked plan must not execute either.
		if _, err := a.eng.Execute(ctx, p); err == nil {
			t.Fatal("read-only: blocked plan executed")
		}
	}
}

// TestScenarioProblems: the problems view of payments shows the seed's
// crash-looping pod, with its reason, and its logs open from there.
func TestScenarioProblems(t *testing.T) {
	a := startApp(t, appOptions{})
	a.waitFor(clusterTimeout, "Pods (", "ns payments")
	a.command("problems")
	a.waitFor(clusterTimeout, "Problems (", "crasher-", "CrashLoopBackOff", "critical")
	a.snapshot("problems")
	a.filter("crasher")
	a.waitFor(uiTimeout, "/ crasher")
	a.key("enter")
	a.key("l")
	a.waitFor(clusterTimeout, "logs crasher-")
}

// TestScenarioCluster opens the cluster monitoring view: the nodes with
// their disk usage read from the kubelet stats (kind serves them to the
// admin user), and an explanation instead of the CPU/memory charts when
// metrics-server is not installed.
func TestScenarioCluster(t *testing.T) {
	a := startApp(t, appOptions{})
	a.waitFor(clusterTimeout, "Pods (", "ns payments")
	a.command("cluster")
	frame := a.waitUntil(clusterTimeout, "cluster view with node disk usage", func(f string) bool {
		return strings.Contains(f, "Nodes (") && strings.Contains(f, "control-plane") &&
			regexp.MustCompile(`Disk\s+\d+%`).MatchString(f)
	})
	a.snapshot("cluster")
	if !strings.Contains(frame, "metrics-server is not installed") {
		t.Fatalf("expected the metrics-server explanation (kind has none):\n%s", frame)
	}
}
