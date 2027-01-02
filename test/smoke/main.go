// Command smoke drives the real vigie binary in a terminal, plugins included,
// opens every kind, view and tab it can, and reports what looks wrong: a
// crash, an error on screen, a cell or a tab that never loads, a plugin
// column that is missing, too much memory or CPU at rest.
//
//	go run ./test/smoke -context kind-vigie-dev
//
// Vigie runs with --readonly, and only keys that navigate are sent, so it can
// be pointed at any cluster. It needs tmux and kubectl. The screens are kept
// in -out.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
)

type options struct {
	bin, context, out string
	plugins           string
	size              string
	only              string
	workers, tabs     int
	settle            time.Duration
	maxMB, maxCPU     float64
}

func main() {
	var o options
	flag.StringVar(&o.bin, "bin", "bin/vigie", "binary to drive")
	flag.StringVar(&o.context, "context", "", "kubeconfig context (required)")
	flag.StringVar(&o.out, "out", "", "where to keep the screens (default: a temporary directory)")
	flag.StringVar(&o.plugins, "plugins", "", "directory with the sources of the plugins installed, to know what they add")
	flag.StringVar(&o.size, "size", "300x60", "size of the terminal; the columns of the plugins are checked from 280")
	flag.StringVar(&o.only, "only", "", "commands to open, separated by commas (default: all)")
	flag.IntVar(&o.workers, "workers", 4, "instances of vigie at once")
	flag.IntVar(&o.tabs, "tabs", 12, "tabs to open on the first row of each list")
	flag.DurationVar(&o.settle, "settle", 8*time.Second, "how long a screen may take to load")
	flag.Float64Var(&o.maxMB, "max-mb", 0, "memory allowed at rest, in MB (0: not measured; macOS and Linux)")
	flag.Float64Var(&o.maxCPU, "max-cpu", 8, "CPU allowed at rest, in % of a core, with -max-mb")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	n, err := run(ctx, o)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "smoke:", err)
		os.Exit(2)
	}
	if n > 0 {
		os.Exit(1)
	}
}

// target is a screen to open with ":".
type target struct {
	command string
	columns []string // titles of the plugin columns it must show
}

func run(ctx context.Context, o options) (int, error) {
	if o.context == "" {
		return 0, errors.New("-context is required")
	}
	if o.out == "" {
		dir, err := os.MkdirTemp("", "vigie-smoke-")
		if err != nil {
			return 0, err
		}
		o.out = dir
	}
	bin, err := filepath.Abs(o.bin)
	if err != nil {
		return 0, err
	}
	o.bin = bin
	targets, err := findTargets(ctx, o)
	if err != nil {
		return 0, err
	}
	rep := &report{seen: map[string]int{}}
	queue := make(chan target)
	var wg sync.WaitGroup
	for i := range o.workers {
		wg.Go(func() {
			if err := work(ctx, o, i, queue, rep); err != nil {
				rep.add("vigie", err.Error())
			}
			for range queue { // the others still have to be able to send
			}
		})
	}
	for _, t := range targets {
		queue <- t
	}
	close(queue)
	wg.Wait()
	if o.maxMB > 0 {
		if err := atRest(ctx, o, rep); err != nil {
			rep.add("at rest", err.Error())
		}
	}
	rep.print()
	fmt.Printf("%d screens of %d commands, %d problems; screens in %s\n", rep.screens, len(targets), len(rep.problems), o.out)
	return len(rep.problems), nil
}

// findTargets lists the built-in views, those of the plugins, and every kind
// the cluster serves.
func findTargets(ctx context.Context, o options) ([]target, error) {
	columns := map[string][]string{} // by kind
	var views []string
	var files []string
	if o.plugins != "" {
		var err error
		if files, err = filepath.Glob(filepath.Join(o.plugins, "*", "vigie-plugin.yaml")); err != nil {
			return nil, err
		}
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		m, err := manifest.Parse(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		for _, c := range m.Contributes.Columns {
			if !c.Wide {
				columns[c.Kind] = append(columns[c.Kind], c.Title)
			}
		}
		for _, v := range m.Contributes.Views {
			views = append(views, v.Alias)
		}
	}
	out, err := exec.CommandContext(ctx, "kubectl", "--context", o.context, "api-resources", "--verbs=list,watch", "-o", "name").Output() //nolint:gosec // a test tool
	if err != nil {
		return nil, fmt.Errorf("kubectl api-resources: %w", err)
	}
	var ts []target
	for _, v := range append([]string{"cluster", "problems", "apps", "timeline", "flow", "sec", "can", "who", "pf", "audit", "plugins", "find"}, views...) {
		ts = append(ts, target{command: v})
	}
	for _, k := range strings.Fields(string(out)) {
		if k == "events.events.k8s.io" {
			continue // the same objects as events
		}
		ts = append(ts, target{command: k, columns: columns[k]})
	}
	if o.only != "" {
		only := strings.Split(o.only, ",")
		ts = slices.DeleteFunc(ts, func(t target) bool { return !slices.Contains(only, t.command) })
	}
	return ts, nil
}

// report collects the problems, once each.
type report struct {
	mu       sync.Mutex
	screens  int
	problems []string
	seen     map[string]int
}

func (r *report) add(where, what string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen[what]++
	if r.seen[what] > 1 {
		return
	}
	r.problems = append(r.problems, where+": "+what)
}

func (r *report) print() {
	for _, p := range r.problems {
		_, what, _ := strings.Cut(p, ": ")
		if n := r.seen[what]; n > 1 {
			p += fmt.Sprintf(" (and %d more)", n-1)
		}
		fmt.Println("✗", p)
	}
}

// screen is a vigie in a terminal of its own.
type screen struct {
	ctx    context.Context //nolint:containedctx // of the program
	o      options
	socket string
	state  string
}

func start(ctx context.Context, o options, name string) (*screen, error) {
	s := &screen{ctx: ctx, o: o, socket: fmt.Sprintf("smoke-%d-%s", os.Getpid(), name), state: filepath.Join(o.out, "state-"+name)}
	w, h, _ := strings.Cut(o.size, "x")
	if err := os.MkdirAll(s.state, 0o700); err != nil {
		return nil, err
	}
	command := fmt.Sprintf("exec env TERM=xterm-256color XDG_STATE_HOME='%s' '%s' --context '%s' -A --readonly 2>'%s/stderr'", s.state, o.bin, o.context, s.state)
	if out, err := s.tmux("-f", "/dev/null", "new-session", "-d", "-s", "v", "-x", w, "-y", h, command); err != nil {
		return nil, fmt.Errorf("tmux: %w: %s", err, out)
	}
	return s, nil
}

func (s *screen) tmux(args ...string) (string, error) {
	out, err := exec.CommandContext(s.ctx, "tmux", append([]string{"-L", s.socket}, args...)...).CombinedOutput() //nolint:gosec // a test tool
	return string(out), err
}

func (s *screen) close() { _, _ = s.tmux("kill-server") }

func (s *screen) keys(ks ...string) { _, _ = s.tmux(append([]string{"send-keys"}, ks...)...) }

// frame is what the terminal shows. ok is false when vigie is gone.
func (s *screen) frame() (string, bool) {
	out, err := s.tmux("capture-pane", "-p")
	return strings.TrimRight(out, "\n"), err == nil
}

// loading is what screens show while they wait for something.
var loading = regexp.MustCompile(`(?i)loading|reading…|reading the cluster|asking the registry|fetching|connecting|computing|[\x{2801}-\x{28ff}] `)

// rested waits for the screen to be loaded and still.
func (s *screen) rested() (frame string, took time.Duration, ok bool) {
	begin := time.Now()
	last := ""
	for {
		f, alive := s.frame()
		if !alive {
			return last, time.Since(begin), false
		}
		if f == last && f != "" && !loading.MatchString(f) {
			return f, time.Since(begin), true
		}
		if time.Since(begin) > s.o.settle {
			return f, time.Since(begin), true
		}
		last = f
		time.Sleep(200 * time.Millisecond)
	}
}

func work(ctx context.Context, o options, i int, queue <-chan target, rep *report) error {
	s, err := start(ctx, o, strconv.Itoa(i))
	if err != nil {
		return err
	}
	defer s.close()
	time.Sleep(3 * time.Second)
	if _, _, ok := s.rested(); !ok {
		return errors.New("stopped at the start: " + s.stderr())
	}
	for t := range queue {
		if s.visit(t, rep) {
			continue
		}
		rep.add(":"+t.command, "vigie stopped: "+s.stderr())
		s.close()
		if s, err = start(ctx, o, fmt.Sprintf("%d-after-%s", i, t.command)); err != nil {
			return err
		}
		defer s.close()
		time.Sleep(3 * time.Second)
	}
	s.logs(rep)
	return nil
}

func (s *screen) stderr() string {
	b, _ := os.ReadFile(filepath.Join(s.state, "stderr"))
	return string(b[:min(len(b), 600)])
}

// visit opens a target and the tabs of its first row.
func (s *screen) visit(t target, rep *report) bool {
	for range 2 { // apart from the next key, which would be read as alt+key
		s.keys("Escape")
		time.Sleep(150 * time.Millisecond)
	}
	s.keys(":")
	time.Sleep(200 * time.Millisecond)
	s.keys("-l", t.command)
	time.Sleep(300 * time.Millisecond)
	if f, _ := s.frame(); strings.Contains(f, "No matching command") {
		s.keep(rep, t.command, "palette", f)
		rep.add(":"+t.command, "no matching command "+t.command)
		return true
	}
	s.keys("Enter")
	time.Sleep(400 * time.Millisecond)
	f, took, ok := s.rested()
	s.keep(rep, t.command, "", f)
	if !ok {
		return false
	}
	s.check(rep, ":"+t.command, f, took)
	if s.wide() && !strings.Contains(f, "No ") {
		for _, c := range t.columns {
			if !strings.Contains(strings.ToUpper(f), strings.ToUpper(c)) {
				rep.add(":"+t.command, "plugin column "+c+" is not shown")
			}
		}
	}
	seen := []string{body(f)}
	for i := range s.o.tabs {
		s.keys("]")
		time.Sleep(200 * time.Millisecond)
		f, took, ok = s.rested()
		if !ok {
			return false
		}
		if slices.Contains(seen, body(f)) {
			break
		}
		seen = append(seen, body(f))
		s.keep(rep, t.command, strconv.Itoa(i+1), f)
		s.check(rep, fmt.Sprintf(":%s tab %d", t.command, i+1), f, took)
	}
	return true
}

// wide tells that no column may be left out for want of space.
func (s *screen) wide() bool {
	w, _, _ := strings.Cut(s.o.size, "x")
	n, _ := strconv.Atoi(w)
	return n >= 280
}

// body is a screen without what changes by itself.
var digits = regexp.MustCompile(`\d+`)

// waits is what a screen may show for long on purpose: the first figures of
// the cluster take 15 seconds.
const waits = "Collecting CPU and memory"

func body(f string) string { return digits.ReplaceAllString(f, "0") }

func (s *screen) keep(rep *report, command, tab, f string) {
	rep.mu.Lock()
	rep.screens++
	rep.mu.Unlock()
	name := strings.ReplaceAll(command, "/", "_")
	if tab != "" {
		name += "-" + tab
	}
	_ = os.WriteFile(filepath.Join(s.o.out, name+".txt"), []byte(f+"\n"), 0o600)
}

// wrong is what Vigie or a plugin says when it fails, or shows when it
// formats something badly. Logs, events and manifests hold any text: words
// such as "timeout" alone tell nothing.
var wrong = regexp.MustCompile(`did not answer|Press r to try again|✗ (Timeout|Error)|✗ Cannot |plugin \S+ (stopped|crashed|is stopped)|InternalError|%!\w?\(|\bNaN\b|0001-01-01`)

// unknownCell is a "?" alone in its column.
var unknownCell = regexp.MustCompile(`\s{2}\?(\s{2}|$)`)

func (s *screen) check(rep *report, where, f string, took time.Duration) {
	lines := strings.Split(f, "\n")
	if !strings.Contains(lines[0], "vigie") {
		rep.add(where, "the header is not on the first line: "+lines[0])
	}
	if m := loading.FindString(f); m != "" && took >= s.o.settle && !strings.Contains(f, waits) {
		rep.add(where, fmt.Sprintf("still loading after %s (%q)", s.o.settle, m))
	}
	for _, l := range lines[:len(lines)-1] { // the last one has "? help"
		if m := wrong.FindString(l); m != "" {
			rep.add(where, "shows "+strings.Join(strings.Fields(l), " "))
		}
		if unknownCell.MatchString(l) {
			rep.add(where, "a cell is \"?\": "+strings.Join(strings.Fields(l), " "))
		}
	}
}

// logs reports the errors in the log of vigie, and what it wrote on stderr.
func (s *screen) logs(rep *report) {
	if e := s.stderr(); e != "" {
		rep.add("stderr", e)
	}
	_ = filepath.WalkDir(s.state, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".log") {
			return nil //nolint:nilerr // what can be read is enough
		}
		data, err := os.ReadFile(path) //nolint:gosec // written by vigie, in our own directory
		if err != nil {
			return nil //nolint:nilerr // same
		}
		for l := range bytes.Lines(data) {
			line := strings.TrimSpace(string(l))
			if strings.Contains(line, "level=ERROR") || strings.Contains(line, "level=WARN") && strings.Contains(line, "plugin") && !strings.Contains(line, "development build") {
				_, msg, _ := strings.Cut(line, "level=")
				rep.add("log", msg)
			}
		}
		return nil
	})
}

// atRest measures vigie on its first screen, once the plugins have run.
func atRest(ctx context.Context, o options, rep *report) error {
	s, err := start(ctx, o, "rest")
	if err != nil {
		return err
	}
	defer s.close()
	out, err := s.tmux("display-message", "-p", "#{pane_pid}")
	if err != nil {
		return err
	}
	pid := strings.TrimSpace(out)
	time.Sleep(30 * time.Second)
	before, err := cpuTime(ctx, pid)
	if err != nil {
		return err
	}
	const window = 40 * time.Second
	var mbs []float64
	for begin := time.Now(); time.Since(begin) < window; time.Sleep(3 * time.Second) {
		mb, err := memory(ctx, pid)
		if err != nil {
			return err
		}
		mbs = append(mbs, mb)
	}
	after, err := cpuTime(ctx, pid)
	if err != nil {
		return err
	}
	slices.Sort(mbs)
	median, cpu := mbs[len(mbs)/2], 100*(after-before).Seconds()/window.Seconds()
	fmt.Printf("at rest: %.0f MB (most: %.0f MB), %.1f %% of a core\n", median, mbs[len(mbs)-1], cpu)
	if median > o.maxMB {
		rep.add("at rest", fmt.Sprintf("%.0f MB, over %.0f", median, o.maxMB))
	}
	if cpu > o.maxCPU {
		rep.add("at rest", fmt.Sprintf("%.1f %% of a core, over %.0f", cpu, o.maxCPU))
	}
	return nil
}

var footprintRE = regexp.MustCompile(`Footprint: (\d+) (KB|MB|GB)`)

// memory is the physical footprint, which leaves out the pages given back:
// ps counts them on macOS.
func memory(ctx context.Context, pid string) (float64, error) {
	if data, err := os.ReadFile("/proc/" + pid + "/smaps_rollup"); err == nil {
		for l := range strings.Lines(string(data)) {
			if rest, ok := strings.CutPrefix(l, "Pss_Anon:"); ok {
				kb, err := strconv.ParseFloat(strings.Fields(rest)[0], 64)
				return kb / 1024, err
			}
		}
	}
	out, err := exec.CommandContext(ctx, "footprint", pid).Output() //nolint:gosec // a test tool
	if err != nil {
		return 0, fmt.Errorf("footprint: %w", err)
	}
	m := footprintRE.FindSubmatch(out)
	if m == nil {
		return 0, errors.New("footprint: no figure")
	}
	n, err := strconv.ParseFloat(string(m[1]), 64)
	return n * map[string]float64{"KB": 1.0 / 1024, "MB": 1, "GB": 1024}[string(m[2])], err
}

// cpuTime reads "[[dd-]hh:]mm:ss.cc" of ps.
func cpuTime(ctx context.Context, pid string) (time.Duration, error) {
	out, err := exec.CommandContext(ctx, "ps", "-o", "time=", "-p", pid).Output() //nolint:gosec // a test tool
	if err != nil {
		return 0, fmt.Errorf("ps: %w", err)
	}
	total := 0.0
	for _, part := range strings.FieldsFunc(strings.TrimSpace(string(out)), func(r rune) bool { return r == ':' || r == '-' }) {
		n, err := strconv.ParseFloat(part, 64)
		if err != nil {
			return 0, err
		}
		total = total*60 + n
	}
	return time.Duration(total * float64(time.Second)), nil
}
