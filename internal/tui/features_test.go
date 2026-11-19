package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/theo-mrn/vigie/internal/core/audit"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func deterministic() *enginetest.Fake {
	return enginetest.New(enginetest.Deterministic(fixedNow())...)
}

// openView opens a palette view by its alias (":sec").
func (h *harness) openView(alias, title string) {
	h.t.Helper()
	h.key(":")
	h.typeText(alias)
	h.waitFor(": " + alias)
	h.key("enter")
	h.waitFor("Pods › ") // the palette is closed, the view pushed
	h.waitFor(title)
}

func TestGoldenLogsFollow(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key("j") // api-…-qjvl2: CrashLoopBackOff, 2 sources, one in error
	h.key("l")
	h.waitFor("Logs · api-cd4dcnnpd-qjvl2", "2 sources", "following")
	h.golden()
}

func TestGoldenLogsSearch(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key("l")
	h.waitFor("Logs · api-cd4dcnnpd-2wxh7", "following")
	h.key("/")
	h.typeText("payment")
	h.key("enter")
	h.waitFor("“payment”")
	h.key("N")
	h.golden()
}

func TestGoldenLogsFilter(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key("l")
	h.waitFor("Logs · api-cd4dcnnpd-2wxh7", "following")
	h.key("&")
	h.typeText("level=(warn|error")
	h.waitFor("missing closing )") // invalid regex: inline error, previous filter kept
	h.typeText(")")
	h.key("enter")
	h.key("t")
	h.waitFor("level=(warn|error)", "timestamps")
	h.golden()
}

func TestLogsTabStreamsAndStops(t *testing.T) {
	f := deterministic()
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key("]") // Details → YAML → … the Logs tab is reached with [ ] too
	h.key("]")
	h.key("]")
	h.key("]")
	h.waitFor("2 sources")
	if n := f.OpenLogStreams(); n != 1 {
		t.Fatalf("logs tab: %d streams open, want 1", n)
	}
	h.key("]") // Security tab: the stream stops
	h.waitFor("CRITICAL (1)")
	deadline := time.Now().Add(2 * time.Second)
	for f.OpenLogStreams() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d streams left open after leaving the Logs tab", f.OpenLogStreams())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestGoldenSecurityTab(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)", "5 findings")
	h.key("!")
	h.waitFor("CRITICAL (1)", "Privileged container", "HIGH (2)")
	h.golden()
}

func TestGoldenSecurityOverview(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.openView("sec", "Security overview (")
	h.waitFor("VIG-POD-001", "min severity")
	h.golden()
}

func TestSecurityOverviewJumpsToObject(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.openView("sec", "Security overview (")
	h.key("2") // high and above
	h.waitFor("[2 high]")
	h.key("enter")
	h.waitFor("Deployments (", "HIGH (2)")
}

func TestGoldenWhoCan(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.openView("who", "Who can…")
	h.typeText("get secrets payments")
	h.key("enter")
	h.waitFor("get secrets in payments", "ci-deployer")
	h.golden()
}

func TestGoldenMyPermissions(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.openView("can", "My permissions")
	h.waitFor("RESOURCE", "deployments.apps")
	h.golden()
}

func TestGoldenSubjectView(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.openView("who", "Who can…")
	h.typeText("get secrets payments")
	h.key("enter")
	h.waitFor("ci-deployer")
	for range 8 {
		frame := ansi.Strip(h.m.LastFrame())
		if line := selectedLine(frame); strings.Contains(line, "ci-deployer") {
			break
		}
		h.key("j")
		time.Sleep(10 * time.Millisecond)
	}
	h.key("enter")
	h.waitFor("ServiceAccount kube-system/ci-deployer", "Cluster-wide", "Findings")
	h.golden()
}

func selectedLine(frame string) string {
	for _, l := range strings.Split(frame, "\n") {
		if strings.Contains(l, "▌") {
			return l
		}
	}
	return ""
}

func TestGoldenPortForwards(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.openView("pf", "Port-forwards (")
	h.waitFor("127.0.0.1:8080", "lost connection")
	h.golden()
}

func TestPortForwardStop(t *testing.T) {
	f := deterministic()
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.openView("pf", "Port-forwards (3)")
	h.key("x")
	h.waitFor("Port-forwards (2)", "Stopped port-forward")
	if n := len(f.PortForwards()); n != 2 {
		t.Fatalf("%d port-forwards left, want 2", n)
	}
}

type fakeAudit []audit.Entry

func (a fakeAudit) Recent(n int) ([]audit.Entry, error) { return a[:min(n, len(a))], nil }

func TestGoldenAudit(t *testing.T) {
	now := fixedNow()
	pod := resource.Ref{Kind: resource.Pods.ID(), Namespace: "payments", Name: "api-cd4dcnnpd-qjvl2"}
	deploy := resource.Ref{Kind: resource.Deployments.ID(), Namespace: "payments", Name: "api"}
	sec := resource.Ref{Kind: resource.Secrets.ID(), Namespace: "payments", Name: "db-credentials"}
	rd := fakeAudit{ // newest first, like audit.Reader
		{Time: now.Add(-2 * time.Minute), Context: "kind-vigie", ActionID: "secret.copy-value", Title: "Copy secret value",
			Source: contrib.Builtin, Targets: []resource.Ref{sec}, Params: map[string]string{"key": audit.Redacted}, Result: audit.ResultOK},
		{Time: now.Add(-9 * time.Minute), Context: "kind-vigie", ActionID: "workload.scale", Title: "Scale",
			Source: contrib.Builtin, Targets: []resource.Ref{deploy}, Result: audit.ResultOK},
		{Time: now.Add(-14 * time.Minute), Context: "prod-eu", ActionID: "resource.delete", Title: "Delete",
			Source: contrib.Builtin, Targets: []resource.Ref{pod}, Result: audit.ResultBlocked, Error: "read-only context"},
		{Time: now.Add(-50 * time.Minute), Context: "kind-vigie", ActionID: "resource.delete", Title: "Delete",
			Source: contrib.Builtin, Targets: []resource.Ref{pod}, Result: audit.ResultError, Error: "pods \"api\" is forbidden"},
	}
	h := newHarness(t, deterministic(), Options{Namespace: "payments", Audit: rd})
	h.waitFor("Pods (6)")
	h.openView("audit", "Audit log (4)")
	h.waitFor("Copy secret value", "blocked")
	h.golden()
}

func TestAuditViewWithoutReader(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.openView("audit", "Audit log")
	h.waitFor("No audit log in this session")
}

// openSecret opens db-credentials and focuses its first key.
func openSecret(h *harness) {
	h.t.Helper()
	h.key(":")
	h.typeText("secrets")
	h.key("enter")
	h.waitFor("Secrets (3)", "db-credentials")
	h.key("tab")
	h.key("j") // first selectable item: the first key of "Data"
	h.waitFor("reveal username")
}

func TestGoldenSecretRevealed(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	openSecret(h)
	h.key("j")
	h.waitFor("reveal password")
	h.key("R")
	h.waitFor("demo-", "visible for 30s")
	h.golden()
}

func TestGoldenSecretRemasked(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	openSecret(h)
	h.key("j")
	h.key("R")
	h.waitFor("visible for 30s")
	h.key("esc") // back to the list…
	h.key("j")   // …another secret…
	h.key("k")   // …and back: the value is masked again
	h.waitFor("db-credentials")
	frame := ansi.Strip(h.m.LastFrame())
	if strings.Contains(frame, "not-a-real-secret") || strings.Contains(frame, "visible for 30s") {
		t.Fatalf("secret still revealed after a selection change:\n%s", frame)
	}
	h.golden()
}

func TestSecretCopyClearsClipboard(t *testing.T) {
	f := deterministic()
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	openSecret(h)
	h.key("c")
	h.waitFor("clipboard will be cleared in 30s")
	ids := executedIDs(f)
	if len(ids) != 1 || ids[0] != "secret.copy-value" {
		t.Fatalf("executed %v", ids)
	}
	if got := f.Executed()[0].Target.Params["key"]; got != "username" {
		t.Fatalf("copied key %q, want username", got)
	}
}

func TestGoldenOutputPanel(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key(":")
	h.typeText("nodes")
	h.key("enter")
	h.waitFor("Nodes (")
	h.key("D")
	h.waitFor("Cancel")
	h.key("y")
	h.waitFor("drained: 3 pods evicted")
	h.golden()
}

func TestSecurityLineSummaries(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "kube-system"})
	h.waitFor("Pods (")
	h.waitFor("no findings for coredns")
	h.openView("pf", "Port-forwards (")
	h.key("esc")
	h.waitFor("Pods (")
}

func TestServiceAccountLinkOpensSubject(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)", "Service Accou")
	h.key("tab")
	h.key("j") // Namespace →
	h.key("j") // Controlled By →
	h.key("j") // Service Account →
	h.key("enter")
	h.waitFor("ServiceAccount payments/api", "Can read Secrets", "Namespace payments")
}

func TestHelpListsLogsAndSecurity(t *testing.T) {
	h := newHarness(t, deterministic(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key("?")
	h.waitFor("Keyboard shortcuts", "regex filter", "scan images")
	frame := ansi.Strip(h.m.LastFrame())
	if strings.Contains(frame, "Apply edit") {
		t.Fatal("internal actions must not be listed in the help")
	}
}
