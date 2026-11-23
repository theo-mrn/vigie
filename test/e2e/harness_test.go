//go:build e2e

package e2e

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/exp/teatest/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/action/builtin"
	"github.com/theo-mrn/vigie/internal/core/audit"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/config"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/tui"
)

const (
	// Terminal size of every scenario: wide enough for the detail panel.
	termW = 160
	termH = 45

	// ns is the seeded namespace the scenarios work in.
	ns = "payments"

	// Timeouts: UI reactions are fast once the cache is warm; cluster
	// operations (informer sync, pod deletion, log lines) take longer.
	uiTimeout      = 15 * time.Second
	clusterTimeout = 60 * time.Second
)

// e2eContext returns the kubeconfig context to test against, or skips.
func e2eContext(t *testing.T) string {
	t.Helper()
	for _, env := range []string{"VIGIE_E2E_CONTEXT", "VIG_E2E_CONTEXT"} {
		if v := os.Getenv(env); v != "" {
			return v
		}
	}
	t.Skip("VIGIE_E2E_CONTEXT is not set (run `make kind-up e2e`)")
	return ""
}

// kubeconfigPath is an explicit kubeconfig for the tests ("" = $KUBECONFIG
// or ~/.kube/config, like the binary).
func kubeconfigPath() string { return os.Getenv("VIGIE_E2E_KUBECONFIG") }

// appOptions configure one Vigie instance.
type appOptions struct {
	// Config is the content of config.yaml ("" = defaults).
	Config string
	// ReadOnly is --readonly.
	ReadOnly bool
}

// app is a running Vigie: real engine, real actions and audit log, real TUI
// model driven by teatest.
type app struct {
	t         *testing.T
	context   string
	eng       engine.Engine
	m         *tui.Model
	tm        *teatest.TestModel
	auditPath string
}

// startApp wires Vigie like cmd/vigie/wiring.go does, with the audit log in
// a temporary directory, and starts the UI on the payments namespace.
func startApp(t *testing.T, opts appOptions) *app {
	t.Helper()
	kctx := e2eContext(t)
	dir := t.TempDir()

	cfgPath := filepath.Join(dir, "config.yaml")
	if opts.Config != "" {
		if err := os.WriteFile(cfgPath, []byte(opts.Config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	live := config.NewLive(cfg)

	a := &app{t: t, context: kctx, auditPath: filepath.Join(dir, "audit.log")}
	auditLog, err := audit.Open(audit.Options{Path: a.auditPath})
	if err != nil {
		t.Fatalf("open audit log: %v", err)
	}
	t.Cleanup(func() { _ = auditLog.Close() })

	// Actions reach the cluster through the engine, built afterwards.
	var eng engine.Engine
	sessions := func(ctx context.Context, name string) (*cluster.Session, error) {
		ca, ok := eng.(engine.ClusterAccess)
		if !ok {
			return nil, errors.New("engine not ready")
		}
		return ca.ClusterSession(ctx, name)
	}
	reg := action.NewRegistry()
	if err := builtin.Register(reg, builtin.Deps{Sessions: sessions, Commands: cfg.Plugins.Commands}); err != nil {
		t.Fatalf("register actions: %v", err)
	}
	exec := action.NewExecutor(reg, action.ExecutorOptions{
		Guard:          action.GuardFromPolicy(live.ContextPolicy()),
		GlobalReadOnly: opts.ReadOnly,
		Audit:          auditLog,
	})
	eng, err = engine.New(engine.Options{
		Kubeconfig:     kubeconfigPath(),
		Context:        kctx,
		Namespace:      ns,
		ContextPolicy:  live.ContextPolicy(),
		ReadOnly:       opts.ReadOnly,
		Actions:        reg,
		Executor:       exec,
		LogBufferLines: cfg.Logs.BufferLines,
		// Like the binary (cmd/vigie/wiring.go): cluster monitoring
		// collects for the whole session.
		Metrics: engine.MetricsOptions{Background: true},
		Security: engine.SecurityOptions{
			// Never shell out to a local trivy from the tests.
			Trivy: engine.TrivyOptions{Enabled: config.TrivyDisabled},
		},
	})
	if err != nil {
		t.Fatalf("engine.New(%s): %v", kctx, err)
	}
	a.eng = eng

	t.Setenv("VIGIE_NERD_FONT", "")
	t.Setenv("LANG", "en_US.UTF-8")
	m, err := tui.NewModel(context.Background(), eng, tui.Options{
		Namespace: ns,
		Theme:     config.ThemeDark,
		Icons:     config.IconsASCII,
		Audit:     auditLog,
	}, colorprofile.Ascii)
	if err != nil {
		eng.Close()
		t.Fatalf("tui.NewModel: %v", err)
	}
	a.m = m
	a.tm = teatest.NewTestModel(t, m,
		teatest.WithInitialTermSize(termW, termH),
		teatest.WithProgramOptions(tea.WithColorProfile(colorprofile.Ascii)),
	)
	t.Cleanup(func() {
		_ = a.tm.Quit()
		a.tm.WaitFinished(t, teatest.WithFinalTimeout(10*time.Second))
		m.Close()
		eng.Close()
	})
	return a
}

// frame returns the last rendered frame without ANSI sequences.
func (a *app) frame() string { return ansi.Strip(a.m.LastFrame()) }

// waitFor waits until the frame contains every string.
func (a *app) waitFor(timeout time.Duration, subs ...string) string {
	a.t.Helper()
	return a.waitUntil(timeout, fmt.Sprintf("%q", subs), func(f string) bool {
		for _, s := range subs {
			if !strings.Contains(f, s) {
				return false
			}
		}
		return true
	})
}

// waitUntil polls the frame until cond holds, failing with the last frame.
func (a *app) waitUntil(timeout time.Duration, what string, cond func(frame string) bool) string {
	a.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		f := a.frame()
		if cond(f) {
			return f
		}
		if time.Now().After(deadline) {
			a.t.Fatalf("timed out after %s waiting for %s; last frame:\n%s", timeout, what, f)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// never checks that no frame shows sub during d (negative assertions).
func (a *app) never(d time.Duration, sub string) {
	a.t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if f := a.frame(); strings.Contains(f, sub) {
			a.t.Fatalf("frame unexpectedly shows %q:\n%s", sub, f)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// key sends one key press ("d", "enter", "esc", "ctrl+k"…).
func (a *app) key(s string) {
	a.t.Helper()
	a.tm.Send(keyMsg(s))
}

// typeText types s character by character.
func (a *app) typeText(s string) {
	for _, r := range s {
		a.tm.Send(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

// command runs a k9s-style palette command (":deploy").
func (a *app) command(c string) {
	a.key(":")
	a.typeText(c)
	a.key("enter")
}

// filter applies the fuzzy filter of the current list.
func (a *app) filter(s string) {
	a.key("/")
	a.typeText(s)
	a.key("enter")
}

// selectOnly filters the list down to the object name and waits until its
// row is loaded and selected (the filter shows in the title before the
// rows arrive: a key pressed earlier would hit an empty list).
func (a *app) selectOnly(name string) {
	a.t.Helper()
	a.filter(name)
	a.waitUntil(clusterTimeout, "the row of "+name, func(f string) bool {
		return strings.Contains(f, "/ "+name) && strings.Contains(f, "(1/") && strings.Count(f, name) >= 2
	})
}

func keyMsg(s string) tea.KeyPressMsg {
	switch s {
	case "enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter}
	case "esc":
		return tea.KeyPressMsg{Code: tea.KeyEscape}
	case "space":
		return tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}
	case "backspace":
		return tea.KeyPressMsg{Code: tea.KeyBackspace}
	case "tab":
		return tea.KeyPressMsg{Code: tea.KeyTab}
	}
	if rest, ok := strings.CutPrefix(s, "ctrl+"); ok && len(rest) == 1 {
		return tea.KeyPressMsg{Code: rune(rest[0]), Mod: tea.ModCtrl}
	}
	r := []rune(s)
	return tea.KeyPressMsg{Code: r[0], Text: s}
}

// --- cluster side -------------------------------------------------------

// kube returns a clientset on the e2e context, independent of Vigie.
func kube(t *testing.T) kubernetes.Interface {
	t.Helper()
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if p := kubeconfigPath(); p != "" {
		rules.ExplicitPath = p
	}
	cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: e2eContext(t)})
	rc, err := cc.ClientConfig()
	if err != nil {
		t.Fatalf("kubeconfig: %v", err)
	}
	cs, err := kubernetes.NewForConfig(rc)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

// createVictim creates a throwaway pod in payments and returns its name. It
// is removed at the end of the test if the scenario did not delete it.
func createVictim(t *testing.T, cs kubernetes.Interface) string {
	t.Helper()
	var b [4]byte
	_, _ = rand.Read(b[:])
	name := "e2e-victim-" + hex.EncodeToString(b[:])
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{"app.kubernetes.io/created-by": "vigie-e2e"}},
		Spec: corev1.PodSpec{
			TerminationGracePeriodSeconds: ptr.To[int64](1),
			Containers: []corev1.Container{{
				Name: "sleep", Image: "busybox:1.36", Command: []string{"sleep", "3600"},
			}},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := cs.CoreV1().Pods(ns).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create pod %s: %v", name, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = cs.CoreV1().Pods(ns).Delete(ctx, name, metav1.DeleteOptions{GracePeriodSeconds: ptr.To[int64](0)})
	})
	return name
}

// podExists reports whether the pod exists and is not being deleted.
func podExists(t *testing.T, cs kubernetes.Interface, name string) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := cs.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		t.Fatalf("get pod %s: %v", name, err)
	}
	return p.DeletionTimestamp == nil
}

// waitPodGone waits until the API server no longer serves the pod (or
// marks it for deletion: the kubelet then finishes the job).
func waitPodGone(t *testing.T, cs kubernetes.Interface, name string) {
	t.Helper()
	deadline := time.Now().Add(clusterTimeout)
	for podExists(t, cs, name) {
		if time.Now().After(deadline) {
			t.Fatalf("pod %s still exists %s after the delete", name, clusterTimeout)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// --- audit log ----------------------------------------------------------

// auditEntries reads the JSONL audit log of the app.
func (a *app) auditEntries() []audit.Entry {
	a.t.Helper()
	f, err := os.Open(a.auditPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		a.t.Fatalf("open audit log: %v", err)
	}
	defer f.Close()
	var out []audit.Entry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e audit.Entry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			a.t.Fatalf("audit log line %q: %v", sc.Text(), err)
		}
		out = append(out, e)
	}
	if err := sc.Err(); err != nil {
		a.t.Fatal(err)
	}
	return out
}

// requireAuditedDelete checks that the audit log records the successful
// delete of pod name on the e2e context.
func (a *app) requireAuditedDelete(name string) audit.Entry {
	a.t.Helper()
	deadline := time.Now().Add(uiTimeout)
	for {
		for _, e := range a.auditEntries() {
			if e.ActionID != builtin.IDDelete || e.Context != a.context {
				continue
			}
			for _, r := range e.Targets {
				if r.Name == name && r.Namespace == ns {
					if e.Result != audit.ResultOK {
						a.t.Fatalf("audit entry for %s: result %q (%s)", name, e.Result, e.Error)
					}
					return e
				}
			}
		}
		if time.Now().After(deadline) {
			a.t.Fatalf("no audited delete of %s in %s; entries: %+v", name, a.auditPath, a.auditEntries())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// logLineTime returns the instant of a `date` stamp ("15:04:05 UTC 2026")
// on the day of ref, the closest to ref (lines around midnight).
func logLineTime(stamp string, ref time.Time) time.Time {
	hms, err := time.Parse("15:04:05", stamp[:8])
	if err != nil {
		return time.Time{}
	}
	t := time.Date(ref.Year(), ref.Month(), ref.Day(), hms.Hour(), hms.Minute(), hms.Second(), 0, time.UTC)
	switch d := t.Sub(ref); {
	case d > 12*time.Hour:
		t = t.AddDate(0, 0, -1)
	case d < -12*time.Hour:
		t = t.AddDate(0, 0, 1)
	}
	return t
}

// snapshot writes the current frame to $VIGIE_E2E_SNAPSHOTS/<test>-<name>.txt
// when that variable is set (text screenshots for the documentation).
func (a *app) snapshot(name string) {
	dir := os.Getenv("VIGIE_E2E_SNAPSHOTS")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		a.t.Logf("snapshot: %v", err)
		return
	}
	file := filepath.Join(dir, a.t.Name()+"-"+name+".txt")
	if err := os.WriteFile(file, []byte(a.frame()), 0o600); err != nil {
		a.t.Logf("snapshot: %v", err)
	}
}

// timeRE matches the `date` output of deploy/risky ("15:04:05 UTC 2026").
var timeRE = regexp.MustCompile(`\d\d:\d\d:\d\d UTC \d{4}`)
