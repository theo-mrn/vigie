package logs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

var t0 = time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

// fakePods is a scripted PodLister.
type fakePods struct {
	mu     sync.Mutex
	pods   []*corev1.Pod
	synced bool
	err    error
	ch     chan struct{}
	closed bool
}

func newFakePods(pods ...*corev1.Pod) *fakePods {
	return &fakePods{pods: pods, synced: true, ch: make(chan struct{}, 1)}
}

func (f *fakePods) Pods(ns string) ([]*corev1.Pod, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*corev1.Pod
	for _, p := range f.pods {
		if ns == "" || p.Namespace == ns {
			out = append(out, p)
		}
	}
	return out, f.synced, f.err
}

func (f *fakePods) Watch(string) (<-chan struct{}, func()) {
	return f.ch, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if !f.closed {
			f.closed = true
			close(f.ch)
		}
	}
}

// update replaces the pods and notifies the watcher.
func (f *fakePods) update(fn func(pods []*corev1.Pod) []*corev1.Pod) {
	f.mu.Lock()
	f.pods = fn(f.pods)
	closed := f.closed
	f.mu.Unlock()
	if !closed {
		select {
		case f.ch <- struct{}{}:
		default:
		}
	}
}

func pod(name string, labels map[string]string, containers ...string) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ns", Name: name, UID: types.UID("uid-" + name), Labels: labels, ResourceVersion: "1",
			CreationTimestamp: metav1.NewTime(t0.Add(-time.Hour)),
		},
		Spec:   corev1.PodSpec{RestartPolicy: corev1.RestartPolicyAlways},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	for _, c := range containers {
		p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: c})
	}
	return p
}

// call is one recorded OpenLogs call.
type call struct {
	pod  string
	opts corev1.PodLogOptions
}

// conn scripts the answer to one OpenLogs call.
type conn struct {
	err  error
	body string
	// open keeps the stream open after body (follow) until the test writes
	// more with feed or the stream is closed.
	open bool
}

// fakeOpener answers OpenLogs from per-"pod/container" scripts. When a
// script is exhausted the stream stays open with no data.
type fakeOpener struct {
	mu      sync.Mutex
	scripts map[string][]conn
	calls   []call
	writers map[string]*io.PipeWriter
}

func newFakeOpener() *fakeOpener {
	return &fakeOpener{scripts: map[string][]conn{}, writers: map[string]*io.PipeWriter{}}
}

func (f *fakeOpener) script(key string, conns ...conn) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scripts[key] = append(f.scripts[key], conns...)
}

func (f *fakeOpener) OpenLogs(ctx context.Context, ns, pod string, opts *corev1.PodLogOptions) (io.ReadCloser, error) {
	key := pod + "/" + opts.Container
	f.mu.Lock()
	f.calls = append(f.calls, call{pod: pod, opts: *opts})
	c := conn{open: true}
	if s := f.scripts[key]; len(s) > 0 {
		c, f.scripts[key] = s[0], s[1:]
	}
	f.mu.Unlock()
	if c.err != nil {
		return nil, c.err
	}
	if !c.open {
		return io.NopCloser(strings.NewReader(c.body)), nil
	}
	pr, pw := io.Pipe()
	f.mu.Lock()
	f.writers[key] = pw
	f.mu.Unlock()
	go func() {
		if c.body != "" {
			_, _ = pw.Write([]byte(c.body))
		}
	}()
	return pr, nil
}

// feed writes to the open stream of a container.
func (f *fakeOpener) feed(t *testing.T, key, data string) {
	t.Helper()
	waitFor(t, "stream "+key+" open", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.writers[key] != nil
	})
	f.mu.Lock()
	w := f.writers[key]
	f.mu.Unlock()
	if _, err := w.Write([]byte(data)); err != nil {
		t.Fatalf("feed %s: %v", key, err)
	}
}

// eof ends the open stream of a container.
func (f *fakeOpener) eof(key string) {
	f.mu.Lock()
	w := f.writers[key]
	delete(f.writers, key)
	f.mu.Unlock()
	if w != nil {
		_ = w.Close()
	}
}

func (f *fakeOpener) callsFor(pod, container string) []corev1.PodLogOptions {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []corev1.PodLogOptions
	for _, c := range f.calls {
		if c.pod == pod && c.opts.Container == container {
			out = append(out, c.opts)
		}
	}
	return out
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func ts(sec int) string { return t0.Add(time.Duration(sec) * time.Second).Format(time.RFC3339Nano) }

func start(t *testing.T, pods *fakePods, op *fakeOpener, mutate func(*Options), targets ...Target) *Streamer {
	t.Helper()
	opts := Options{
		Targets: targets, Pods: pods, Opener: op,
		Backoff: Backoff{Initial: 2 * time.Millisecond, Max: 10 * time.Millisecond, Attempts: 3},
		Now:     func() time.Time { return t0 },
	}
	if mutate != nil {
		mutate(&opts)
	}
	s, err := Start(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// collect reads every line of the stream so far.
func collect(s *Streamer) []Line {
	lines, _, _ := s.Since(0)
	return lines
}

func waitLine(t *testing.T, s *Streamer, pred func(Line) bool) Line {
	t.Helper()
	var found Line
	waitFor(t, "line", func() bool {
		for _, l := range collect(s) {
			if pred(l) {
				found = l
				return true
			}
		}
		return false
	})
	return found
}

func hasText(text string) func(Line) bool {
	return func(l Line) bool { return l.Text == text }
}

func containsText(text string) func(Line) bool {
	return func(l Line) bool { return strings.Contains(l.Text, text) }
}

func waitState(t *testing.T, s *Streamer, podName, container string, want SourceState) Source {
	t.Helper()
	var got Source
	waitFor(t, fmt.Sprintf("%s/%s state %d", podName, container, want), func() bool {
		for _, src := range s.Sources() {
			if src.Pod == podName && src.Container == container && src.State == want {
				got = src
				return true
			}
		}
		return false
	})
	return got
}

func podTarget(name, container string) Target {
	return Target{Namespace: "ns", Pod: name, Container: container, Name: "pod/" + name}
}

func TestStartValidation(t *testing.T) {
	pods, op := newFakePods(), newFakeOpener()
	for _, opts := range []Options{
		{Opener: op, Targets: []Target{podTarget("a", "")}},
		{Pods: pods, Targets: []Target{podTarget("a", "")}},
		{Pods: pods, Opener: op},
		{Pods: pods, Opener: op, Targets: []Target{{Namespace: "ns"}}},
	} {
		if _, err := Start(context.Background(), opts); err == nil {
			t.Errorf("Start(%+v) succeeded", opts)
		}
	}
}

func TestStreamAllContainers(t *testing.T) {
	p := pod("web", nil, "app", "sidecar")
	p.Spec.InitContainers = []corev1.Container{{Name: "init"}}
	p.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debug"}}}
	pods, op := newFakePods(p), newFakeOpener()
	op.script("web/app", conn{open: true, body: ts(1) + " \x1b[32mhello\x1b[0m\n" + ts(2) + " world\n"})
	op.script("web/init", conn{body: ts(0) + " init done\n"})
	s := start(t, pods, op, nil, podTarget("web", ""))

	l := waitLine(t, s, hasText("hello"))
	if l.Pod != "web" || l.Container != "app" || !l.Time.Equal(t0.Add(time.Second)) || l.System || l.Seq == 0 {
		t.Fatalf("line = %+v", l)
	}
	waitLine(t, s, hasText("world"))
	waitLine(t, s, hasText("init done"))
	op.feed(t, "web/sidecar", "plain line without timestamp\n")
	sl := waitLine(t, s, hasText("plain line without timestamp"))
	if !sl.Time.IsZero() {
		t.Fatalf("time = %v", sl.Time)
	}

	srcs := s.Sources()
	if len(srcs) != 4 {
		t.Fatalf("sources = %+v", srcs)
	}
	names := map[string]int{}
	for i, src := range srcs {
		if src.Index != i {
			t.Fatalf("index %d = %+v", i, src)
		}
		if src.Namespace == "" || src.Pod != "web" {
			t.Fatalf("source %d has no namespace/pod: %+v", i, src)
		}
		names[src.Container] = src.Index
	}
	for _, c := range []string{"init", "app", "sidecar", "debug"} {
		if _, ok := names[c]; !ok {
			t.Fatalf("missing source %s in %+v", c, srcs)
		}
	}
	if l.Source != names["app"] || sl.Source != names["sidecar"] {
		t.Fatalf("source indexes: %d %d vs %v", l.Source, sl.Source, names)
	}
	waitState(t, s, "web", "app", SourceStreaming)

	calls := op.callsFor("web", "app")
	o := calls[0]
	if !o.Follow || !o.Timestamps || o.Previous || o.TailLines == nil || *o.TailLines != DefaultTailLines || o.SinceSeconds != nil || o.SinceTime != nil {
		t.Fatalf("options = %+v", o)
	}
	// Arrival order is kept within a source.
	var app []string
	for _, l := range collect(s) {
		if l.Container == "app" {
			app = append(app, l.Text)
		}
	}
	if !slices.Equal(app, []string{"hello", "world"}) {
		t.Fatalf("app lines = %q", app)
	}
}

func TestStreamOptions(t *testing.T) {
	pods, op := newFakePods(pod("web", nil, "app")), newFakeOpener()
	start(t, pods, op, func(o *Options) { o.TailLines = 50; o.Since = 90*time.Second + time.Millisecond }, podTarget("web", "app"))
	waitFor(t, "call", func() bool { return len(op.callsFor("web", "app")) > 0 })
	o := op.callsFor("web", "app")[0]
	if *o.TailLines != 50 || *o.SinceSeconds != 91 {
		t.Fatalf("options = %+v", o)
	}

	pods2, op2 := newFakePods(pod("web", nil, "app")), newFakeOpener()
	start(t, pods2, op2, func(o *Options) { o.TailLines = -1 }, podTarget("web", "app"))
	waitFor(t, "call", func() bool { return len(op2.callsFor("web", "app")) > 0 })
	if o := op2.callsFor("web", "app")[0]; o.TailLines != nil {
		t.Fatalf("tail -1 = %+v", o)
	}
}

func TestStreamReconnectWithoutDuplicates(t *testing.T) {
	pods, op := newFakePods(pod("web", nil, "app")), newFakeOpener()
	op.script("web/app",
		conn{body: ts(1) + " one\n" + ts(2) + " two\n"},               // container restarts: EOF
		conn{open: true, body: ts(2) + " two\n" + ts(3) + " three\n"}, // replay of the same second
	)
	s := start(t, pods, op, nil, podTarget("web", "app"))
	waitLine(t, s, hasText("three"))
	var got []string
	for _, l := range collect(s) {
		got = append(got, l.Text)
	}
	if !slices.Equal(got, []string{"one", "two", "three"}) {
		t.Fatalf("lines = %q", got)
	}
	calls := op.callsFor("web", "app")
	if len(calls) < 2 {
		t.Fatalf("calls = %d", len(calls))
	}
	re := calls[1]
	if re.SinceTime == nil || !re.SinceTime.Time.Equal(t0.Add(2*time.Second)) || re.TailLines != nil || !re.Follow || !re.Timestamps {
		t.Fatalf("reconnect options = %+v", re)
	}
	waitState(t, s, "web", "app", SourceStreaming)
}

func TestStreamEOFReconnects(t *testing.T) {
	pods, op := newFakePods(pod("web", nil, "app")), newFakeOpener()
	s := start(t, pods, op, nil, podTarget("web", "app"))
	op.feed(t, "web/app", ts(5)+" before\n")
	waitLine(t, s, hasText("before"))
	op.eof("web/app") // API server closed the stream; the container still runs
	waitFor(t, "reconnect", func() bool { return len(op.callsFor("web", "app")) == 2 })
	re := op.callsFor("web", "app")[1]
	if re.SinceTime == nil || !re.SinceTime.Time.Equal(t0.Add(5*time.Second)) {
		t.Fatalf("reconnect options = %+v", re)
	}
	op.feed(t, "web/app", ts(6)+" after\n")
	waitLine(t, s, hasText("after"))
}

func TestStreamContainerTerminated(t *testing.T) {
	p := pod("job-x", nil, "work")
	p.Spec.RestartPolicy = corev1.RestartPolicyNever
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "work", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}}}
	pods, op := newFakePods(p), newFakeOpener()
	op.script("job-x/work", conn{body: ts(1) + " done\n"})
	s := start(t, pods, op, nil, podTarget("job-x", ""))
	src := waitState(t, s, "job-x", "work", SourceEnded)
	if src.Err != "container terminated" {
		t.Fatalf("source = %+v", src)
	}
	l := waitLine(t, s, containsText("container terminated"))
	if !l.System || l.Source != src.Index {
		t.Fatalf("line = %+v", l)
	}
	if n := len(op.callsFor("job-x", "work")); n != 1 {
		t.Fatalf("calls = %d, want no reconnect", n)
	}
}

func TestContainerDone(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	term := func(code int32) corev1.ContainerState {
		return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code}}
	}
	mk := func(policy corev1.RestartPolicy, phase corev1.PodPhase) *corev1.Pod {
		p := pod("p", nil, "main")
		p.Spec.RestartPolicy, p.Status.Phase = policy, phase
		p.Spec.InitContainers = []corev1.Container{{Name: "init"}, {Name: "side", RestartPolicy: &always}}
		return p
	}
	tests := []struct {
		name      string
		pod       *corev1.Pod
		container string
		want      bool
	}{
		{"nil pod", nil, "main", false},
		{"succeeded pod", mk(corev1.RestartPolicyAlways, corev1.PodSucceeded), "main", true},
		{"running", mk(corev1.RestartPolicyAlways, corev1.PodRunning), "main", false},
		{"always restarts", func() *corev1.Pod {
			p := mk(corev1.RestartPolicyAlways, corev1.PodRunning)
			p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", State: term(1)}}
			return p
		}(), "main", false},
		{"never restarts", func() *corev1.Pod {
			p := mk(corev1.RestartPolicyNever, corev1.PodRunning)
			p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", State: term(1)}}
			return p
		}(), "main", true},
		{"on failure exit 1", func() *corev1.Pod {
			p := mk(corev1.RestartPolicyOnFailure, corev1.PodRunning)
			p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", State: term(1)}}
			return p
		}(), "main", false},
		{"init done", func() *corev1.Pod {
			p := mk(corev1.RestartPolicyAlways, corev1.PodRunning)
			p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "init", State: term(0)}, {Name: "side", State: term(0)}}
			return p
		}(), "init", true},
		{"sidecar restarts", func() *corev1.Pod {
			p := mk(corev1.RestartPolicyAlways, corev1.PodRunning)
			p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "side", State: term(0)}}
			return p
		}(), "side", false},
		{"ephemeral", func() *corev1.Pod {
			p := mk(corev1.RestartPolicyAlways, corev1.PodRunning)
			p.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{{Name: "dbg", State: term(0)}}
			return p
		}(), "dbg", true},
	}
	for _, tt := range tests {
		if got := containerDone(tt.pod, tt.container); got != tt.want {
			t.Errorf("%s: containerDone = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestStreamPermanentErrors(t *testing.T) {
	pods := newFakePods(pod("web", nil, "app", "db"))
	op := newFakeOpener()
	op.script("web/app", conn{err: apierrors.NewForbidden(schema.GroupResource{Resource: "pods/log"}, "web", errors.New("denied"))})
	op.script("web/db", conn{err: apierrors.NewBadRequest(`previous terminated container "db" in pod "web" not found`)})
	s := start(t, pods, op, func(o *Options) { o.Previous = true }, podTarget("web", ""))
	app := waitState(t, s, "web", "app", SourceError)
	if !strings.Contains(app.Err, "forbidden") {
		t.Fatalf("app = %+v", app)
	}
	db := waitState(t, s, "web", "db", SourceError)
	if !strings.Contains(db.Err, "previous terminated container") {
		t.Fatalf("db = %+v", db)
	}
	l := waitLine(t, s, containsText("previous terminated container"))
	if !l.System || l.Container != "db" {
		t.Fatalf("line = %+v", l)
	}
	if o := op.callsFor("web", "db")[0]; !o.Previous {
		t.Fatalf("options = %+v", o)
	}
	time.Sleep(20 * time.Millisecond)
	if n := len(op.callsFor("web", "app")); n != 1 {
		t.Fatalf("forbidden retried %d times", n)
	}
}

func TestStreamPreviousEnds(t *testing.T) {
	pods, op := newFakePods(pod("crasher", nil, "c")), newFakeOpener()
	op.script("crasher/c", conn{body: ts(1) + " starting\n" + ts(6) + " boom\n"})
	s := start(t, pods, op, func(o *Options) { o.Previous = true }, podTarget("crasher", "c"))
	waitLine(t, s, hasText("boom"))
	waitState(t, s, "crasher", "c", SourceEnded)
	if n := len(op.callsFor("crasher", "c")); n != 1 {
		t.Fatalf("calls = %d", n)
	}
}

// During a crash loop's back-off recent kubelets keep the current instance
// terminated: it is the crashed one, read without Previous.
func TestStreamPreviousOfTerminatedContainer(t *testing.T) {
	p := pod("crasher", nil, "c")
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "c", RestartCount: 5,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}},
	}}
	pods, op := newFakePods(p), newFakeOpener()
	op.script("crasher/c", conn{body: ts(1) + " starting\n" + ts(6) + " boom\n"})
	s := start(t, pods, op, func(o *Options) { o.Previous = true }, podTarget("crasher", "c"))
	waitLine(t, s, hasText("boom"))
	waitState(t, s, "crasher", "c", SourceEnded)
	if o := op.callsFor("crasher", "c")[0]; o.Previous {
		t.Fatal("asked the instance before the terminated one")
	}
}

// The kubelet answers 200 with an error text while the previous instance's
// log file is gone: retried, never shown as a log line.
func TestStreamPreviousLogGoneRetries(t *testing.T) {
	pods, op := newFakePods(pod("crasher", nil, "c")), newFakeOpener()
	gone := conn{body: "unable to retrieve container logs for containerd://0123abcd\n"}
	op.script("crasher/c", gone, gone, conn{body: ts(1) + " starting\n" + ts(6) + " boom\n"})
	s := start(t, pods, op, func(o *Options) { o.Previous = true }, podTarget("crasher", "c"))
	waitLine(t, s, hasText("boom"))
	waitState(t, s, "crasher", "c", SourceEnded)
	lines, _, _ := s.Since(0)
	for _, l := range lines {
		if strings.Contains(l.Text, "unable to retrieve") {
			t.Fatalf("kubelet error shown as a log line: %q", l.Text)
		}
	}
	if n := len(op.callsFor("crasher", "c")); n != 3 {
		t.Fatalf("calls = %d, want 3", n)
	}
}

func TestStreamWaitingThenStarts(t *testing.T) {
	pods, op := newFakePods(pod("web", nil, "app")), newFakeOpener()
	waiting := apierrors.NewBadRequest(`container "app" in pod "web" is waiting to start: ContainerCreating`)
	op.script("web/app", conn{err: waiting}, conn{err: waiting}, conn{err: waiting}, conn{err: waiting},
		conn{open: true, body: ts(1) + " up\n"})
	s := start(t, pods, op, nil, podTarget("web", "app"))
	waitLine(t, s, hasText("up"))
	// Waiting does not count as failures (Attempts = 3).
	if st := waitState(t, s, "web", "app", SourceStreaming); st.Err != "" {
		t.Fatalf("source = %+v", st)
	}
}

func TestStreamWaitingShowsReasonAndPodChangeKicks(t *testing.T) {
	pods, op := newFakePods(pod("web", nil, "app")), newFakeOpener()
	waiting := apierrors.NewBadRequest(`container "app" in pod "web" is waiting to start: PodInitializing`)
	op.script("web/app", conn{err: waiting})
	s := start(t, pods, op, func(o *Options) { o.Backoff = Backoff{Initial: time.Hour, Max: time.Hour, Attempts: 3} }, podTarget("web", "app"))
	waitFor(t, "waiting reason", func() bool {
		for _, src := range s.Sources() {
			if src.State == SourceConnecting && strings.Contains(src.Err, "PodInitializing") {
				return true
			}
		}
		return false
	})
	// The pod changes (container started): the source retries at once.
	pods.update(func(ps []*corev1.Pod) []*corev1.Pod {
		p := ps[0].DeepCopy()
		p.ResourceVersion = "2"
		return []*corev1.Pod{p}
	})
	waitState(t, s, "web", "app", SourceStreaming)
}

func TestStreamTransientGivesUp(t *testing.T) {
	pods, op := newFakePods(pod("web", nil, "app")), newFakeOpener()
	netErr := errors.New("dial tcp: connection refused")
	op.script("web/app", conn{err: netErr}, conn{err: netErr}, conn{err: netErr})
	s := start(t, pods, op, nil, podTarget("web", "app"))
	src := waitState(t, s, "web", "app", SourceError)
	if !strings.Contains(src.Err, "giving up after 3 attempts") {
		t.Fatalf("source = %+v", src)
	}
	waitLine(t, s, containsText("retrying"))
}

func TestStreamTransientRecovers(t *testing.T) {
	pods, op := newFakePods(pod("web", nil, "app")), newFakeOpener()
	netErr := apierrors.NewInternalError(errors.New("kubelet unreachable"))
	op.script("web/app", conn{err: netErr}, conn{err: netErr}, conn{open: true, body: ts(1) + " ok\n"})
	s := start(t, pods, op, nil, podTarget("web", "app"))
	waitLine(t, s, hasText("ok"))
	waitState(t, s, "web", "app", SourceStreaming)
}

func TestFollowSelectorPods(t *testing.T) {
	api := map[string]string{"app": "api"}
	pods := newFakePods(pod("api-1", api, "api"), pod("other", map[string]string{"app": "x"}, "x"))
	op := newFakeOpener()
	op.script("api-1/api", conn{open: true, body: ts(1) + " from 1\n"})
	target := Target{Namespace: "ns", Name: "deploy/api", Match: func(p *corev1.Pod) bool { return p.Labels["app"] == "api" }}
	s := start(t, pods, op, nil, target)
	waitLine(t, s, hasText("from 1"))

	// A new pod is created: it is followed from its creation.
	p2 := pod("api-2", api, "api")
	p2.CreationTimestamp = metav1.NewTime(t0.Add(time.Minute))
	op.script("api-2/api", conn{open: true, body: ts(61) + " from 2\n"})
	pods.update(func(ps []*corev1.Pod) []*corev1.Pod { return append(ps, p2) })
	l2 := waitLine(t, s, hasText("from 2"))
	o := op.callsFor("api-2", "api")[0]
	if o.SinceTime == nil || !o.SinceTime.Time.Equal(p2.CreationTimestamp.Time) || o.TailLines != nil {
		t.Fatalf("new pod options = %+v", o)
	}

	// api-1 is deleted: its source ends with a system line.
	pods.update(func(ps []*corev1.Pod) []*corev1.Pod {
		return slices.DeleteFunc(ps, func(p *corev1.Pod) bool { return p.Name == "api-1" })
	})
	src := waitState(t, s, "api-1", "api", SourceEnded)
	if src.Err != "pod deleted" {
		t.Fatalf("source = %+v", src)
	}
	sys := waitLine(t, s, containsText("api-1: pod deleted"))
	if !sys.System {
		t.Fatalf("line = %+v", sys)
	}

	// Stable indexes; "other" never streamed.
	for _, src := range s.Sources() {
		if src.Pod == "other" {
			t.Fatalf("unselected pod streamed: %+v", src)
		}
	}
	if l2.Source != 1 || len(s.Sources()) != 2 {
		t.Fatalf("sources = %+v (line source %d)", s.Sources(), l2.Source)
	}
	if n := len(op.callsFor("other", "x")); n != 0 {
		t.Fatalf("other opened %d times", n)
	}
}

func TestFollowNoPodsYet(t *testing.T) {
	pods, op := newFakePods(), newFakeOpener()
	target := Target{Namespace: "ns", Name: "deploy/api", Match: func(p *corev1.Pod) bool { return p.Labels["app"] == "api" }}
	s := start(t, pods, op, nil, target)
	l := waitLine(t, s, containsText("deploy/api: no pod matches yet"))
	if !l.System || l.Source != NoSource {
		t.Fatalf("line = %+v", l)
	}
	p := pod("api-1", map[string]string{"app": "api"}, "api")
	op.script("api-1/api", conn{open: true, body: ts(1) + " hi\n"})
	pods.update(func(ps []*corev1.Pod) []*corev1.Pod { return append(ps, p) })
	waitLine(t, s, hasText("hi"))
}

func TestPodRecreatedSameName(t *testing.T) {
	pods, op := newFakePods(pod("db-0", nil, "db")), newFakeOpener()
	op.script("db-0/db", conn{open: true, body: ts(1) + " old\n"}, conn{open: true, body: ts(100) + " new\n"})
	s := start(t, pods, op, nil, podTarget("db-0", ""))
	waitLine(t, s, hasText("old"))
	pods.update(func([]*corev1.Pod) []*corev1.Pod {
		p := pod("db-0", nil, "db")
		p.UID = "uid-db-0-new"
		p.CreationTimestamp = metav1.NewTime(t0.Add(time.Minute))
		return []*corev1.Pod{p}
	})
	waitLine(t, s, hasText("new"))
	waitLine(t, s, containsText("recreated"))
	if srcs := s.Sources(); len(srcs) != 1 || srcs[0].State != SourceStreaming {
		t.Fatalf("sources = %+v", srcs)
	}
}

func TestPodMissingAndContainerMissing(t *testing.T) {
	pods, op := newFakePods(pod("web", nil, "app")), newFakeOpener()
	s := start(t, pods, op, nil, podTarget("nope", ""), podTarget("web", "missing"))
	waitLine(t, s, containsText("pod ns/nope not found"))
	src := waitState(t, s, "web", "missing", SourceError)
	if !strings.Contains(src.Err, `container "missing" not found`) {
		t.Fatalf("source = %+v", src)
	}
}

func TestListErrorStreamsByName(t *testing.T) {
	pods, op := newFakePods(), newFakeOpener()
	pods.err, pods.synced = errors.New("forbidden"), false
	op.script("web/", conn{open: true, body: ts(1) + " by name\n"})
	s := start(t, pods, op, nil, podTarget("web", ""))
	waitLine(t, s, containsText("cannot list pods"))
	waitLine(t, s, hasText("by name"))
}

func TestCloseAndNotify(t *testing.T) {
	pods, op := newFakePods(pod("web", nil, "app")), newFakeOpener()
	s := start(t, pods, op, nil, podTarget("web", "app"))
	op.feed(t, "web/app", ts(1)+" a\n")
	select {
	case <-s.Notify():
	case <-time.After(5 * time.Second):
		t.Fatal("no notification")
	}
	waitLine(t, s, hasText("a"))
	s.Close()
	s.Close() // idempotent
	// A notification queued before Close may still be buffered: drain it,
	// the channel must then be closed.
	deadline := time.After(5 * time.Second)
	for closed := false; !closed; {
		select {
		case _, ok := <-s.Notify():
			closed = !ok
		case <-deadline:
			t.Fatal("notify channel not closed")
		}
	}
	if lines, _, _ := s.Since(0); len(lines) != 1 {
		t.Fatalf("buffer after close = %d lines", len(lines))
	}
}

func TestContextCancelCloses(t *testing.T) {
	pods, op := newFakePods(pod("web", nil, "app")), newFakeOpener()
	ctx, cancel := context.WithCancel(context.Background())
	closed := make(chan struct{})
	s, err := Start(ctx, Options{Targets: []Target{podTarget("web", "app")}, Pods: pods, Opener: op, OnClose: func() { close(closed) }})
	if err != nil {
		t.Fatal(err)
	}
	op.feed(t, "web/app", ts(1)+" a\n")
	cancel()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("stream not closed by context")
	}
	for range s.Notify() {
	}
	s.Close()
}

func TestChattyContainerIsBounded(t *testing.T) {
	pods, op := newFakePods(pod("chatty", nil, "app")), newFakeOpener()
	const total = 50_000
	var b strings.Builder
	for i := range total {
		fmt.Fprintf(&b, "%s line %d \x1b[1mbold\x1b[0m\n", t0.Add(time.Duration(i)*time.Microsecond).Format(time.RFC3339Nano), i)
	}
	op.script("chatty/app", conn{open: true, body: b.String()})
	s := start(t, pods, op, func(o *Options) { o.BufferLines = 1000 }, podTarget("chatty", "app"))
	begin := time.Now()
	waitFor(t, "all lines", func() bool { return s.ring.Last() >= total })
	elapsed := time.Since(begin)
	if s.ring.Len() != 1000 {
		t.Fatalf("len = %d", s.ring.Len())
	}
	lines, last, dropped := s.Since(0)
	if len(lines) != 1000 || last != total || !dropped || lines[999].Text != fmt.Sprintf("line %d bold", total-1) {
		t.Fatalf("since 0: %d lines last=%d dropped=%v %q", len(lines), last, dropped, lines[len(lines)-1].Text)
	}
	t.Logf("%d lines in %v (%.0f lines/s)", total, elapsed, total/elapsed.Seconds())
}

func TestSinceDropDetectionUnderLoad(t *testing.T) {
	r := NewRing(10, 0)
	appendN(r, 1, 25)
	_, last, dropped := r.Since(5)
	if !dropped || last != 25 {
		t.Fatalf("dropped=%v last=%d", dropped, last)
	}
}
