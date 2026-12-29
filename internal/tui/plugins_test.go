package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/exp/teatest/v2"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/tui/components/toast"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
	"github.com/theo-mrn/vigie/internal/tui/views"
)

var argoSrc = contrib.Plugin(enginetest.PluginArgo)

// pluginsFake is the deterministic seed with the demo plugins, their
// columns already computed.
func pluginsFake() *enginetest.Fake {
	return enginetest.New(append(enginetest.Deterministic(fixedNow()), enginetest.WithPlugins(0))...)
}

// testClock is a clock the test moves forward (deadlines).
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// newHarnessWith is newHarness with a clock and a hook run on the model
// before the program starts (test doubles).
func newHarnessWith(t *testing.T, f *enginetest.Fake, opts Options, now func() time.Time, setup func(*Model)) *harness {
	t.Helper()
	opts.Theme, opts.Icons = "dark", "auto"
	t.Setenv("VIGIE_NERD_FONT", "")
	t.Setenv("LANG", "en_US.UTF-8")
	m, err := newModel(context.Background(), f, opts, now, colorprofile.TrueColor)
	if err != nil {
		t.Fatal(err)
	}
	if setup != nil {
		setup(m)
	}
	tm := teatest.NewTestModel(t, m,
		teatest.WithInitialTermSize(testW, testH),
		teatest.WithProgramOptions(tea.WithColorProfile(colorprofile.TrueColor)),
	)
	t.Cleanup(func() {
		_ = tm.Quit()
		tm.WaitFinished(t, teatest.WithFinalTimeout(5*time.Second))
		m.Close()
	})
	return &harness{t: t, m: m, tm: tm}
}

// clearToasts dismisses the toasts shown so far (the startup ones).
func (h *harness) clearToasts() {
	h.t.Helper()
	for id := 1; id <= 20; id++ {
		h.tm.Send(toast.ExpireMsg{ID: id})
	}
}

// waitAnswers waits until the fake recorded n confirmation answers.
func waitAnswers(t *testing.T, f *enginetest.Fake, n int) []enginetest.ConfirmAnswer {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if a := f.ConfirmAnswers(); len(a) >= n {
			return a
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected %d confirmation answers, got %v", n, f.ConfirmAnswers())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// openPlugins opens the Plugins view with :plugins.
func (h *harness) openPlugins() {
	h.t.Helper()
	h.key(":")
	h.typeText("plugins")
	h.waitFor(": plugins")
	h.key("enter")
	h.waitFor("Plugins (4)", "argo-helper")
}

func (h *harness) waitApps() {
	h.t.Helper()
	h.key(":")
	h.typeText("app")
	h.waitFor(": app")
	h.key("enter")
	h.waitFor("Applications (3)")
}

// ---- goldens -------------------------------------------------------------------

func TestGoldenPluginsView(t *testing.T) {
	h := newHarness(t, pluginsFake(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)", "1 plugin needs your approval")
	h.clearToasts()
	h.waitGone("needs your approval")
	h.openPlugins()
	h.waitFor("Permissions (6)", "Recent output")
	h.golden()
}

func TestGoldenPluginsViewCrashed(t *testing.T) {
	h := newHarness(t, pluginsFake(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.clearToasts()
	h.openPlugins()
	for range 3 {
		h.key("j")
	}
	h.waitFor("panic: runtime error", "crashed 3 times")
	h.waitGone("needs your approval —")
	h.golden()
}

func TestGoldenConsentUnsignedDangerous(t *testing.T) {
	h := newHarness(t, pluginsFake(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.clearToasts()
	h.openPlugins()
	h.key("j")
	h.key("j")
	h.waitFor("pod-debugger 0.4.0")
	h.key("g")
	h.waitFor("Review plugin permissions", "Unsigned plugin", "Type pod-debugger to approve")
	h.waitGone("needs your approval —")
	h.golden()
}

func TestGoldenPluginDetailTab(t *testing.T) {
	h := newHarness(t, pluginsFake(), Options{Namespace: "argocd"})
	h.waitFor("Pods (")
	h.clearToasts()
	h.waitApps()
	h.waitFor("LAST SYNC", "4m ago")
	h.tm.Send(msgs.ShowTab{ID: "contrib:" + enginetest.TabArgoHistory})
	h.waitFor("Sync history of payments", "deployed by jane")
	h.waitGone("needs your approval —")
	h.golden()
}

func TestGoldenPluginView(t *testing.T) {
	h := newHarness(t, pluginsFake(), Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.clearToasts()
	h.key("ctrl+k")
	h.typeText("sync overview")
	h.waitFor("Argo: sync overview")
	h.key("enter")
	h.waitFor("Argo: sync overview (3)", "in-cluster/checkout")
	h.waitGone("needs your approval —")
	h.golden()
}

// openReleases opens the view whose rows have an action and a tab.
func openReleases(t *testing.T) (*harness, *enginetest.Fake) {
	t.Helper()
	f := pluginsFake()
	f.SeedRowView()
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.clearToasts()
	h.key("ctrl+k")
	h.typeText("releases")
	h.waitFor("Argo: releases")
	h.key("enter")
	h.waitFor("Argo: releases (3)", "release of api")
	h.waitGone("needs your approval —")
	return h, f
}

func TestGoldenPluginViewRowDetails(t *testing.T) {
	h, _ := openReleases(t)
	h.golden()
}

func TestPluginViewRowActions(t *testing.T) {
	h, f := openReleases(t)
	h.key("space") // marks api and moves to web
	h.waitFor("release of web")
	h.key("space")
	h.key("U")
	h.waitFor("Argo: undo release", "from ◇ argo-helper")
	h.key("y")
	deadline := time.Now().Add(5 * time.Second)
	for len(f.Executed()) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("nothing executed:\n%s", ansi.Strip(h.m.LastFrame()))
		}
		time.Sleep(10 * time.Millisecond)
	}
	p := f.Executed()[0]
	var names []string
	for _, r := range p.Target.Refs {
		names = append(names, r.Name)
	}
	if p.Action.ID != enginetest.ActionReleaseUndo || !p.Target.Kind.IsViewRow() || !slices.Equal(names, []string{"api", "web"}) {
		t.Fatalf("executed %s on %s %v", p.Action.ID, p.Target.Kind.ID(), names)
	}
}

func TestPluginViewEnterOpensTheObject(t *testing.T) {
	h, _ := openReleases(t)
	h.key("enter")
	h.waitFor("Deployments (", "api")
	h.waitGone("release of api")
}

func TestGoldenStatusSegments(t *testing.T) {
	f := pluginsFake()
	f.SetStatusSegments([]engine.StatusSegment{
		{ID: enginetest.SegmentIncidents, Text: "1 incident", Health: render.HealthBad, Source: argoSrc},
		{ID: "policy.score", Text: "compliance 92%", Health: render.HealthWarn, Source: contrib.Plugin(enginetest.PluginPolicy)},
	})
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)", "1 incident", "compliance 92%")
	h.clearToasts()
	h.waitGone("needs your approval —")
	h.golden()
}

func TestGoldenPluginConfirmPlan(t *testing.T) {
	f := pluginsFake()
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.clearToasts()
	h.waitGone("needs your approval —")
	plan := enginetest.RollbackPlan("checkout", false)
	f.RequestConfirm(argoSrc, "", "", &plan, fixedNow().Add(4*time.Minute+30*time.Second))
	h.waitFor("argo-helper asks to make this change", "targetRevision: 9b1e77d", "auto-cancels in 4:30")
	h.golden()
}

// ---- flows ------------------------------------------------------------------------

func TestPluginGrantFlow(t *testing.T) {
	f := pluginsFake()
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.openPlugins()
	h.key("j")
	h.key("j")
	h.waitFor("pod-debugger 0.4.0", "Needs grant")
	h.key("g")
	h.waitFor("Type pod-debugger to approve")
	h.typeText("pod-debug")
	h.key("enter")
	h.waitFor("The name does not match")
	h.typeText("ger")
	h.key("enter")
	h.waitFor("Approved pod-debugger")
	h.waitGone("Needs grant")
	for _, in := range f.Plugins() {
		if in.Name == enginetest.PluginDebug && in.State != engine.PluginStopped {
			t.Fatalf("pod-debugger state after grant: %v", in.State)
		}
	}
}

func TestPluginConsentCancelDoesNotGrant(t *testing.T) {
	f := pluginsFake()
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.openPlugins()
	h.key("j")
	h.key("j")
	h.key("g")
	h.waitFor("Type pod-debugger to approve")
	h.key("esc")
	h.waitGone("Review plugin permissions")
	for _, in := range f.Plugins() {
		if in.Name == enginetest.PluginDebug && in.State != engine.PluginNeedsGrant {
			t.Fatalf("cancel must not grant: %v", in.State)
		}
	}
}

func TestPluginDisableRemovesPaletteEntries(t *testing.T) {
	f := pluginsFake()
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key("ctrl+k")
	h.typeText(">argo")
	h.waitFor("Argo: refresh all applications", "◇ argo-helper")
	h.key("esc")
	h.waitGone("Command palette")
	h.openPlugins()
	h.key("e") // argo-helper is selected
	h.waitFor("Disabled argo-helper")
	h.waitFor("Disabled  ")
	h.key("esc")
	h.waitGone("Plugins (4)")
	h.key("ctrl+k")
	h.typeText(">argo")
	h.waitFor("› >argo")
	h.waitGone("Argo: refresh all applications")
	h.key("esc")
	h.waitGone("1 incident") // its status segment is gone with it (tick)
}

func TestPluginEnableCrashed(t *testing.T) {
	f := pluginsFake()
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.openPlugins()
	for range 3 {
		h.key("j")
	}
	h.waitFor("crashed 3 times")
	h.key("e")
	h.waitFor("Enabled cost-insights")
	for _, in := range f.Plugins() {
		if in.Name == enginetest.PluginCost && in.State != engine.PluginStopped {
			t.Fatalf("cost-insights state after enable: %v", in.State)
		}
	}
}

func TestPluginConfirmQueueAndDeadline(t *testing.T) {
	f := pluginsFake()
	clk := &testClock{now: fixedNow()}
	h := newHarnessWith(t, f, Options{Namespace: "payments"}, clk.Now, nil)
	h.waitFor("Pods (6)")
	first := f.RequestConfirm(argoSrc, "Refresh the cache?", "The report will be rebuilt.", nil, fixedNow().Add(time.Minute))
	second := f.RequestConfirm(argoSrc, "Notify the on-call?", "", nil, fixedNow().Add(10*time.Minute))
	h.waitFor("Refresh the cache?", "auto-cancels in 1:00")
	if strings.Contains(ansi.Strip(h.m.LastFrame()), "Notify the on-call?") {
		t.Fatal("confirmations must be shown one at a time")
	}
	clk.Advance(61 * time.Second)
	h.waitFor("Notify the on-call?") // the first expired, the second comes up
	a := waitAnswers(t, f, 1)
	if a[0] != (enginetest.ConfirmAnswer{ID: first, OK: false}) {
		t.Fatalf("deadline must answer no: %v", a)
	}
	h.waitFor("confirmation timed out")
	h.key("esc")
	a = waitAnswers(t, f, 2)
	if a[1] != (enginetest.ConfirmAnswer{ID: second, OK: false}) {
		t.Fatalf("esc must answer no: %v", a)
	}
	h.waitGone("Notify the on-call?")
}

func TestPluginConfirmYesAfterGuard(t *testing.T) {
	f := pluginsFake()
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	id := f.RequestConfirm(argoSrc, "Acknowledge the incident?", "", nil, time.Time{})
	h.waitFor("Acknowledge the incident?")
	h.key("y") // swallowed: the prompt just appeared
	time.Sleep(confirmGuard + 50*time.Millisecond)
	if len(f.ConfirmAnswers()) != 0 {
		t.Fatal("a key pressed as the prompt appears must not answer it")
	}
	h.key("y")
	a := waitAnswers(t, f, 1)
	if a[0] != (enginetest.ConfirmAnswer{ID: id, OK: true}) {
		t.Fatalf("answers %v", a)
	}
}

func TestPluginConfirmWaitsForPalette(t *testing.T) {
	f := pluginsFake()
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key("ctrl+k")
	h.waitFor("Command palette")
	f.RequestConfirm(argoSrc, "Acknowledge the incident?", "", nil, time.Time{})
	h.waitFor("argo-helper is waiting for your confirmation")
	h.typeText("y") // typed in the palette, not an answer
	h.key("esc")
	h.waitFor("Acknowledge the incident?")
	if len(f.ConfirmAnswers()) != 0 {
		t.Fatal("the confirmation must wait for the palette to close")
	}
}

func TestPluginNotifyCoalesced(t *testing.T) {
	f := pluginsFake()
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	for range 3 {
		f.Notify(argoSrc, "warn", "checkout is OutOfSync")
	}
	h.waitFor("argo-helper: checkout is OutOfSync (×3)")
	if n := strings.Count(ansi.Strip(h.m.LastFrame()), "checkout is OutOfSync"); n != 1 {
		t.Fatalf("identical notifications must coalesce, shown %d times", n)
	}
}

func TestPluginNotifyStripsEscapes(t *testing.T) {
	f := pluginsFake()
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	f.Notify(argoSrc, "info", "\x1b[31mred\x1b[0m\x1b]52;c;ZXZpbA==\x07 done")
	h.waitFor("argo-helper: red done")
	if strings.Contains(h.m.LastFrame(), "]52;") {
		t.Fatal("plugin text must never carry escape sequences")
	}
}

type openRecorder struct {
	mu   sync.Mutex
	urls []string
	err  error
}

func (r *openRecorder) open(u string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.urls = append(r.urls, u)
	return r.err
}

func (r *openRecorder) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.urls)
}

func TestPluginOpenURLUsesOpener(t *testing.T) {
	f := pluginsFake()
	rec := &openRecorder{}
	h := newHarnessWith(t, f, Options{Namespace: "payments"}, fixedNow, func(m *Model) { m.opener = rec.open })
	h.waitFor("Pods (6)")
	f.OpenURL(argoSrc, "https://argocd.internal/applications/payments")
	h.waitFor("argo-helper opened")
	f.OpenURL(argoSrc, "javascript:alert(1)")
	h.waitFor("asked to open an invalid URL")
	f.OpenURL(argoSrc, "https://argocd.internal/a b")
	if got := rec.got(); len(got) != 1 || got[0] != "https://argocd.internal/applications/payments" {
		t.Fatalf("opener calls %q", got)
	}
}

func TestPluginOpenURLWithoutOpener(t *testing.T) {
	f := pluginsFake()
	rec := &openRecorder{err: errNoOpener}
	h := newHarnessWith(t, f, Options{Namespace: "payments"}, fixedNow, func(m *Model) { m.opener = rec.open })
	h.waitFor("Pods (6)")
	f.OpenURL(argoSrc, "https://argocd.internal/x")
	h.waitFor("No browser opener found for", "URL copied to the")
}

func TestOpenerArgvNeverAShell(t *testing.T) {
	const u = "https://example.com/?a=1&b=$(rm -rf ~)"
	for _, goos := range []string{"darwin", "linux", "freebsd", "windows"} {
		name, args := openerArgv(goos, u)
		if slices.Contains([]string{"sh", "bash", "zsh", "cmd", "cmd.exe", "powershell", "pwsh"}, name) {
			t.Fatalf("%s: opener %q is a shell", goos, name)
		}
		if len(args) == 0 || args[len(args)-1] != u || slices.Contains(args, "/c") || slices.Contains(args, "-c") {
			t.Fatalf("%s: the URL must be one argument of its own: %q %q", goos, name, args)
		}
	}
	for _, bad := range []string{"", "file:///etc/passwd", "javascript:alert(1)", "-oProxyCommand=x", "https://", "https://a b"} {
		if _, ok := validURL(bad); ok {
			t.Fatalf("validURL(%q) must refuse", bad)
		}
	}
}

func TestPluginClipboard(t *testing.T) {
	f := pluginsFake()
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	f.WriteClipboard(argoSrc, "kubectl -n shop rollout restart deployment/api")
	h.waitFor("argo-helper copied to the", "kubectl")
}

func TestNoPluginsNoEventLoop(t *testing.T) {
	m, err := newModel(context.Background(), deterministic(), Options{Theme: "dark"}, fixedNow, colorprofile.TrueColor)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if m.uiEvents != nil || m.waitUIEvent() != nil {
		t.Fatal("without plugins there is no event loop to run")
	}
	if cmd := m.pluginStartupToast(); cmd != nil {
		t.Fatal("no plugin, no startup toast")
	}
}

func TestPluginEventLoopStopsOnClose(t *testing.T) {
	m, err := newModel(context.Background(), pluginsFake(), Options{Theme: "dark"}, fixedNow, colorprofile.TrueColor)
	if err != nil {
		t.Fatal(err)
	}
	cmd := m.waitUIEvent()
	if cmd == nil {
		t.Fatal("plugins: the event loop must run")
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	m.Close()
	select {
	case msg := <-done:
		if msg != nil {
			t.Fatalf("closed model: %v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the event loop must stop when the model closes")
	}
}

func TestPluginCommandFromPaletteAndKey(t *testing.T) {
	f := pluginsFake()
	rec := &openRecorder{}
	h := newHarnessWith(t, f, Options{Namespace: "payments"}, fixedNow, func(m *Model) { m.opener = rec.open })
	h.waitFor("Pods (6)")
	h.key("ctrl+k")
	h.typeText(">refresh all")
	h.waitFor("Argo: refresh all applications")
	h.key("enter")
	h.waitFor("Refreshed 3 applications")
	h.key("A") // Argo: open dashboard, bound by the plugin
	h.waitFor("argo-helper opened")
	if got := rec.got(); len(got) != 1 || got[0] != "https://argocd.internal/applications" {
		t.Fatalf("opener calls %q", got)
	}
	runs := f.CommandRuns()
	if len(runs) != 2 || runs[0].ID != enginetest.CommandArgoRefresh || runs[1].ID != enginetest.CommandArgoUI {
		t.Fatalf("runs %+v", runs)
	}
	if len(runs[0].Target.Refs) != 1 || runs[0].Target.Kind.ID() != "pods" {
		t.Fatalf("commands run on the selection: %+v", runs[0].Target)
	}
}

func TestPluginCommandOutputAndError(t *testing.T) {
	f := pluginsFake()
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	h.key("ctrl+k")
	h.typeText(">export compliance")
	h.waitFor("Policy: export compliance report")
	h.key("enter")
	h.waitFor("ACME compliance report", "Score: 92%")
	h.key("esc")
	h.waitGone("ACME compliance report")
	f.SetCommandFunc(func(context.Context, string, action.Target) (action.Result, error) {
		return action.Result{}, errors.New("plugin crashed")
	})
	h.key("ctrl+k")
	h.typeText(">refresh all")
	h.waitFor("Argo: refresh all applications")
	h.key("enter")
	h.waitFor("Argo: refresh all applications: plugin crashed")
}

func TestPluginCommandKeyNeverShadowsBuiltins(t *testing.T) {
	f := pluginsFake()
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)")
	if !h.m.env.Keys.Bound("y") || h.m.env.Keys.Bound("A") {
		t.Fatal("y is built-in, A is free")
	}
}

func TestPluginTabTimeout(t *testing.T) {
	old := views.TabTimeout
	// Long enough for the retry on a slow runner under -race, far below the
	// 2 s plugin delay that makes the first load time out.
	views.TabTimeout = 500 * time.Millisecond
	t.Cleanup(func() { views.TabTimeout = old })
	f := pluginsFake()
	f.SetPluginDelay(2 * time.Second)
	h := newHarness(t, f, Options{Namespace: "argocd"})
	h.waitFor("Pods (")
	h.waitApps()
	h.tm.Send(msgs.ShowTab{ID: "contrib:" + enginetest.TabArgoHistory})
	h.waitFor("Loading History from argo-helper")
	h.waitFor("History timed out", "Press r to try again")
	f.SetPluginDelay(0)
	h.key("tab") // focus the panel
	h.key("r")
	h.waitFor("Sync history of payments")
}

func TestPluginTabFollowsSelection(t *testing.T) {
	f := pluginsFake()
	f.SetPluginDelay(150 * time.Millisecond)
	h := newHarness(t, f, Options{Namespace: "argocd"})
	h.waitFor("Pods (")
	h.waitApps()
	h.tm.Send(msgs.ShowTab{ID: "contrib:" + enginetest.TabArgoHistory})
	h.waitFor("Loading History")
	h.key("j") // another app while the first render is in flight
	h.waitFor("Sync history of checkout")
	if strings.Contains(ansi.Strip(h.m.LastFrame()), "Sync history of payments") {
		t.Fatal("a stale render must not be shown")
	}
}

func TestPluginColumnPendingThenValues(t *testing.T) {
	f := enginetest.New(append(enginetest.Deterministic(fixedNow()), enginetest.WithPlugins(-1))...)
	h := newHarness(t, f, Options{Namespace: "argocd"})
	h.waitFor("Pods (")
	h.waitApps()
	h.waitFor("LAST SYNC◇")
	if strings.Contains(ansi.Strip(h.m.LastFrame()), "4m ago") {
		t.Fatal("plugin cells start pending")
	}
	f.ResolvePluginColumns()
	h.waitFor("4m ago", "drift 5h")
}

func TestHelpListsPluginKeys(t *testing.T) {
	f := pluginsFake()
	h := newHarness(t, f, Options{Namespace: "argocd"})
	h.waitFor("Pods (")
	h.waitApps()
	h.waitFor("argo: rollback◇") // help bar entry with its origin marker
	h.key("?")
	h.waitFor("Keyboard shortcuts", "◇ argo-helper", "argo: rollback", "Argo: open dashbo…", "1 incident")
}

func TestPluginRollbackActionConfirm(t *testing.T) {
	f := pluginsFake()
	h := newHarness(t, f, Options{Namespace: "argocd"})
	h.waitFor("Pods (")
	h.waitApps()
	h.key("R")
	h.waitFor("Argo: rollback", "from ◇ argo-helper")
	h.key("esc")
}

func TestStatusSegmentClickShowsOrigin(t *testing.T) {
	f := pluginsFake()
	h := newHarness(t, f, Options{Namespace: "payments"})
	h.waitFor("Pods (6)", "1 incident")
	h.clearToasts()
	h.waitGone("needs your approval —")
	line := strings.Split(ansi.Strip(h.m.LastFrame()), "\n")[testH-2]
	x := strings.Index(line, "1 incident")
	if x < 0 {
		t.Fatalf("segment not on the status line: %q", line)
	}
	h.tm.Send(tea.MouseClickMsg{X: len([]rune(line[:x])), Y: testH - 2, Button: tea.MouseLeft})
	h.waitFor("1 incident · from ◇ argo-helper")
}
