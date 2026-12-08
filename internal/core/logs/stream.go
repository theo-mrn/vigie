package logs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// NoSource is the Line.Source of system lines that are not about one
// (pod, container) stream ("deploy/api: no pod matches yet").
const NoSource = -1

// LogOpener opens the log stream of one container. The returned reader is
// closed by the streamer; ctx cancellation must abort the request.
type LogOpener interface {
	OpenLogs(ctx context.Context, namespace, pod string, opts *corev1.PodLogOptions) (io.ReadCloser, error)
}

// LogOpenerFunc adapts a function to LogOpener.
type LogOpenerFunc func(ctx context.Context, namespace, pod string, opts *corev1.PodLogOptions) (io.ReadCloser, error)

// OpenLogs calls f.
func (f LogOpenerFunc) OpenLogs(ctx context.Context, namespace, pod string, opts *corev1.PodLogOptions) (io.ReadCloser, error) {
	return f(ctx, namespace, pod, opts)
}

// ClientsetOpener opens log streams with the pods/log subresource.
func ClientsetOpener(kube kubernetes.Interface) LogOpener {
	return LogOpenerFunc(func(ctx context.Context, namespace, pod string, opts *corev1.PodLogOptions) (io.ReadCloser, error) {
		rc, err := kube.CoreV1().Pods(namespace).GetLogs(pod, opts).Stream(ctx)
		if err != nil {
			return nil, fmt.Errorf("logs of %s/%s: %w", namespace, pod, err)
		}
		return rc, nil
	})
}

// PodLister gives the streamer the pods to follow, from a local cache.
type PodLister interface {
	// Pods returns the pods of a namespace ("" = every namespace). synced is
	// false while the initial list is loading (missing pods are then not
	// considered deleted); err reports that pods cannot be listed (RBAC…).
	Pods(namespace string) (pods []*corev1.Pod, synced bool, err error)
	// Watch returns a 1-slot channel notified (coalesced) when the pods of
	// the namespace may have changed, and a function to stop watching. A nil
	// channel disables following new pods.
	Watch(namespace string) (<-chan struct{}, func())
}

// Target is one resolved stream target: a pod (by name, so that a pod
// recreated with the same name is followed) or a pod selector (workloads,
// services: every matching pod, including pods created later).
type Target struct {
	Namespace string
	// Pod names the pod of a pod or container target; "" for a selector.
	Pod string
	// Match selects the pods of a selector target (Pod == "").
	Match func(*corev1.Pod) bool
	// Container restricts the target to one container; "" streams every
	// container: init, regular and ephemeral (kubectl --all-containers).
	Container string
	// Name describes the target in system lines ("deploy/api").
	Name string
}

// Backoff bounds reconnections.
type Backoff struct {
	// Initial is the first delay; it doubles up to Max.
	Initial time.Duration
	Max     time.Duration
	// Attempts is the number of consecutive failed connections (network
	// errors) after which a source is marked SourceError.
	Attempts int
}

// DefaultBackoff is the reconnection policy used when Options.Backoff is zero.
var DefaultBackoff = Backoff{Initial: 500 * time.Millisecond, Max: 30 * time.Second, Attempts: 8}

// Options configures Start.
type Options struct {
	Targets []Target
	// Previous, TailLines and Since have the meaning of Request.
	Previous  bool
	TailLines int64
	Since     time.Duration
	// BufferLines and BufferBytes size the ring buffer (0 = defaults).
	BufferLines int
	BufferBytes int
	// MaxLineBytes cuts longer lines (0 = DefaultMaxLineBytes).
	MaxLineBytes int
	// Pods lists and watches the pods (required).
	Pods PodLister
	// Opener opens container log streams (required).
	Opener LogOpener
	// Backoff is the reconnection policy (zero = DefaultBackoff).
	Backoff Backoff
	// Now is the clock (nil = time.Now).
	Now func() time.Time
	// OnClose runs once, at the end of Close.
	OnClose func()
}

// srcKey identifies a (pod, container) source.
type srcKey struct {
	ns, pod, container string
}

type srcEntry struct {
	Source
	key srcKey
	run uint64 // ID of the run allowed to update the state
}

// Streamer is a running log stream (implements Stream). One goroutine
// follows the pods of the targets, one goroutine streams each (pod,
// container); lines are appended to a shared ring buffer in arrival order.
type Streamer struct {
	opts    Options
	ring    *Ring
	started time.Time

	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once
	stopMu    sync.Mutex
	stopAfter func() bool // unregisters the parent context hook

	notifyMu sync.Mutex
	notify   chan struct{}
	closed   bool

	srcMu   sync.Mutex
	sources []srcEntry
	index   map[srcKey]int

	runIDs atomic.Uint64
}

var _ Stream = (*Streamer)(nil)

// Start validates opts and starts streaming in the background; it never
// waits on the network. Cancelling ctx closes the stream.
func Start(ctx context.Context, opts Options) (*Streamer, error) {
	if opts.Pods == nil || opts.Opener == nil {
		return nil, errors.New("logs: pod lister and log opener are required")
	}
	if len(opts.Targets) == 0 {
		return nil, errors.New("logs: no target")
	}
	for _, t := range opts.Targets {
		if t.Pod == "" && t.Match == nil {
			return nil, fmt.Errorf("logs: target %q has neither a pod nor a selector", t.Name)
		}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.MaxLineBytes <= 0 {
		opts.MaxLineBytes = DefaultMaxLineBytes
	}
	if opts.Backoff == (Backoff{}) {
		opts.Backoff = DefaultBackoff
	}
	if opts.Backoff.Initial <= 0 {
		opts.Backoff.Initial = DefaultBackoff.Initial
	}
	if opts.Backoff.Max < opts.Backoff.Initial {
		opts.Backoff.Max = opts.Backoff.Initial
	}
	if opts.Backoff.Attempts <= 0 {
		opts.Backoff.Attempts = DefaultBackoff.Attempts
	}
	sctx, cancel := context.WithCancel(ctx)
	s := &Streamer{
		opts:    opts,
		ring:    NewRing(opts.BufferLines, opts.BufferBytes),
		started: opts.Now(),
		ctx:     sctx,
		cancel:  cancel,
		notify:  make(chan struct{}, 1),
		index:   map[srcKey]int{},
	}
	s.wg.Add(1)
	go s.follow()
	s.stopMu.Lock()
	s.stopAfter = context.AfterFunc(ctx, s.Close)
	s.stopMu.Unlock()
	return s, nil
}

// Notify implements Stream.
func (s *Streamer) Notify() <-chan struct{} { return s.notify }

// Since implements Stream.
func (s *Streamer) Since(seq uint64) (lines []Line, last uint64, dropped bool) {
	return s.ring.Since(seq)
}

// BufferLines returns the ring buffer capacity in lines.
func (s *Streamer) BufferLines() int { return s.ring.Cap() }

// Sources implements Stream: the sources ordered by index.
func (s *Streamer) Sources() []Source {
	s.srcMu.Lock()
	defer s.srcMu.Unlock()
	out := make([]Source, len(s.sources))
	for i := range s.sources {
		out[i] = s.sources[i].Source
	}
	return out
}

// Close implements Stream: it cancels every request and returns once every
// goroutine of the stream has exited (readers are closed, so this is quick).
func (s *Streamer) Close() {
	s.closeOnce.Do(func() {
		s.cancel()
		s.wg.Wait()
		s.notifyMu.Lock()
		s.closed = true
		close(s.notify)
		s.notifyMu.Unlock()
		s.stopMu.Lock()
		stop := s.stopAfter
		s.stopMu.Unlock()
		if stop != nil {
			stop()
		}
		if s.opts.OnClose != nil {
			s.opts.OnClose()
		}
	})
}

// signal wakes up the reader (coalesced, never blocks).
func (s *Streamer) signal() {
	s.notifyMu.Lock()
	defer s.notifyMu.Unlock()
	if s.closed {
		return
	}
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

// appendLines adds lines to the ring buffer and signals the reader.
func (s *Streamer) appendLines(lines ...Line) {
	s.ring.Append(lines...)
	s.signal()
}

// systemf appends a system line, about a source when idx >= 0.
func (s *Streamer) systemf(key srcKey, idx int, format string, args ...any) {
	s.appendLines(Line{
		Time: s.opts.Now(), Pod: key.pod, Container: key.container, Source: idx,
		Text: fmt.Sprintf(format, args...), System: true,
	})
}

// source returns the index of a (pod, container), registering it on first use.
func (s *Streamer) source(key srcKey) int {
	s.srcMu.Lock()
	defer s.srcMu.Unlock()
	if i, ok := s.index[key]; ok {
		return i
	}
	i := len(s.sources)
	s.index[key] = i
	s.sources = append(s.sources, srcEntry{Source: Source{Index: i, Namespace: key.ns, Pod: key.pod, Container: key.container}, key: key})
	return i
}

// claim makes run the owner of a source state and resets it to Connecting.
func (s *Streamer) claim(idx int, run uint64) {
	s.srcMu.Lock()
	e := &s.sources[idx]
	e.run = run
	e.State, e.Err = SourceConnecting, ""
	s.srcMu.Unlock()
	s.signal()
}

// setState updates a source state unless run no longer owns it. It reports
// whether the state was updated.
func (s *Streamer) setState(idx int, run uint64, state SourceState, msg string) bool {
	s.srcMu.Lock()
	e := &s.sources[idx]
	if e.run != run || (e.State == state && e.Err == msg) {
		s.srcMu.Unlock()
		return e.run == run
	}
	e.State, e.Err = state, msg
	s.srcMu.Unlock()
	s.signal()
	return true
}

// containerNames lists the containers of a pod to stream for a target.
func containerNames(pod *corev1.Pod, only string) (names []string, found bool) {
	all := make([]string, 0, len(pod.Spec.InitContainers)+len(pod.Spec.Containers)+len(pod.Spec.EphemeralContainers))
	for i := range pod.Spec.InitContainers {
		all = append(all, pod.Spec.InitContainers[i].Name)
	}
	for i := range pod.Spec.Containers {
		all = append(all, pod.Spec.Containers[i].Name)
	}
	for i := range pod.Spec.EphemeralContainers {
		all = append(all, pod.Spec.EphemeralContainers[i].Name)
	}
	if only == "" {
		return all, true
	}
	for _, n := range all {
		if n == only {
			return []string{only}, true
		}
	}
	return nil, false
}

// firstOptions are the options of the first request of a source: the
// requested tail/since for pods that existed when the stream started, every
// line since creation for pods created later.
func (s *Streamer) firstOptions(pod *corev1.Pod, container string) *corev1.PodLogOptions {
	o := &corev1.PodLogOptions{Container: container, Follow: true, Timestamps: true, Previous: s.opts.Previous && !currentTerminated(pod, container)}
	created := pod.CreationTimestamp.Time
	if !s.opts.Previous && !created.IsZero() && !created.Before(s.started.Truncate(time.Second)) {
		o.SinceTime = &metav1.Time{Time: created}
		return o
	}
	switch tail := s.opts.TailLines; {
	case tail == 0:
		t := int64(DefaultTailLines)
		o.TailLines = &t
	case tail > 0:
		o.TailLines = &tail
	}
	if s.opts.Since > 0 {
		secs := int64(math.Ceil(s.opts.Since.Seconds()))
		o.SinceSeconds = &secs
	}
	return o
}

// run is one streaming goroutine of a (pod, container).
type run struct {
	id        uint64
	key       srcKey
	idx       int
	uid       types.UID
	pod       atomic.Pointer[corev1.Pod]
	rv        string // last pod resourceVersion seen (follow goroutine only)
	cancel    context.CancelFunc
	kick      chan struct{}
	synthetic bool // pod unknown to the lister: streamed by name only
}

// poke wakes up a run waiting to reconnect.
func (r *run) poke() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// want is a (pod, container) that should be streamed.
type want struct {
	pod       *corev1.Pod
	container string
	synthetic bool
}

// follower is the state of the follow goroutine.
type follower struct {
	runs     map[srcKey]*run
	reported map[string]bool // one-shot system messages already emitted
}

// follow reconciles the running sources with the pods of the targets on
// every pod change, until the stream is closed.
func (s *Streamer) follow() {
	defer s.wg.Done()
	f := &follower{runs: map[srcKey]*run{}, reported: map[string]bool{}}
	ns := s.opts.Targets[0].Namespace
	for _, t := range s.opts.Targets[1:] {
		if t.Namespace != ns {
			ns = "" // several namespaces: watch them all
		}
	}
	ch, stop := s.opts.Pods.Watch(ns)
	defer stop()
	for {
		s.reconcile(f)
		select {
		case <-s.ctx.Done():
			for _, r := range f.runs {
				r.cancel()
			}
			return
		case _, ok := <-ch:
			if !ok {
				ch = nil // the cache stopped: keep the current sources
			}
		}
	}
}

// listing is the result of listing the pods of one namespace.
type listing struct {
	pods   []*corev1.Pod
	synced bool
	err    error
}

func (s *Streamer) reconcile(f *follower) {
	lists := map[string]listing{}
	list := func(ns string) listing {
		l, ok := lists[ns]
		if !ok {
			l.pods, l.synced, l.err = s.opts.Pods.Pods(ns)
			lists[ns] = l
			key := "list:" + ns
			if l.err != nil && !f.reported[key] {
				f.reported[key] = true
				s.systemf(srcKey{}, NoSource, "cannot list pods in namespace %q: %v", ns, l.err)
			} else if l.err == nil {
				delete(f.reported, key)
			}
		}
		return l
	}

	desired := map[srcKey]want{}
	add := func(t *Target, pod *corev1.Pod, synthetic bool) {
		names, found := containerNames(pod, t.Container)
		if !found {
			key := srcKey{pod.Namespace, pod.Name, t.Container}
			msgKey := "container:" + string(pod.UID) + "/" + t.Container
			if !f.reported[msgKey] {
				f.reported[msgKey] = true
				idx := s.source(key)
				s.claim(idx, 0)
				msg := fmt.Sprintf("container %q not found in pod %s", t.Container, pod.Name)
				s.setState(idx, 0, SourceError, msg)
				s.systemf(key, idx, "%s", msg)
			}
			return
		}
		for _, c := range names {
			desired[srcKey{pod.Namespace, pod.Name, c}] = want{pod: pod, container: c, synthetic: synthetic}
		}
	}
	for i := range s.opts.Targets {
		t := &s.opts.Targets[i]
		l := list(t.Namespace)
		if t.Pod != "" {
			s.wantPod(f, t, l, add)
			continue
		}
		matched := 0
		for _, p := range l.pods {
			if p.Namespace == t.Namespace && t.Match(p) {
				matched++
				add(t, p, false)
			}
		}
		key := "empty:" + t.Name
		switch {
		case matched > 0:
			delete(f.reported, key)
		case l.synced && l.err == nil && !f.reported[key]:
			f.reported[key] = true
			s.systemf(srcKey{}, NoSource, "%s: no pod matches yet, waiting for new pods…", t.Name)
		}
	}

	for key, w := range desired {
		r := f.runs[key]
		switch {
		case r == nil:
			s.startRun(f, key, w)
		case r.synthetic && !w.synthetic:
			// The lister now knows the pod streamed by name: adopt it.
			r.synthetic, r.uid = false, w.pod.UID
			r.pod.Store(w.pod)
		case r.uid != w.pod.UID && !w.synthetic:
			r.cancel()
			s.setState(r.idx, r.id, SourceEnded, "pod recreated")
			s.systemf(key, r.idx, "pod %s was recreated, following the new pod", key.pod)
			s.startRun(f, key, w)
		default:
			r.pod.Store(w.pod)
			if w.pod.ResourceVersion != r.rv {
				r.rv = w.pod.ResourceVersion
				r.poke()
			}
		}
	}

	announced := map[string]bool{}
	for key, r := range f.runs {
		if _, ok := desired[key]; ok {
			continue
		}
		l := list(key.ns)
		if !l.synced || l.err != nil {
			continue // not authoritative: keep streaming
		}
		r.cancel()
		delete(f.runs, key)
		if r.synthetic {
			// Streamed by name before the pods could be listed; the real
			// containers replace it.
			s.setState(r.idx, r.id, SourceEnded, "")
			continue
		}
		reason := "pod deleted"
		if podExists(l.pods, key) {
			reason = "pod no longer selected"
		}
		s.setState(r.idx, r.id, SourceEnded, reason)
		if !announced[key.ns+"/"+key.pod] {
			announced[key.ns+"/"+key.pod] = true
			s.systemf(srcKey{ns: key.ns, pod: key.pod}, r.idx, "%s: %s", key.pod, reason)
		}
	}
}

// wantPod adds the containers of a pod target.
func (s *Streamer) wantPod(f *follower, t *Target, l listing, add func(*Target, *corev1.Pod, bool)) {
	for _, p := range l.pods {
		if p.Namespace == t.Namespace && p.Name == t.Pod {
			delete(f.reported, "missing:"+t.Namespace+"/"+t.Pod)
			add(t, p, false)
			return
		}
	}
	switch {
	case l.err != nil:
		// Pods cannot be listed (RBAC): stream by name, the API server
		// picks the container when the pod has only one.
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: t.Namespace, Name: t.Pod}}
		p.Spec.Containers = []corev1.Container{{Name: t.Container}}
		add(t, p, true)
	case l.synced:
		key := "missing:" + t.Namespace + "/" + t.Pod
		if !f.reported[key] {
			f.reported[key] = true
			if !s.hasRun(f, t) {
				s.systemf(srcKey{ns: t.Namespace, pod: t.Pod}, NoSource, "pod %s/%s not found, waiting for it…", t.Namespace, t.Pod)
			}
		}
	}
}

func (s *Streamer) hasRun(f *follower, t *Target) bool {
	for k := range f.runs {
		if k.ns == t.Namespace && k.pod == t.Pod {
			return true
		}
	}
	return false
}

func podExists(pods []*corev1.Pod, key srcKey) bool {
	for _, p := range pods {
		if p.Namespace == key.ns && p.Name == key.pod {
			return true
		}
	}
	return false
}

// startRun starts streaming one (pod, container).
func (s *Streamer) startRun(f *follower, key srcKey, w want) {
	ctx, cancel := context.WithCancel(s.ctx)
	r := &run{
		id: s.runIDs.Add(1), key: key, idx: s.source(key), uid: w.pod.UID, rv: w.pod.ResourceVersion,
		cancel: cancel, kick: make(chan struct{}, 1), synthetic: w.synthetic,
	}
	r.pod.Store(w.pod)
	f.runs[key] = r
	s.claim(r.idx, r.id)
	first := s.firstOptions(w.pod, w.container)
	if w.synthetic {
		first.Container = key.container
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		s.stream(ctx, r, first)
	}()
}

// currentTerminated reports whether the current instance of a container has
// already exited. During a crash loop's back-off recent kubelets keep it
// terminated until the restart: the crashed instance a "previous" request
// wants is then the current one, and the one before may already be gone.
func currentTerminated(pod *corev1.Pod, container string) bool {
	if pod == nil {
		return false
	}
	for _, list := range [][]corev1.ContainerStatus{pod.Status.ContainerStatuses, pod.Status.InitContainerStatuses} {
		for i := range list {
			if list[i].Name == container {
				return list[i].State.Terminated != nil
			}
		}
	}
	return false
}
