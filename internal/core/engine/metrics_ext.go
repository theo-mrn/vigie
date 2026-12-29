package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	metricsv1beta1 "k8s.io/metrics/pkg/apis/metrics/v1beta1"
	metricsclient "k8s.io/metrics/pkg/client/clientset/versioned"

	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Metrics defaults (ARCHITECTURE.md §1.3: live metrics-server reads, no TSDB).
const (
	// DefaultMetricsInterval is how often metrics-server is polled while
	// metrics are displayed (metrics-server itself scrapes every 15s).
	DefaultMetricsInterval = 15 * time.Second
	// DefaultMetricsIdleTTL stops polling after this long without a List of
	// pods or nodes, a subscription to them or a Metrics call.
	DefaultMetricsIdleTTL = 60 * time.Second
	// DefaultMetricsHistory is the number of samples kept per pod (node
	// series keep ClusterOptions.History).
	DefaultMetricsHistory = 60

	// metricsRequestTimeout bounds one metrics-server request.
	metricsRequestTimeout = 10 * time.Second
	// metricsRetryAfter is how long a forbidden scope or a missing
	// metrics API is remembered before being checked again.
	metricsRetryAfter = 5 * time.Minute
	// metricsGroupVersion is the API served by metrics-server.
	metricsGroupVersion = "metrics.k8s.io/v1beta1"
)

// MetricsClientFactory builds the metrics-server client of a session.
type MetricsClientFactory func(s *cluster.Session) (metricsclient.Interface, error)

// MetricsOptions configures the metrics-server integration. Zero values
// mean defaults.
type MetricsOptions struct {
	// Interval between two polls while metrics are displayed (default 15s).
	Interval time.Duration
	// IdleTTL stops polling after this long without activity (default 60s).
	IdleTTL time.Duration
	// History is the number of samples kept per pod (default 60; node
	// series keep ClusterOptions.History).
	History int
	// Background keeps node metrics (and cluster disk stats) collected for
	// the whole life of each session, so ClusterUsage has a history when
	// it is first shown. Off in tests; the app turns it on.
	Background bool
	// ClientFactory builds the metrics client (nil = from the session's
	// REST config). Tests inject fakes.
	ClientFactory MetricsClientFactory
}

func (o *MetricsOptions) withDefaults() {
	if o.Interval <= 0 {
		o.Interval = DefaultMetricsInterval
	}
	if o.IdleTTL <= 0 {
		o.IdleTTL = DefaultMetricsIdleTTL
	}
	if o.History <= 0 {
		o.History = DefaultMetricsHistory
	}
}

// errNoRESTConfig is returned by the default metrics client factory for
// sessions without a REST config (fakes).
var errNoRESTConfig = errors.New("no REST config")

func defaultMetricsClient(s *cluster.Session) (metricsclient.Interface, error) {
	cfg := s.RESTConfig()
	if cfg == nil {
		return nil, errNoRESTConfig
	}
	c, err := metricsclient.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("metrics client: %w", err)
	}
	return c, nil
}

// metricsKey identifies the series of one pod or node.
type metricsKey struct {
	node      bool
	namespace string
	name      string
}

// series is the recent usage of one pod or node.
type series struct {
	hist       []Usage          // oldest first, bounded by historyLimit
	containers map[string]Usage // latest per-container usage (pods)
	ver        uint64           // changes with every new sample (>= verFirstSeries)
	round      uint64           // poll round that last saw the object
	gone       bool             // forgotten: a row must not use it anymore
}

// Special metrics cell versions (see metricsDecorator).
const (
	verMetricsPending uint64 = 0 // scope not polled yet
	verMetricsNone    uint64 = 1 // polled, no sample for the object
	verFirstSeries    uint64 = 2
)

// scopeState is the activity and polling state of one scope: a pod
// namespace ("" = every namespace) or the nodes.
type scopeState struct {
	lastUse   time.Time
	subs      int
	polled    bool
	forbidden time.Time // zero = allowed; otherwise when it was found forbidden
}

// discoveryState is what discovery says about the metrics API.
type discoveryState int

const (
	metricsUnknown discoveryState = iota
	metricsChecking
	metricsAvailable
	metricsMissing
)

// metricsState is the metrics-server integration of one session. Nothing
// runs until pods or nodes are listed (or Metrics is called) on a cluster
// serving metrics.k8s.io; a poller then reads metrics-server every
// Interval while that activity lasts, and stops (dropping every sample)
// IdleTTL after it ended. With MetricsOptions.Background the cluster
// collector pins the node scope for the whole session (cluster_ext.go).
type metricsState struct {
	e    *engine
	st   *state
	opts MetricsOptions

	clientOnce sync.Once
	client     metricsclient.Interface
	clientErr  error

	mu        sync.Mutex
	disc      discoveryState
	discAt    time.Time
	podsOK    bool // metrics.k8s.io serves pods
	nodesOK   bool // metrics.k8s.io serves nodes
	running   bool
	wake      chan struct{} // 1-slot: poll the scopes not polled yet
	pods      map[string]*scopeState
	nodes     *scopeState
	series    map[metricsKey]*series
	nextVer   uint64
	round     uint64
	lastPolls int // requests made by the last poll (tests)
	// pinned keeps the node scope from going idle (MetricsOptions.Background:
	// the cluster collector keeps node metrics for the whole session).
	pinned bool
}

// metrics returns the metrics state of a session, building it on first use.
func (e *engine) metrics(st *state) *metricsState {
	st.metricsOnce.Do(func() {
		st.metrics = &metricsState{
			e: e, st: st, opts: e.opts.Metrics,
			wake:    make(chan struct{}, 1),
			pods:    map[string]*scopeState{},
			series:  map[metricsKey]*series{},
			nextVer: verFirstSeries,
		}
	})
	return st.metrics
}

// isMetricsKind reports whether kind k may get metrics columns.
func isMetricsKind(id string) bool { return id == resource.Pods.ID() || id == resource.Nodes.ID() }

// available reports whether metrics are served for a kind, starting the
// discovery check in the background when unknown (List never waits).
func (ms *metricsState) available(kindID string) bool {
	now := ms.e.now()
	ms.mu.Lock()
	switch ms.disc {
	case metricsAvailable:
		ok := ms.servesLocked(kindID)
		ms.mu.Unlock()
		return ok
	case metricsChecking:
		ms.mu.Unlock()
		return false
	case metricsMissing:
		if now.Sub(ms.discAt) < metricsRetryAfter {
			ms.mu.Unlock()
			return false
		}
	}
	ms.disc = metricsChecking
	ms.mu.Unlock()
	if !ms.e.tryBackground(ms.discover) {
		ms.mu.Lock()
		ms.disc = metricsUnknown
		ms.mu.Unlock()
	}
	return false
}

// servesLocked reports whether the metrics API was found to serve a kind.
func (ms *metricsState) servesLocked(kindID string) bool {
	if kindID == resource.Nodes.ID() {
		return ms.nodesOK
	}
	return ms.podsOK
}

// discover checks whether the metrics API is served, then wakes the pod and
// node lists up so the columns appear.
func (ms *metricsState) discover(context.Context) {
	podsOK, nodesOK := false, false
	if d := ms.st.sess.Discovery(); d != nil {
		list, err := d.ServerResourcesForGroupVersion(metricsGroupVersion)
		if err == nil && list != nil {
			for _, r := range list.APIResources {
				if !slices.Contains(r.Verbs, "list") {
					continue
				}
				switch r.Name {
				case "pods":
					podsOK = true
				case "nodes":
					nodesOK = true
				}
			}
		} else {
			slog.Debug("metrics API not served", "context", ms.st.name, "err", err)
		}
	}
	ms.mu.Lock()
	ms.podsOK, ms.nodesOK, ms.discAt = podsOK, nodesOK, ms.e.now()
	ms.disc = metricsMissing
	start := false
	if podsOK || nodesOK {
		ms.disc = metricsAvailable
		// Activity recorded while checking starts the poller now.
		start = (len(ms.pods) > 0 || ms.nodes != nil) && ms.startLocked()
	}
	ms.mu.Unlock()
	if start {
		ms.startPoller()
	}
	if podsOK || nodesOK {
		c := ms.st.sess.Cache()
		c.Notify(ms.st.kind(resource.Pods))
		c.Notify(ms.st.kind(resource.Nodes))
	}
}

// metricsClient returns the session's metrics client (built once).
func (ms *metricsState) metricsClient() (metricsclient.Interface, error) {
	ms.clientOnce.Do(func() {
		f := ms.opts.ClientFactory
		if f == nil {
			f = defaultMetricsClient
		}
		ms.client, ms.clientErr = f(ms.st.sess)
	})
	return ms.client, ms.clientErr
}

// scopeLocked returns (creating it) the activity state of a scope.
func (ms *metricsState) scopeLocked(kindID, namespace string) *scopeState {
	if kindID == resource.Nodes.ID() {
		if ms.nodes == nil {
			ms.nodes = &scopeState{}
		}
		return ms.nodes
	}
	s := ms.pods[namespace]
	if s == nil {
		s = &scopeState{}
		ms.pods[namespace] = s
	}
	return s
}

// touch records activity on a scope and starts (or wakes) the poller. It
// returns false when metrics are not available for the kind. While the
// discovery check runs, the activity is remembered and the check starts
// the poller when it succeeds.
func (ms *metricsState) touch(kindID, namespace string) bool {
	avail := ms.available(kindID)
	if kindID == resource.Nodes.ID() {
		namespace = ""
	}
	now := ms.e.now()
	ms.mu.Lock()
	if !avail && ms.disc == metricsAvailable {
		// The check ended since: it did not see this activity.
		avail = ms.servesLocked(kindID)
	}
	if !avail && ms.disc != metricsChecking {
		ms.mu.Unlock()
		return false
	}
	s := ms.scopeLocked(kindID, namespace)
	s.lastUse = now
	if !avail {
		ms.mu.Unlock()
		return false
	}
	fresh := !s.polled
	start := ms.startLocked()
	ms.mu.Unlock()
	switch {
	case start:
		ms.startPoller()
	case fresh:
		select {
		case ms.wake <- struct{}{}:
		default:
		}
	}
	return true
}

// startLocked marks the poller running and reports whether the caller must
// start it (startPoller, after releasing the lock).
func (ms *metricsState) startLocked() bool {
	if ms.running {
		return false
	}
	ms.running = true
	return true
}

// startPoller starts the poller goroutine marked running by startLocked.
func (ms *metricsState) startPoller() {
	if !ms.e.tryBackground(ms.poll) {
		ms.mu.Lock()
		ms.running = false
		ms.mu.Unlock()
	}
}

// subscribe counts a list subscription on a scope (it keeps the poller
// alive) and returns the function releasing it.
func (ms *metricsState) subscribe(kindID, namespace string) func() {
	if !isMetricsKind(kindID) {
		return func() {}
	}
	ms.touch(kindID, namespace)
	if kindID == resource.Nodes.ID() {
		namespace = ""
	}
	ms.mu.Lock()
	ms.scopeLocked(kindID, namespace).subs++
	ms.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			ms.mu.Lock()
			defer ms.mu.Unlock()
			s := ms.scopeLocked(kindID, namespace)
			if s.subs > 0 {
				s.subs--
			}
			s.lastUse = ms.e.now()
		})
	}
}

// forbiddenLocked reports whether a scope is known to be forbidden (the
// knowledge expires after metricsRetryAfter).
func (ms *metricsState) forbiddenLocked(s *scopeState, now time.Time) bool {
	if s == nil || s.forbidden.IsZero() {
		return false
	}
	if now.Sub(s.forbidden) >= metricsRetryAfter {
		s.forbidden = time.Time{}
		return false
	}
	return true
}

// pollTarget is one request of a poll round.
type pollTarget struct {
	node      bool
	namespace string
}

// poll is the poller goroutine: it polls right away, then every Interval
// and whenever a new scope shows up, until every scope is idle, the session
// is closed or the engine stops.
func (ms *metricsState) poll(ctx context.Context) {
	ticker := time.NewTicker(ms.opts.Interval)
	defer ticker.Stop()
	all := true
	for {
		if !ms.pollOnce(ctx, all) {
			return
		}
		select {
		case <-ctx.Done():
			ms.stop()
			return
		case <-ticker.C:
			all = true
		case <-ms.wake:
			all = false
		}
	}
}

// pollOnce runs one poll round (every active scope, or only the ones not
// polled yet) and reports whether the poller must keep running.
func (ms *metricsState) pollOnce(ctx context.Context, all bool) bool {
	if !ms.e.sessionOpen(ms.st) {
		ms.stop() // session closed
		return false
	}
	targets, keep := ms.plan(all)
	if !keep {
		return false
	}
	if len(targets) == 0 {
		return true
	}
	client, err := ms.metricsClient()
	if err != nil {
		slog.Debug("metrics client unavailable", "context", ms.st.name, "err", err)
		ms.mu.Lock()
		ms.disc, ms.discAt = metricsMissing, ms.e.now()
		ms.mu.Unlock()
		ms.stop()
		ms.notify(true, true)
		return false
	}
	var podsChanged, nodesChanged bool
	for _, t := range targets {
		if ctx.Err() != nil {
			ms.stop()
			return false
		}
		changed, round := ms.fetch(ctx, client, t)
		if t.node {
			nodesChanged = nodesChanged || changed
		} else {
			podsChanged = podsChanged || changed
		}
		if round != nil {
			ms.e.cluster(ms.st).recordRound(round)
		}
	}
	ms.mu.Lock()
	ms.lastPolls = len(targets)
	ms.mu.Unlock()
	ms.notify(podsChanged, nodesChanged)
	return true
}

// plan drops idle scopes and lists the requests of a round. keep is false
// (and the state cleared) when no scope is active anymore.
func (ms *metricsState) plan(all bool) (targets []pollTarget, keep bool) {
	now := ms.e.now()
	ttl := ms.opts.IdleTTL
	ms.mu.Lock()
	defer ms.mu.Unlock()
	idle := func(s *scopeState) bool { return s.subs == 0 && now.Sub(s.lastUse) > ttl }
	for ns, s := range ms.pods {
		if idle(s) {
			delete(ms.pods, ns)
			ms.dropPodsLocked(ns)
		}
	}
	if ms.nodes != nil && !ms.pinned && idle(ms.nodes) {
		ms.nodes = nil
		for k := range ms.series {
			if k.node {
				ms.dropSeriesLocked(k)
			}
		}
	}
	if len(ms.pods) == 0 && ms.nodes == nil {
		ms.clearLocked()
		return nil, false
	}
	ms.round++
	if ms.nodes != nil && ms.nodesOK && !ms.forbiddenLocked(ms.nodes, now) && (all || !ms.nodes.polled) {
		targets = append(targets, pollTarget{node: true})
	}
	if !ms.podsOK {
		return targets, true
	}
	if s := ms.pods[""]; s != nil && !ms.forbiddenLocked(s, now) {
		if all || !s.polled {
			targets = append(targets, pollTarget{})
		}
		return targets, true // every namespace in one request
	}
	for _, ns := range slices.Sorted(maps.Keys(ms.pods)) {
		s := ms.pods[ns]
		if ns == "" || ms.forbiddenLocked(s, now) || (!all && s.polled) {
			continue
		}
		targets = append(targets, pollTarget{namespace: ns})
	}
	return targets, true
}

// dropPodsLocked forgets the pod series of a namespace ("" = all) unless
// another active scope still covers them.
func (ms *metricsState) dropPodsLocked(ns string) {
	if _, all := ms.pods[""]; all {
		return
	}
	for k := range ms.series {
		if k.node {
			continue
		}
		if ns == "" {
			if _, active := ms.pods[k.namespace]; active {
				continue
			}
		} else if k.namespace != ns {
			continue
		}
		ms.dropSeriesLocked(k)
	}
}

// dropSeriesLocked forgets the samples of an object.
func (ms *metricsState) dropSeriesLocked(k metricsKey) {
	if s := ms.series[k]; s != nil {
		s.gone = true
		delete(ms.series, k)
	}
}

// clearLocked stops the poller state and forgets every sample.
func (ms *metricsState) clearLocked() {
	ms.running = false
	for k := range ms.series {
		ms.dropSeriesLocked(k)
	}
	clear(ms.pods)
	ms.nodes = nil
}

// stop clears the state when the poller exits for another reason than idleness.
func (ms *metricsState) stop() {
	ms.mu.Lock()
	ms.clearLocked()
	ms.mu.Unlock()
}

// notify wakes up the pod and node list subscribers (coalesced by the cache).
func (ms *metricsState) notify(pods, nodes bool) {
	c := ms.st.sess.Cache()
	if pods {
		c.Notify(ms.st.kind(resource.Pods))
	}
	if nodes {
		c.Notify(ms.st.kind(resource.Nodes))
	}
}

// fetch runs one request of a round and records its samples. It reports
// whether anything visible changed and, for a node request that brought new
// samples, the node samples of the round (for the cluster history).
func (ms *metricsState) fetch(ctx context.Context, client metricsclient.Interface, t pollTarget) (changed bool, nodeRound map[metricsKey]sample) {
	rctx, cancel := context.WithTimeout(ctx, metricsRequestTimeout)
	defer cancel()
	api := client.MetricsV1beta1()
	var samples map[metricsKey]sample
	var err error
	if t.node {
		var list *metricsv1beta1.NodeMetricsList
		list, err = api.NodeMetricses().List(rctx, metav1.ListOptions{})
		if err == nil {
			samples = nodeSamples(list)
		}
	} else {
		var list *metricsv1beta1.PodMetricsList
		list, err = api.PodMetricses(t.namespace).List(rctx, metav1.ListOptions{})
		if err == nil {
			samples = podSamples(list)
		}
	}
	now := ms.e.now()
	ms.mu.Lock()
	defer ms.mu.Unlock()
	var s *scopeState
	if t.node {
		s = ms.nodes
	} else {
		s = ms.pods[t.namespace]
	}
	if s == nil {
		return false, nil // went idle meanwhile
	}
	if err != nil {
		if apierrors.IsForbidden(err) {
			slog.Debug("metrics forbidden", "context", ms.st.name, "node", t.node, "namespace", t.namespace)
			s.forbidden, s.polled = now, false
			return true, nil // the columns disappear
		}
		slog.Debug("metrics poll failed", "context", ms.st.name, "node", t.node, "namespace", t.namespace, "err", err)
		return false, nil
	}
	firstPoll := !s.polled
	s.polled = true
	changed = ms.recordLocked(samples)
	if changed && t.node {
		nodeRound = samples
	}
	if ms.sweepLocked(t) {
		changed = true
	}
	return changed || firstPoll, nodeRound
}

// sample is one decoded metrics-server item.
type sample struct {
	usage      Usage
	containers map[string]Usage
}

func usageOf(t time.Time, rl corev1.ResourceList) Usage {
	return Usage{Time: t, CPUMilli: rl.Cpu().MilliValue(), MemoryBytes: rl.Memory().Value()}
}

func podSamples(list *metricsv1beta1.PodMetricsList) map[metricsKey]sample {
	out := make(map[metricsKey]sample, len(list.Items))
	for i := range list.Items {
		pm := &list.Items[i]
		t := pm.Timestamp.Time
		s := sample{usage: Usage{Time: t}, containers: make(map[string]Usage, len(pm.Containers))}
		for _, c := range pm.Containers {
			u := usageOf(t, c.Usage)
			s.containers[c.Name] = u
			s.usage.CPUMilli += u.CPUMilli
			s.usage.MemoryBytes += u.MemoryBytes
		}
		out[metricsKey{namespace: pm.Namespace, name: pm.Name}] = s
	}
	return out
}

func nodeSamples(list *metricsv1beta1.NodeMetricsList) map[metricsKey]sample {
	out := make(map[metricsKey]sample, len(list.Items))
	for i := range list.Items {
		nm := &list.Items[i]
		out[metricsKey{node: true, name: nm.Name}] = sample{usage: usageOf(nm.Timestamp.Time, nm.Usage)}
	}
	return out
}

// historyLimit is the number of samples kept for a series: node series
// keep the longer cluster history (ADR 0010), pod series the metrics one.
func (ms *metricsState) historyLimit(k metricsKey) int {
	if k.node {
		return ms.e.opts.Cluster.History
	}
	return ms.opts.History
}

// recordLocked appends the new samples (a sample whose timestamp is not
// newer than the last one is the same metrics-server window: skipped).
func (ms *metricsState) recordLocked(samples map[metricsKey]sample) bool {
	changed := false
	for k, smp := range samples {
		s := ms.series[k]
		if s == nil {
			s = &series{}
			ms.series[k] = s
		}
		s.round = ms.round
		if n := len(s.hist); n > 0 && !smp.usage.Time.After(s.hist[n-1].Time) {
			continue
		}
		if limit := ms.historyLimit(k); len(s.hist) >= limit {
			s.hist = append(s.hist[:0], s.hist[len(s.hist)-limit+1:]...)
		}
		s.hist = append(s.hist, smp.usage)
		s.containers = smp.containers
		ms.nextVer++
		s.ver = ms.nextVer
		changed = true
	}
	return changed
}

// sweepLocked forgets the series of objects gone from the polled scope.
func (ms *metricsState) sweepLocked(t pollTarget) bool {
	changed := false
	for k, s := range ms.series {
		if k.node != t.node || (!t.node && t.namespace != "" && k.namespace != t.namespace) {
			continue
		}
		if s.round != ms.round {
			ms.dropSeriesLocked(k)
			changed = true
		}
	}
	return changed
}

// pin keeps the node scope active for the life of the session (see pinned).
func (ms *metricsState) pin() {
	ms.mu.Lock()
	ms.pinned = true
	ms.mu.Unlock()
}

// nodeSourceLocked is the state of node metrics collection, for
// ClusterUsage.Metrics.
func (ms *metricsState) nodeSourceLocked(now time.Time) SourceState {
	switch ms.disc {
	case metricsMissing:
		return SourceUnavailable
	case metricsAvailable:
		if !ms.nodesOK {
			return SourceUnavailable
		}
		if s := ms.nodes; s != nil {
			if !s.forbidden.IsZero() && now.Sub(s.forbidden) < metricsRetryAfter {
				return SourceForbidden
			}
			if s.polled {
				return SourceOK
			}
		}
	}
	return SourcePending
}

// nodeHistories returns copies of the node series, by node name, and the
// state of node metrics collection.
func (ms *metricsState) nodeHistories() (map[string][]Usage, SourceState) {
	now := ms.e.now()
	ms.mu.Lock()
	defer ms.mu.Unlock()
	out := map[string][]Usage{}
	for k, s := range ms.series {
		if k.node && len(s.hist) > 0 {
			out[k.name] = slices.Clone(s.hist)
		}
	}
	return out, ms.nodeSourceLocked(now)
}

// isRunning reports whether the poller runs (tests).
func (ms *metricsState) isRunning() bool {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return ms.running
}

// Metrics returns the live usage of a pod or node with its recent history,
// from the samples polled from metrics-server. The call counts as metrics
// activity: it starts (or keeps) the poller, so ok may be false on the
// first call and true once the first sample arrived.
func (e *engine) Metrics(ref resource.Ref) (Metrics, bool) {
	out := Metrics{Ref: ref}
	st, _ := e.current()
	if st == nil || !isMetricsKind(ref.Kind) {
		return out, false
	}
	ms := e.metrics(st)
	if !ms.touch(ref.Kind, ref.Namespace) {
		return out, false
	}
	key := metricsKey{node: ref.Kind == resource.Nodes.ID(), namespace: ref.Namespace, name: ref.Name}
	if key.node {
		key.namespace = ""
	}
	ms.mu.Lock()
	s := ms.series[key]
	if s == nil || len(s.hist) == 0 {
		ms.mu.Unlock()
		return out, false
	}
	out.History = slices.Clone(s.hist)
	out.Containers = maps.Clone(s.containers)
	ms.mu.Unlock()
	out.Current = out.History[len(out.History)-1]
	if _, obj, err := e.object(st, ref); err == nil {
		switch o := typedMetricsObject(obj).(type) {
		case *corev1.Pod:
			r := podResources(o)
			out.CPURequestMilli, out.CPULimitMilli = r.cpuReq, r.cpuLim
			out.MemRequestBytes, out.MemLimitBytes = r.memReq, r.memLim
		case *corev1.Node:
			out.CPULimitMilli = o.Status.Allocatable.Cpu().MilliValue()
			out.MemLimitBytes = o.Status.Allocatable.Memory().Value()
		}
	}
	return out, true
}
