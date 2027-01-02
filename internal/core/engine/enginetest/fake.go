// Package enginetest provides a deterministic, thread-safe fake of
// engine.Engine that holds display data directly (rows, columns, details,
// YAML, actions…). The TUI is developed and tested against it without a
// cluster (ADR 0002).
//
// The fake keeps one Dataset per kubeconfig context. Helpers mutate the
// dataset of the active context and notify subscribers the same way the real
// engine does: coalesced, non-blocking, one-slot channels.
package enginetest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/bundle"
	"github.com/theo-mrn/vigie/internal/core/diff"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/graph"
	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/core/security/images"
	"github.com/theo-mrn/vigie/internal/core/security/rbac"
)

// Epoch is the reference time of the default seed: object ages are computed
// relative to it, so tests with a fixed clock set to Epoch are deterministic.
var Epoch = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// ContainerKind is the pseudo kind of the snapshots returned by Containers.
var ContainerKind = resource.Kind{
	GVR:        schema.GroupVersionResource{Version: "v1", Resource: "containers"},
	GVK:        schema.GroupVersionKind{Version: "v1", Kind: "Container"},
	Namespaced: true,
	Singular:   "container",
}

// Object is one object of a list with everything the fake serves about it.
type Object struct {
	Row        render.Row
	Owner      types.UID // ownerReferences (Query.OwnerUID)
	Node       string    // pods: spec.nodeName (Query.NodeName)
	Details    render.Details
	YAML       string
	Describe   string
	Events     []render.Row
	Containers []render.Row
}

// List is the content of one kind in a dataset.
type List struct {
	Columns   []render.Column
	Objects   []*Object
	Forbidden bool  // RBAC denies listing
	Unsynced  bool  // initial list still loading
	Err       error // non-RBAC failure
}

// Dataset is everything a context shows.
type Dataset struct {
	Kinds      []resource.Kind
	Namespaces []string
	Lists      map[string]*List               // by kind ID
	Actions    map[string][]action.Descriptor // by kind ID; "*" applies to every kind

	// Findings are the security findings by object (RefKey).
	Findings map[string][]security.Finding
	// Images are the known vulnerability reports by image reference.
	Images map[string]images.Report
	// Scanner is what Scanner() reports ("" = no scanner).
	Scanner string
	// Secrets holds Secret values by object (RefKey) and key.
	Secrets map[string]map[string]string
	// RBAC is what WhoCan and SubjectPermissions analyze; RBACErr makes them fail.
	RBAC    rbac.Snapshot
	RBACErr error
	// Rules returns the SelfSubjectRulesReview of a namespace (MyPermissions).
	Rules func(namespace string) authorizationv1.SubjectRulesReviewStatus
	// PendingSecurity lists the SEC cells (by kind ID, RefKey) that are
	// still being evaluated, with their final value.
	PendingSecurity map[string]map[string]render.Cell
	// Metrics is the metrics-server usage by object (RefKey);
	// MetricsUnavailable makes Metrics report no data at all.
	Metrics            map[string]engine.Metrics
	MetricsUnavailable bool
	shapes             map[string]usageShape
	// cluster is the cluster monitoring data (cluster.go).
	cluster clusterState
	// GoModule is the module path in the stack traces of crashing
	// containers ("" = the default seed's).
	GoModule string
	// LogsEndAtCrash makes the logs of a crash-looping container stop at
	// its crash, and its sidecars stream (the default seed keeps the older,
	// simpler behavior its goldens rely on).
	LogsEndAtCrash bool
	// Problems, when not nil, is the problem report of the dataset as the
	// real detector words it (status, message, since), instead of the one
	// derived from unhealthy rows. Filtered by namespace like the engine.
	Problems []problems.Problem
	// RevisionsData holds optional revision histories returned by Revisions.
	RevisionsData map[resource.Ref][]render.Revision
	// UsedByData holds optional reverse references returned by UsedBy.
	UsedByData map[resource.Ref][]graph.Reference
	// ExposureData holds optional exposure reports returned by Exposure.
	ExposureData map[resource.Ref]graph.ExposureReport
}

// NewDataset returns an empty dataset holding the built-in kinds.
func NewDataset() *Dataset {
	return &Dataset{
		Kinds:           resource.Builtins(),
		Lists:           map[string]*List{},
		Actions:         map[string][]action.Descriptor{},
		Findings:        map[string][]security.Finding{},
		Images:          map[string]images.Report{},
		Secrets:         map[string]map[string]string{},
		PendingSecurity: map[string]map[string]render.Cell{},
	}
}

// RefKey is the key of an object in the Dataset maps: "kind/namespace/name".
func RefKey(kindID, namespace, name string) string { return kindID + "/" + namespace + "/" + name }

type contextEntry struct {
	info engine.ContextInfo
	data *Dataset
	srv  string
}

type subscription struct {
	q  engine.Query
	ch chan engine.Change
}

// PlanFunc replaces the default planner.
type PlanFunc func(ctx context.Context, d action.Descriptor, t action.Target, s engine.SessionInfo) (action.Plan, error)

// ExecuteFunc replaces the default executor.
type ExecuteFunc func(ctx context.Context, p action.Plan) (action.Result, error)

// Fake is a deterministic, thread-safe engine.Engine.
type Fake struct {
	mu            sync.Mutex
	namespace     string
	now           time.Time
	sessionID     uint64
	active        string
	order         []string
	contexts      map[string]*contextEntry
	readOnly      bool
	subs          map[int]*subscription
	nextSub       int
	switchErr     map[string]error
	switchDelay   time.Duration
	describeDelay time.Duration
	describeErr   error
	nsErr         error
	metricsReads  int
	clusterReads  int
	paramsFn      ParamsFunc
	paramsDelay   time.Duration
	planFn        PlanFunc
	execFn        ExecuteFunc
	executed      []action.Plan
	closed        bool

	// Phase 3/4 fakes (logs.go, security.go, rbac.go, portforward.go).
	logInterval  time.Duration
	secDelay     time.Duration
	scanDelay    time.Duration
	secretDelay  time.Duration
	streams      map[*LogStream]struct{}
	portForwards []engine.PortForward
	pfSeq        int
	secTimer     *time.Timer

	// Phase 6 (plugins.go): nil unless WithPlugins.
	plug *pluginSet

	// Impersonation and watchdog.
	impersonateUser   string
	impersonateGroups []string
	watchdog          map[string]engine.ContextHealth
	appsReport        *engine.AppsReport // apps.go
	diffFn            func(context.Context, diff.Request) (diff.Result, error)
}

var _ engine.Engine = (*Fake)(nil)

// Option configures a Fake.
type Option func(*config)

type config struct {
	now           time.Time
	seed          bool
	readOnly      bool
	describeDelay time.Duration
	switchDelay   time.Duration
	logInterval   time.Duration
	secDelay      time.Duration
	scanDelay     time.Duration
	secretDelay   time.Duration
	plugins       bool
	pluginDelay   time.Duration
	showcase      bool
}

// Default latencies of the phase 3/4 fakes: the demo looks alive, tests
// make them deterministic with the With… options.
const (
	DefaultLogInterval   = 450 * time.Millisecond
	DefaultSecurityDelay = 1500 * time.Millisecond
	DefaultScanDelay     = 900 * time.Millisecond
	DefaultSecretDelay   = 200 * time.Millisecond
)

// WithLogInterval sets the period of live log lines (0 = no live lines:
// streams only serve their deterministic tail, see AppendLog).
func WithLogInterval(d time.Duration) Option { return func(c *config) { c.logInterval = d } }

// WithSecurityDelay sets when the pending SEC cells of the seed resolve
// (negative = never on their own, see ResolveSecurity).
func WithSecurityDelay(d time.Duration) Option { return func(c *config) { c.secDelay = d } }

// WithScanDelay sets how long ScanImages takes.
func WithScanDelay(d time.Duration) Option { return func(c *config) { c.scanDelay = d } }

// WithSecretDelay sets how long SecretValue takes.
func WithSecretDelay(d time.Duration) Option { return func(c *config) { c.secretDelay = d } }

// Deterministic returns the options of golden tests: fixed clock, no live
// log lines, pending SEC cells that never resolve on their own, no latency.
func Deterministic(now time.Time) []Option {
	return []Option{WithNow(now), WithLogInterval(0), WithSecurityDelay(-1), WithScanDelay(0), WithSecretDelay(0)}
}

// WithNow sets the reference time of the seed (default Epoch).
func WithNow(t time.Time) Option { return func(c *config) { c.now = t } }

// WithoutSeed starts with a single empty context "test".
func WithoutSeed() Option { return func(c *config) { c.seed = false } }

// WithReadOnly makes every session read-only.
func WithReadOnly() Option { return func(c *config) { c.readOnly = true } }

// WithDescribeDelay makes Describe wait (honoring cancellation).
func WithDescribeDelay(d time.Duration) Option { return func(c *config) { c.describeDelay = d } }

// WithSwitchDelay makes SwitchContext wait (honoring cancellation).
func WithSwitchDelay(d time.Duration) Option { return func(c *config) { c.switchDelay = d } }

// New returns a fake seeded with a rich default dataset (see seed.go)
// unless WithoutSeed is given.
func New(opts ...Option) *Fake {
	cfg := config{
		now: Epoch, seed: true, logInterval: DefaultLogInterval, secDelay: DefaultSecurityDelay,
		scanDelay: DefaultScanDelay, secretDelay: DefaultSecretDelay,
	}
	for _, o := range opts {
		o(&cfg)
	}
	f := &Fake{
		now:           cfg.now,
		sessionID:     1,
		contexts:      map[string]*contextEntry{},
		subs:          map[int]*subscription{},
		switchErr:     map[string]error{},
		readOnly:      cfg.readOnly,
		describeDelay: cfg.describeDelay,
		switchDelay:   cfg.switchDelay,
		logInterval:   cfg.logInterval,
		secDelay:      cfg.secDelay,
		scanDelay:     cfg.scanDelay,
		secretDelay:   cfg.secretDelay,
		streams:       map[*LogStream]struct{}{},
	}
	if cfg.seed && cfg.showcase {
		showcaseSeed(f, cfg.now)
		f.planFn, f.execFn = f.showcasePlan, f.showcaseExecute
		if cfg.secDelay >= 0 {
			f.secTimer = time.AfterFunc(cfg.secDelay, f.ResolveSecurity)
		}
	} else if cfg.seed {
		seed(f, cfg.now)
		f.portForwards = seedPortForwards(cfg.now)
		if cfg.secDelay >= 0 {
			f.secTimer = time.AfterFunc(cfg.secDelay, f.ResolveSecurity)
		}
	} else {
		f.AddContext(engine.ContextInfo{Name: "test", Cluster: "test", User: "tester", Namespace: "default", Current: true}, NewDataset())
	}
	if cfg.plugins {
		f.seedPlugins(cfg.pluginDelay)
	}
	return f
}

// Now returns the reference time the seed was built with.
func (f *Fake) Now() time.Time { return f.now }

// AddContext registers a context and its data. The first context added
// becomes the active one.
func (f *Fake) AddContext(info engine.ContextInfo, data *Dataset) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if data == nil {
		data = NewDataset()
	}
	if _, ok := f.contexts[info.Name]; !ok {
		f.order = append(f.order, info.Name)
	}
	f.contexts[info.Name] = &contextEntry{info: info, data: data, srv: "https://" + info.Cluster + ".example:6443"}
	if f.active == "" {
		f.active = info.Name
	}
}

// Data returns the dataset of a context (nil if unknown). Mutating it
// directly is not synchronized: prefer the helpers.
func (f *Fake) Data(contextName string) *Dataset {
	f.mu.Lock()
	defer f.mu.Unlock()
	if e, ok := f.contexts[contextName]; ok {
		return e.data
	}
	return nil
}

// ---- engine.Engine -------------------------------------------------------

// Session implements engine.Engine.
func (f *Fake) Session() (engine.SessionInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessionLocked()
}

func (f *Fake) sessionLocked() (engine.SessionInfo, error) {
	e, ok := f.contexts[f.active]
	if !ok {
		return engine.SessionInfo{}, engine.ErrNoSession
	}
	ro := e.info.ReadOnly || f.readOnly || f.impersonateUser != "" || len(f.impersonateGroups) > 0
	return engine.SessionInfo{
		ID:                f.sessionID,
		Context:           e.info.Name,
		Cluster:           e.info.Cluster,
		User:              e.info.User,
		Namespace:         e.info.Namespace,
		Labels:            copyLabels(e.info.Labels),
		Protected:         e.info.Protected,
		ReadOnly:          ro,
		Server:            e.srv,
		Impersonating:     f.impersonateUser,
		ImpersonateGroups: slices.Clone(f.impersonateGroups),
	}, nil
}

// Contexts implements engine.Engine.
func (f *Fake) Contexts() ([]engine.ContextInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]engine.ContextInfo, 0, len(f.order))
	for _, name := range f.order {
		info := f.contexts[name].info
		info.Active = name == f.active
		info.ReadOnly = info.ReadOnly || f.readOnly
		info.Labels = copyLabels(info.Labels)
		out = append(out, info)
	}
	return out, nil
}

// SwitchContext implements engine.Engine. The session ID increments on every
// successful switch.
func (f *Fake) SwitchContext(ctx context.Context, name string) (engine.SessionInfo, error) {
	f.mu.Lock()
	delay := f.switchDelay
	f.mu.Unlock()
	if delay > 0 {
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return engine.SessionInfo{}, fmt.Errorf("switch context %q: %w", name, ctx.Err())
		case <-t.C:
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.switchErr[name]; err != nil {
		return engine.SessionInfo{}, fmt.Errorf("switch context %q: %w", name, err)
	}
	if _, ok := f.contexts[name]; !ok {
		return engine.SessionInfo{}, fmt.Errorf("switch context %q: context not found in kubeconfig", name)
	}
	f.active = name
	f.sessionID++
	return f.sessionLocked()
}

// Kinds implements engine.Engine.
func (f *Fake) Kinds() []resource.Kind {
	f.mu.Lock()
	defer f.mu.Unlock()
	ds := f.dataLocked()
	if ds == nil {
		return nil
	}
	out := slices.Clone(ds.Kinds)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Title() < out[j].Title() })
	return out
}

// LookupKind implements engine.Engine.
func (f *Fake) LookupKind(aliasOrName string) (resource.Kind, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ds := f.dataLocked()
	if ds == nil {
		return resource.Kind{}, false
	}
	for _, k := range ds.Kinds {
		if k.Matches(aliasOrName) {
			return k, true
		}
	}
	return resource.Kind{}, false
}

// Namespaces implements engine.Engine.
func (f *Fake) Namespaces() ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.nsErr != nil {
		return nil, f.nsErr
	}
	ds := f.dataLocked()
	if ds == nil {
		return nil, engine.ErrNoSession
	}
	return slices.Clone(ds.Namespaces), nil
}

// List implements engine.Engine.
func (f *Fake) List(q engine.Query) engine.Snapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	snap := engine.Snapshot{SessionID: f.sessionID, Kind: q.Kind, Namespace: q.Namespace, Synced: true}
	ds := f.dataLocked()
	if ds == nil {
		snap.Err = engine.ErrNoSession
		return snap
	}
	l := ds.Lists[q.Kind.ID()]
	if l == nil {
		snap.Columns = genericColumns()
		return snap
	}
	snap.Columns = slices.Clone(l.Columns)
	switch {
	case l.Forbidden:
		snap.Forbidden = true
		return snap
	case l.Err != nil:
		snap.Err = l.Err
		return snap
	case l.Unsynced:
		snap.Synced = false
		return snap
	}
	sel := parseSelector(q.LabelSelector)
	rows := make([]render.Row, 0, len(l.Objects))
	for _, o := range l.Objects {
		if q.Kind.Namespaced && q.Namespace != engine.AllNamespaces && o.Row.Namespace != q.Namespace {
			continue
		}
		if q.OwnerUID != "" && o.Owner != q.OwnerUID {
			continue
		}
		if q.NodeName != "" && o.Node != q.NodeName {
			continue
		}
		if !sel.matches(o.Row.Labels) {
			continue
		}
		rows = append(rows, o.Row)
	}
	snap.Rows = rows
	f.withPluginColumnsLocked(&snap, q.Kind.ID())
	return snap
}

// Subscribe implements engine.Engine. Notifications are coalesced in a
// one-slot channel. The unsubscribe function closes the channel.
func (f *Fake) Subscribe(q engine.Query) (<-chan engine.Change, func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.nextSub
	f.nextSub++
	s := &subscription{q: q, ch: make(chan engine.Change, 1)}
	f.subs[id] = s
	var once sync.Once
	return s.ch, func() {
		once.Do(func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			if _, ok := f.subs[id]; ok {
				delete(f.subs, id)
				close(s.ch)
			}
		})
	}
}

// Drill implements engine.Engine.
func (f *Fake) Drill(ref resource.Ref) (engine.Query, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ds := f.dataLocked()
	if ds == nil {
		return engine.Query{}, false
	}
	o := f.findLocked(ref)
	switch ref.Kind {
	case resource.Deployments.ID(), resource.StatefulSets.ID(), resource.DaemonSets.ID(),
		resource.ReplicaSets.ID(), resource.Jobs.ID(), resource.Services.ID():
		return engine.Query{
			Kind: resource.Pods, Namespace: ref.Namespace,
			LabelSelector: "app=" + ref.Name, Title: shortKind(ref.Kind) + "/" + ref.Name,
		}, true
	case resource.CronJobs.ID():
		q := engine.Query{Kind: resource.Jobs, Namespace: ref.Namespace, Title: "cj/" + ref.Name}
		if o != nil {
			q.OwnerUID = o.Row.UID
		}
		return q, true
	case resource.Nodes.ID():
		return engine.Query{Kind: resource.Pods, Namespace: engine.AllNamespaces, NodeName: ref.Name, Title: "node/" + ref.Name}, true
	case resource.Namespaces.ID():
		return engine.Query{Kind: resource.Pods, Namespace: ref.Name, Title: "ns/" + ref.Name}, true
	}
	return engine.Query{}, false
}

// Containers implements engine.Engine.
func (f *Fake) Containers(ref resource.Ref) engine.Snapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	snap := engine.Snapshot{SessionID: f.sessionID, Kind: ContainerKind, Namespace: ref.Namespace, Synced: true, Columns: containerColumns()}
	if o := f.findLocked(ref); o != nil {
		snap.Rows = slices.Clone(o.Containers)
	} else {
		snap.Err = fmt.Errorf("pod %s/%s not found", ref.Namespace, ref.Name)
	}
	return snap
}

// Events implements engine.Engine.
func (f *Fake) Events(ref resource.Ref) engine.Snapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	snap := engine.Snapshot{SessionID: f.sessionID, Kind: resource.Events, Namespace: ref.Namespace, Synced: true, Columns: objectEventColumns()}
	if o := f.findLocked(ref); o != nil {
		snap.Rows = slices.Clone(o.Events)
	}
	return snap
}

// Revisions implements engine.Engine.
func (f *Fake) Revisions(ref resource.Ref) engine.RevisionHistory {
	f.mu.Lock()
	defer f.mu.Unlock()
	ds := f.dataLocked()
	if ds == nil {
		return engine.RevisionHistory{Err: engine.ErrNoSession}
	}
	return engine.RevisionHistory{
		Synced: true,
		Items:  slices.Clone(ds.RevisionsData[ref]),
	}
}

// UsedBy implements engine.Engine.
func (f *Fake) UsedBy(ref resource.Ref) engine.UsedByResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	ds := f.dataLocked()
	if ds == nil {
		return engine.UsedByResult{Err: engine.ErrNoSession}
	}
	return engine.UsedByResult{
		Synced:     true,
		References: slices.Clone(ds.UsedByData[ref]),
	}
}

// Search implements engine.Engine.
func (f *Fake) Search(query, namespace string, limit int) engine.SearchResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	ds := f.dataLocked()
	if ds == nil {
		return engine.SearchResult{}
	}
	if limit <= 0 {
		limit = 200
	}
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return engine.SearchResult{CachedKinds: len(ds.Lists)}
	}
	kindByID := map[string]resource.Kind{}
	for _, k := range ds.Kinds {
		kindByID[k.ID()] = k
	}
	var hits []engine.SearchHit
	for id, list := range ds.Lists {
		if list == nil || list.Forbidden || list.Unsynced {
			continue
		}
		k, ok := kindByID[id]
		if !ok {
			continue
		}
		for _, o := range list.Objects {
			if namespace != "" && k.Namespaced && o.Row.Namespace != namespace {
				continue
			}
			score := 0
			matchIn, snippet := "", ""
			name := strings.ToLower(o.Row.Name)
			switch {
			case name == q:
				score, matchIn, snippet = 120, "name", o.Row.Name
			case strings.HasPrefix(name, q):
				score, matchIn, snippet = 90, "name", o.Row.Name
			case strings.Contains(name, q):
				score, matchIn, snippet = 60, "name", o.Row.Name
			}
			if score == 0 {
				for lk, lv := range o.Row.Labels {
					pair := lk + "=" + lv
					if strings.Contains(strings.ToLower(pair), q) {
						score, matchIn, snippet = 40, "label", pair
						break
					}
				}
			}
			if score == 0 {
				for _, c := range o.Row.Cells {
					if strings.Contains(strings.ToLower(c.Text), q) {
						score, matchIn, snippet = 30, "cell", c.Text
						break
					}
				}
			}
			if score > 0 {
				hits = append(hits, engine.SearchHit{
					Kind:    k,
					Ref:     resource.Ref{Kind: k.ID(), Namespace: o.Row.Namespace, Name: o.Row.Name, UID: o.Row.UID},
					MatchIn: matchIn,
					Snippet: snippet,
					Health:  o.Row.Health,
					Score:   score,
				})
			}
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].Ref.Name < hits[j].Ref.Name
	})
	res := engine.SearchResult{CachedKinds: len(ds.Lists)}
	if len(hits) > limit {
		res.Truncated = true
		hits = hits[:limit]
	}
	res.Hits = hits
	return res
}

// ExportIncidentBundle implements engine.Engine.
func (f *Fake) ExportIncidentBundle(_ context.Context, ref resource.Ref) (bundle.Result, error) {
	yml, err := f.YAML(ref)
	if err != nil {
		return bundle.Result{}, err
	}
	in := bundle.Input{
		Context:     f.active,
		GeneratedAt: f.now,
		Ref:         ref,
		YAML:        bundle.RedactText(yml),
		Findings:    f.Findings(ref),
	}
	return bundle.Result{Input: in, Markdown: bundle.RenderMarkdown(in)}, nil
}

// Details implements engine.Engine.
func (f *Fake) Details(ref resource.Ref) (render.Details, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o := f.findLocked(ref)
	if o == nil {
		return render.Details{}, fmt.Errorf("%s: not found", ref)
	}
	return o.Details, nil
}

// YAML implements engine.Engine.
func (f *Fake) YAML(ref resource.Ref) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o := f.findLocked(ref)
	if o == nil {
		return "", fmt.Errorf("%s: not found", ref)
	}
	if o.YAML == "" {
		return genericYAML(ref, o.Row), nil
	}
	return o.YAML, nil
}

// Describe implements engine.Engine.
func (f *Fake) Describe(ctx context.Context, ref resource.Ref) (string, error) {
	f.mu.Lock()
	delay, derr := f.describeDelay, f.describeErr
	f.mu.Unlock()
	if delay > 0 {
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return "", fmt.Errorf("describe %s: %w", ref, ctx.Err())
		case <-t.C:
		}
	}
	if derr != nil {
		return "", fmt.Errorf("describe %s: %w", ref, derr)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	o := f.findLocked(ref)
	if o == nil {
		return "", fmt.Errorf("describe %s: not found", ref)
	}
	if o.Describe != "" {
		return o.Describe, nil
	}
	return genericDescribe(ref, o), nil
}

// Actions implements engine.Engine. Write actions are hidden in read-only mode.
func (f *Fake) Actions(k resource.Kind) []action.Descriptor {
	f.mu.Lock()
	defer f.mu.Unlock()
	ds := f.dataLocked()
	if ds == nil {
		return nil
	}
	s, _ := f.sessionLocked()
	var out []action.Descriptor
	all := append(slices.Clone(ds.Actions[k.ID()]), f.pluginActionsLocked(k.ID())...)
	for _, d := range append(all, ds.Actions["*"]...) {
		if s.ReadOnly && d.Writes || strings.HasPrefix(d.ID, "internal.") || !f.plug.active(d.Source) {
			continue
		}
		out = append(out, d)
	}
	return out
}

// Plan implements engine.Engine.
func (f *Fake) Plan(ctx context.Context, actionID string, t action.Target) (action.Plan, error) {
	if err := ctx.Err(); err != nil {
		return action.Plan{}, fmt.Errorf("plan %s: %w", actionID, err)
	}
	f.mu.Lock()
	s, err := f.sessionLocked()
	if err != nil {
		f.mu.Unlock()
		return action.Plan{}, err
	}
	d, ok := f.descriptorLocked(t.Kind, actionID)
	fn := f.planFn
	f.mu.Unlock()
	if !ok {
		return action.Plan{}, fmt.Errorf("plan %s: unknown action for %s", actionID, t.Kind.ID())
	}
	if len(t.Refs) == 0 {
		return action.Plan{}, fmt.Errorf("plan %s: no target selected", actionID)
	}
	if fn != nil {
		return fn(ctx, d, t, s)
	}
	return f.defaultPlan(d, t, s), nil
}

// Execute implements engine.Engine.
func (f *Fake) Execute(ctx context.Context, p action.Plan) (action.Result, error) {
	if err := ctx.Err(); err != nil {
		return action.Result{}, fmt.Errorf("execute %s: %w", p.Action.ID, err)
	}
	if p.Blocked != "" {
		return action.Result{}, fmt.Errorf("execute %s: blocked: %s", p.Action.ID, p.Blocked)
	}
	f.mu.Lock()
	f.executed = append(f.executed, p)
	fn := f.execFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, p)
	}
	return f.defaultExecute(p)
}

// Close implements engine.Engine: every subscription channel is closed,
// every log stream stopped.
func (f *Fake) Close() {
	f.mu.Lock()
	streams := make([]*LogStream, 0, len(f.streams))
	for s := range f.streams {
		streams = append(streams, s)
	}
	if f.secTimer != nil {
		f.secTimer.Stop()
	}
	if f.plug != nil && f.plug.timer != nil {
		f.plug.timer.Stop()
	}
	f.mu.Unlock()
	for _, s := range streams {
		s.Close()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, s := range f.subs {
		close(s.ch)
		delete(f.subs, id)
	}
	f.closed = true
}

// ---- test helpers ---------------------------------------------------------

// SetRows replaces the rows (and columns when cols is non-nil) of a kind in
// the active context and notifies subscribers.
func (f *Fake) SetRows(kindID string, cols []render.Column, rows []render.Row) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.listLocked(kindID)
	if cols != nil {
		l.Columns = slices.Clone(cols)
	}
	objs := make([]*Object, len(rows))
	for i := range rows {
		objs[i] = &Object{Row: rows[i]}
	}
	l.Objects = objs
	f.notifyLocked(kindID)
}

// Upsert inserts or replaces (by UID) one row of a kind and notifies.
func (f *Fake) Upsert(kindID string, row render.Row) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.listLocked(kindID)
	for i, o := range l.Objects {
		if o.Row.UID != row.UID {
			continue
		}
		cp := *o
		cp.Row = row
		l.Objects[i] = &cp
		f.notifyLocked(kindID)
		return
	}
	l.Objects = append(l.Objects, &Object{Row: row})
	f.notifyLocked(kindID)
}

// UpsertObject inserts or replaces (by UID) a full object and notifies.
func (f *Fake) UpsertObject(kindID string, o Object) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.listLocked(kindID)
	for i, cur := range l.Objects {
		if cur.Row.UID == o.Row.UID {
			l.Objects[i] = &o
			f.notifyLocked(kindID)
			return
		}
	}
	l.Objects = append(l.Objects, &o)
	f.notifyLocked(kindID)
}

// Remove deletes a row by UID and notifies.
func (f *Fake) Remove(kindID string, uid types.UID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removeLocked(kindID, uid)
}

func (f *Fake) removeLocked(kindID string, uid types.UID) {
	l := f.listLocked(kindID)
	l.Objects = slices.DeleteFunc(slices.Clone(l.Objects), func(o *Object) bool { return o.Row.UID == uid })
	f.notifyLocked(kindID)
}

// SetCell replaces one cell (by column ID) of a row and notifies. The
// ResourceVersion of the row is bumped.
func (f *Fake) SetCell(kindID string, uid types.UID, colID string, c render.Cell) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setCellLocked(kindID, uid, colID, c)
}

func (f *Fake) setCellLocked(kindID string, uid types.UID, colID string, c render.Cell) {
	l := f.listLocked(kindID)
	idx := -1
	for i, col := range l.Columns {
		if col.ID == colID {
			idx = i
		}
	}
	if idx < 0 {
		return
	}
	for i, o := range l.Objects {
		if o.Row.UID != uid || idx >= len(o.Row.Cells) {
			continue
		}
		cp := *o
		cp.Row.Cells = slices.Clone(o.Row.Cells)
		cp.Row.Cells[idx] = c
		cp.Row.ResourceVersion = bumpRV(o.Row.ResourceVersion)
		if colID == "status" {
			cp.Row.Health = c.Health
		}
		l.Objects[i] = &cp
	}
	f.notifyLocked(kindID)
}

// Touch notifies the subscribers of a kind without changing anything.
func (f *Fake) Touch(kindID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notifyLocked(kindID)
}

// SetForbidden marks a kind as denied by RBAC in the active context.
func (f *Fake) SetForbidden(kindID string, v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listLocked(kindID).Forbidden = v
	f.notifyLocked(kindID)
}

// SetUnsynced marks a kind as still loading in the active context.
func (f *Fake) SetUnsynced(kindID string, v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listLocked(kindID).Unsynced = v
	f.notifyLocked(kindID)
}

// SetListError makes List fail for a kind in the active context.
func (f *Fake) SetListError(kindID string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listLocked(kindID).Err = err
	f.notifyLocked(kindID)
}

// SetNamespace implements engine.Engine.
func (f *Fake) SetNamespace(ns string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.namespace = ns
}

// ShownNamespace is the last one given to SetNamespace.
func (f *Fake) ShownNamespace() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.namespace
}

// SetNamespacesError makes Namespaces fail.
func (f *Fake) SetNamespacesError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nsErr = err
}

// SetSwitchError makes SwitchContext(name) fail (nil clears).
func (f *Fake) SetSwitchError(name string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.switchErr[name] = err
}

// SetDescribeError makes Describe fail (nil clears).
func (f *Fake) SetDescribeError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.describeErr = err
}

// SetDescribeDelay changes the Describe latency.
func (f *Fake) SetDescribeDelay(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.describeDelay = d
}

// SetObjectData sets the details, YAML and describe text of an object of the
// active context (empty values are left unchanged).
func (f *Fake) SetObjectData(ref resource.Ref, d *render.Details, yaml, describe string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o := f.findLocked(ref)
	if o == nil {
		return
	}
	if d != nil {
		o.Details = *d
	}
	if yaml != "" {
		o.YAML = yaml
	}
	if describe != "" {
		o.Describe = describe
	}
}

// SetActions replaces the actions of a kind ID ("*" for every kind).
func (f *Fake) SetActions(kindID string, ds []action.Descriptor) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if d := f.dataLocked(); d != nil {
		d.Actions[kindID] = slices.Clone(ds)
	}
}

// SetPlanFunc replaces the default planner (nil restores it).
func (f *Fake) SetPlanFunc(fn PlanFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.planFn = fn
}

// SetExecuteFunc replaces the default executor (nil restores it).
func (f *Fake) SetExecuteFunc(fn ExecuteFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.execFn = fn
}

// Executed returns the plans executed so far.
func (f *Fake) Executed() []action.Plan {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.executed)
}

// SubscriberCount returns the number of live subscriptions for a kind.
func (f *Fake) SubscriberCount(kindID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, s := range f.subs {
		if s.q.Kind.ID() == kindID {
			n++
		}
	}
	return n
}

// SessionID returns the current session ID.
func (f *Fake) SessionID() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessionID
}

// ---- internals -----------------------------------------------------------

func (f *Fake) dataLocked() *Dataset {
	if e, ok := f.contexts[f.active]; ok {
		return e.data
	}
	return nil
}

func (f *Fake) listLocked(kindID string) *List {
	ds := f.dataLocked()
	if ds == nil {
		return &List{}
	}
	l := ds.Lists[kindID]
	if l == nil {
		l = &List{Columns: genericColumns()}
		ds.Lists[kindID] = l
	}
	return l
}

func (f *Fake) findLocked(ref resource.Ref) *Object {
	ds := f.dataLocked()
	if ds == nil {
		return nil
	}
	l := ds.Lists[ref.Kind]
	if l == nil {
		return nil
	}
	for _, o := range l.Objects {
		if ref.UID != "" && o.Row.UID == ref.UID {
			return o
		}
		if o.Row.Name == ref.Name && o.Row.Namespace == ref.Namespace {
			return o
		}
	}
	return nil
}

func (f *Fake) descriptorLocked(k resource.Kind, id string) (action.Descriptor, bool) {
	ds := f.dataLocked()
	if ds == nil {
		return action.Descriptor{}, false
	}
	all := append(slices.Clone(ds.Actions[k.ID()]), f.pluginActionsLocked(k.ID())...)
	for _, d := range append(all, ds.Actions["*"]...) {
		if d.ID == id && f.plug.active(d.Source) {
			return d, true
		}
	}
	return action.Descriptor{}, false
}

func (f *Fake) notifyLocked(kindID string) {
	for _, s := range f.subs {
		if s.q.Kind.ID() != kindID {
			continue
		}
		select {
		case s.ch <- engine.Change{SessionID: f.sessionID}:
		default: // coalesced: a notification is already pending
		}
	}
}

func copyLabels(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func bumpRV(rv string) string {
	n := 0
	_, _ = fmt.Sscanf(rv, "%d", &n)
	return fmt.Sprintf("%d", n+1)
}

func shortKind(id string) string {
	switch id {
	case resource.Deployments.ID():
		return "deploy"
	case resource.StatefulSets.ID():
		return "sts"
	case resource.DaemonSets.ID():
		return "ds"
	case resource.ReplicaSets.ID():
		return "rs"
	case resource.Jobs.ID():
		return "job"
	case resource.Services.ID():
		return "svc"
	}
	return id
}

// selector is a minimal kubectl label selector: k=v, k==v, k!=v, k, !k.
type selector []requirement

type requirement struct {
	key, value string
	op         string // "=", "!=", "exists", "!exists"
}

func parseSelector(s string) selector {
	var out selector
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		switch {
		case part == "":
		case strings.Contains(part, "!="):
			k, v, _ := strings.Cut(part, "!=")
			out = append(out, requirement{key: strings.TrimSpace(k), value: strings.TrimSpace(v), op: "!="})
		case strings.Contains(part, "="):
			k, v, _ := strings.Cut(strings.Replace(part, "==", "=", 1), "=")
			out = append(out, requirement{key: strings.TrimSpace(k), value: strings.TrimSpace(v), op: "="})
		case strings.HasPrefix(part, "!"):
			out = append(out, requirement{key: part[1:], op: "!exists"})
		default:
			out = append(out, requirement{key: part, op: "exists"})
		}
	}
	return out
}

func (s selector) matches(labels map[string]string) bool {
	for _, r := range s {
		v, ok := labels[r.key]
		switch r.op {
		case "=":
			if !ok || v != r.value {
				return false
			}
		case "!=":
			if ok && v == r.value {
				return false
			}
		case "exists":
			if !ok {
				return false
			}
		case "!exists":
			if ok {
				return false
			}
		}
	}
	return true
}

// ErrForbidden is a convenience error for tests simulating RBAC denials.
var ErrForbidden = errors.New("forbidden")
