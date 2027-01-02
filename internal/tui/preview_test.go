//go:build preview

package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
)

// TestPreview writes raw (colored) frames for design review:
// go test -tags preview ./internal/tui -run TestPreview -args -dir=…
func TestPreview(t *testing.T) {
	dir := os.Getenv("VIGIE_PREVIEW_DIR")
	if dir == "" {
		t.Skip("VIGIE_PREVIEW_DIR not set")
	}
	write := func(name string, h *harness) {
		if err := os.WriteFile(filepath.Join(dir, name+".ansi"), []byte(h.m.LastFrame()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h := newHarnessSized(t, deterministic(), Options{Namespace: "payments", Theme: os.Getenv("VIGIE_PREVIEW_THEME")}, 150, 40)
	h.waitFor("Pods (6)", "Problems (3)")
	write("pods", h)
	h.key("y")
	h.waitFor("apiVersion")
	write("yaml", h)
	h2 := newHarnessSized(t, deterministic(), Options{AllNamespaces: true, Theme: os.Getenv("VIGIE_PREVIEW_THEME")}, 150, 40)
	h2.waitFor("Pods (23)")
	h2.key("l")
	h2.waitFor("logs")
	write("logs", h2)
	h3 := newHarnessSized(t, deterministic(), Options{Namespace: "payments", Theme: os.Getenv("VIGIE_PREVIEW_THEME")}, 100, 30)
	h3.waitFor("Pods (6)")
	write("narrow", h3)
	h3.key("ctrl+k")
	h3.waitFor("›")
	write("palette", h3)
	h4 := newHarnessSized(t, deterministic(), Options{Namespace: "payments", Theme: os.Getenv("VIGIE_PREVIEW_THEME"), Icons: os.Getenv("VIGIE_PREVIEW_ICONS")}, 150, 40)
	h4.waitFor("Pods (6)")
	h4.command("cluster")
	h4.waitFor("collecting since", "Volumes (")
	write("cluster", h4)
	h5 := newHarnessSized(t, deterministic(), Options{Namespace: "payments", Theme: os.Getenv("VIGIE_PREVIEW_THEME"), Icons: os.Getenv("VIGIE_PREVIEW_ICONS")}, 100, 30)
	h5.waitFor("Pods (6)")
	h5.command("cluster")
	h5.waitFor("collecting since", "Nodes (")
	write("cluster-narrow", h5)
}

// TestPreviewApps writes the application screens from the showcase cluster.
func TestPreviewApps(t *testing.T) {
	dir := os.Getenv("VIGIE_PREVIEW_DIR")
	if dir == "" {
		t.Skip("VIGIE_PREVIEW_DIR not set")
	}
	f := showcase()
	f.SetApps(brokenCall("payments"))
	broken := newHarnessSized(t, f, Options{Namespace: "payments"}, 150, 30)
	broken.waitFor("Pods (")
	broken.command("flow")
	broken.waitFor("Uses", "Reason")
	if err := os.WriteFile(filepath.Join(dir, "flow-broken.ansi"), []byte(broken.m.Render()), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, size := range [][2]int{{150, 42}, {100, 30}} {
		sh := newSite(t, size[0], size[1], "", Options{})
		sh.waitFor("Pods (")
		for _, s := range []struct{ id, wait string }{{"apps", "failing"}, {"timeline", "What happened"}, {"flow", "Uses"}} {
			sh.key("a")
			sh.waitFor(s.wait)
			time.Sleep(200 * time.Millisecond)
			name := fmt.Sprintf("%s-%d.ansi", s.id, size[0])
			if err := os.WriteFile(filepath.Join(dir, name), []byte(sh.frame()), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// ---- site frames ----------------------------------------------------------------
//
// TestSiteFrames renders the frames of the marketing site (vigie-landing,
// src/data/tui) from the showcase cluster of enginetest, in the default
// theme (graphite) and icons:
//
//	VIGIE_PREVIEW_DIR=/tmp/frames go test -tags preview -run TestSiteFrames ./internal/tui/
//
// It writes <name>.ansi for each frame, frames.json (name → cols, rows),
// <name>.meta.json for frames whose lines the page animates, and film.json
// (the sequences of the product film). The landing's scripts/ansi-to-frame.mjs
// turns them into JSON frames.

type siteShots struct {
	t     *testing.T
	dir   string
	sizes map[string][2]int
	film  map[string][]string
	order []string
}

type siteHarness struct {
	*harness
	f    *enginetest.Fake
	w, h int
}

func newSite(t *testing.T, w, h int, contextName string, opts Options) *siteHarness {
	t.Helper()
	f := enginetest.New(append(enginetest.Deterministic(fixedNow()), enginetest.WithShowcase())...)
	if contextName != "" {
		if _, err := f.SwitchContext(context.Background(), contextName); err != nil {
			t.Fatal(err)
		}
	}
	if opts.Namespace == "" && !opts.AllNamespaces {
		opts.Namespace = "payments"
	}
	opts.Theme = "dark" // graphite, the default
	opts.Icons = "auto"
	return &siteHarness{harness: newHarnessSized(t, f, opts, w, h), f: f, w: w, h: h}
}

// hideDrawer closes the problems drawer (P focuses it, P again hides it).
func (sh *siteHarness) hideDrawer() {
	sh.t.Helper()
	sh.key("P")
	sh.waitFor("esc  back") // focused: its own key help
	sh.key("P")
	sh.waitGone("P focus")
}

// scrollUntil presses k until done says the frame is right.
func (sh *siteHarness) scrollUntil(k string, done func(lines []string) bool) {
	sh.t.Helper()
	for range 200 {
		if done(strings.Split(ansi.Strip(sh.m.LastFrame()), "\n")) {
			return
		}
		prev := sh.m.LastFrame()
		sh.key(k)
		deadline := time.Now().Add(time.Second)
		for sh.m.LastFrame() == prev && time.Now().Before(deadline) {
			time.Sleep(2 * time.Millisecond)
		}
	}
	sh.t.Fatalf("scrolled 200 times:\n%s", ansi.Strip(sh.m.LastFrame()))
}

// frame is the current frame: the last one the program rendered.
func (sh *siteHarness) frame() string { return sh.m.LastFrame() }

func (s *siteShots) shot(name string, sh *siteHarness) []string {
	s.t.Helper()
	out := sh.frame()
	if err := os.WriteFile(filepath.Join(s.dir, name+".ansi"), []byte(out), 0o644); err != nil {
		s.t.Fatal(err)
	}
	s.sizes[name] = [2]int{sh.w, sh.h}
	s.order = append(s.order, name)
	return strings.Split(ansi.Strip(out), "\n")
}

func (s *siteShots) filmShot(seq string, sh *siteHarness) {
	s.t.Helper()
	name := fmt.Sprintf("film-%s-%d", seq, len(s.film[seq])+1)
	s.shot(name, sh)
	s.film[seq] = append(s.film[seq], name)
}

func (s *siteShots) writeJSON(name string, v any) {
	s.t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, name), append(b, '\n'), 0o644); err != nil {
		s.t.Fatal(err)
	}
}

// linesWith returns the indexes of the lines containing every string.
func linesWith(lines []string, subs ...string) []int {
	var out []int
	for i, l := range lines {
		ok := true
		for _, s := range subs {
			if !strings.Contains(l, s) {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, i)
		}
	}
	return out
}

func firstLineWith(t *testing.T, lines []string, subs ...string) int {
	t.Helper()
	if l := linesWith(lines, subs...); len(l) > 0 {
		return l[0]
	}
	t.Fatalf("no line with %q in:\n%s", subs, strings.Join(lines, "\n"))
	return -1
}

func TestSiteFrames(t *testing.T) {
	dir := os.Getenv("VIGIE_PREVIEW_DIR")
	if dir == "" {
		t.Skip("VIGIE_PREVIEW_DIR not set")
	}
	s := &siteShots{t: t, dir: dir, sizes: map[string][2]int{}, film: map[string][]string{}}
	crasher := "api-cd4dcnnpd-g5rpv"

	// hero-pods: the pods screen and problems drawer. The drawer
	// gets its three rows from 27 lines up (a quarter of the body).
	{
		sh := newSite(t, 132, 27, "", Options{})
		sh.waitFor("Pods (9)", "Problems (3)", "SINCE", "ledger-")
		lines := s.shot("hero-pods", sh)
		head := firstLineWith(t, lines, "Problems (3)", "P focus")
		// The drawer: its title, column header and three rows.
		s.writeJSON("hero-pods.meta.json", map[string]any{"drawerLines": []int{head, head + 1, head + 2, head + 3, head + 4}})
	}

	// apercu-detail: the list beside the detail panel, on its Logs tab.
	{
		sh := newSite(t, 176, 44, "", Options{})
		sh.waitFor("Pods (9)")
		for range 6 {
			sh.key("H") // a narrower list, a wider panel
		}
		sh.key("tab")
		for range 4 {
			sh.key("]")
		}
		sh.waitFor("level=info", "envoy")
		s.shot("apercu-detail", sh)
	}

	// problems-full: the :problems view, every namespace.
	{
		sh := newSite(t, 110, 17, "", Options{AllNamespaces: true})
		sh.waitFor("Pods (")
		sh.command("problems")
		sh.waitFor("BackoffLimitExceeded", "Volume 93%")
		sh.key("z") // details folded: the list takes the width
		sh.waitFor("REASON")
		s.shot("problems-full", sh)
	}

	// delete-protected: delete the crashing pod on the protected context,
	// its name half typed.
	{
		sh := newSite(t, 118, 34, enginetest.ShowcaseProd, Options{})
		sh.waitFor("Pods (9)", "PROD", "SINCE")
		sh.key("j")
		sh.key("j")
		sh.waitFor("✗ CrashLoopBackOff")
		sh.key("d")
		sh.waitFor("to confirm:")
		sh.typeText(crasher[:9])
		sh.waitFor("› " + crasher[:9])
		lines := s.shot("delete-protected", sh)
		drawer := firstLineWith(t, lines, "Problems (3)", "P focus")
		steps := map[string][]int{
			"1": {0},
			"2": {firstLineWith(t, lines, "▌✗ "+crasher), drawer + 2},
			"3": nil,
			"4": nil,
			"5": {firstLineWith(t, lines, "audited")},
		}
		from := firstLineWith(t, lines, "Delete pod payments/")
		to := firstLineWith(t, lines, "This cannot be undone.")
		for i := from; i <= to; i++ {
			steps["3"] = append(steps["3"], i)
		}
		typed := firstLineWith(t, lines, "to confirm:")
		steps["4"] = []int{typed, typed + 1}
		s.writeJSON("delete-protected.meta.json", map[string]any{"steps": steps})
	}

	// security-tab: findings of the api pod (drawer hidden: the panel
	// takes the whole width of a narrow terminal).
	{
		sh := newSite(t, 96, 20, "", Options{})
		sh.waitFor("Pods (9)")
		sh.hideDrawer()
		sh.key("!")
		sh.waitFor("CRITICAL (1)", "Privileged container", "allowPrivilegeEscalation")
		s.shot("security-tab", sh)
		// trivy-cves: scan the images, then scroll to the vulnerabilities.
		sh.key("i")
		sh.waitFor("Scanned")
		sh.clearToasts()
		sh.waitGone("Scanned")
		sh.scrollUntil("j", func(lines []string) bool {
			at := linesWith(lines, "Image vulnerabilities")
			return len(at) > 0 && at[0] <= 2
		})
		s.shot("trivy-cves", sh)
	}

	// rbac-whocan: who can delete secrets in payments.
	{
		sh := newSite(t, 96, 14, "", Options{})
		sh.waitFor("Pods (9)")
		sh.hideDrawer()
		sh.key(":")
		sh.typeText("who")
		sh.waitFor(": who")
		sh.key("enter")
		sh.waitFor("who can ›")
		sh.typeText("delete secrets payments")
		sh.key("enter")
		sh.waitFor("delete secrets in payments", "ci-deployer")
		s.shot("rbac-whocan", sh)
	}

	// secret-masked: a Secret's data masked, the password revealed.
	{
		sh := newSite(t, 96, 14, "", Options{})
		sh.waitFor("Pods (9)")
		sh.hideDrawer()
		sh.key(":")
		sh.typeText("secrets")
		sh.key("enter")
		sh.waitFor("Secrets (4)", "db-credentials")
		sh.key("tab")
		sh.key("j")
		sh.waitFor("reveal username")
		sh.key("j")
		sh.waitFor("reveal password")
		sh.key("R")
		sh.waitFor("visible for 30s")
		s.shot("secret-masked", sh)
	}

	// cluster-view: the :cluster monitoring view.
	{
		sh := newSite(t, 150, 40, "", Options{})
		sh.waitFor("Pods (9)")
		sh.command("cluster")
		sh.waitFor("collecting since", "Volumes (")
		s.shot("cluster-view", sh)
	}

	// volumes: the cluster view's volume claims, fullest first (drawer
	// hidden to leave room for the table).
	{
		sh := newSite(t, 122, 30, "", Options{})
		sh.waitFor("Pods (9)")
		sh.hideDrawer()
		sh.command("cluster")
		sh.waitFor("collecting since")
		sh.key("tab")
		sh.waitFor("Volumes (", "open claim")
		s.shot("volumes", sh)
	}

	// contexts-palette: the context switcher.
	{
		sh := newSite(t, 110, 26, "", Options{})
		sh.waitFor("Pods (9)")
		sh.key("c")
		sh.waitFor("ci-runners")
		s.shot("contexts-palette", sh)
	}

	// ---- film sequences (160x45) ----

	// palette: Ctrl+K, then ":deploy" letter by letter, then the list.
	{
		sh := newSite(t, 160, 45, "", Options{})
		sh.waitFor("Pods (9)", "SINCE")
		s.filmShot("palette", sh)
		sh.key("ctrl+k")
		sh.waitFor("Command palette")
		s.filmShot("palette", sh)
		typed := ""
		for _, r := range ":deploy" {
			typed += string(r)
			sh.typeText(string(r))
			sh.waitFor("› " + typed)
			s.filmShot("palette", sh)
		}
		sh.key("enter")
		sh.waitFor("Deployments (5)")
		s.filmShot("palette", sh)
	}

	// nav: the selection moves down the pods onto the crashing one.
	{
		sh := newSite(t, 160, 45, "", Options{})
		sh.waitFor("Pods (9)", "SINCE")
		s.filmShot("nav", sh)
		sh.key("j")
		sh.waitFor("pool-a-9xq4m →")
		s.filmShot("nav", sh)
		sh.key("j")
		sh.waitFor("✗ CrashLoopBackOff")
		s.filmShot("nav", sh)
		sh.key("]") // the Events tab says why
		sh.key("]")
		sh.key("]")
		sh.waitFor("BackOff")
		s.filmShot("nav", sh)
	}

	// logs: the crashing pod's logs, then a healthy pod's logs streaming.
	{
		sh := newSite(t, 160, 45, "", Options{})
		sh.waitFor("Pods (9)")
		sh.key("j")
		sh.key("j")
		sh.waitFor("✗ CrashLoopBackOff")
		sh.key("l")
		sh.waitFor("Logs · "+crasher, "panic:")
		s.filmShot("logs", sh)
		sh.key("esc")
		sh.waitGone("Logs · ")
		sh.key("k")
		sh.key("k")
		sh.waitFor("pool-a-7k2pq →")
		sh.key("l")
		sh.waitFor("Logs · api-cd4dcnnpd-2wxh7", "following")
		s.filmShot("logs", sh)
		at := fixedNow()
		paths := []string{"/v1/payments", "/v1/orders/8812", "/v1/refunds", "/healthz", "/v1/payments", "/v1/orders", "/v1/payments", "/metrics", "/v1/refunds", "/v1/payments"}
		for i, p := range paths {
			at = at.Add(700 * time.Millisecond)
			line := fmt.Sprintf(`level=info ts=%s msg="request served" method=POST path=%s status=201 duration=%dms`,
				at.UTC().Format("2006-01-02T15:04:05.000Z"), p, 18+(i*37)%90)
			if i == 6 {
				line = fmt.Sprintf(`level=warn ts=%s msg="slow query" table=payments rows=212 duration=812ms`, at.UTC().Format("2006-01-02T15:04:05.000Z"))
			}
			sh.f.AppendLog(line)
			sh.waitFor(at.UTC().Format("15:04:05.000Z"))
			if i%2 == 1 {
				s.filmShot("logs", sh)
			}
		}
	}

	// restart: rollout restart of the api deployment, preview then done.
	{
		sh := newSite(t, 160, 45, "", Options{})
		sh.waitFor("Pods (9)")
		sh.command("deploy")
		sh.waitFor("Deployments (5)")
		s.filmShot("restart", sh)
		sh.key("r")
		sh.waitFor("Rollout restart deployment payments/api")
		s.filmShot("restart", sh)
		sh.key("y")
		sh.waitFor("Restarted deployment payments/api")
		s.filmShot("restart", sh)
	}

	s.writeJSON("film.json", map[string]any{"sequences": s.film})
	sizes := map[string]map[string]int{}
	for n, wh := range s.sizes {
		sizes[n] = map[string]int{"cols": wh[0], "rows": wh[1]}
	}
	s.writeJSON("frames.json", map[string]any{"bg": "#17181B", "fg": "#E4E4E7", "frames": sizes, "order": s.order})
}
