// Package problems finds what is failing in a cluster: crashing or stuck
// pods, unavailable workloads, failed jobs, unhealthy nodes, stuck volume
// claims, recent warning events and unhealthy well-known custom resources
// (Argo CD applications, cert-manager certificates, Flux, CloudNativePG…).
//
// Detection is a pure function of a snapshot of cached objects and a clock:
// no I/O, so it is cheap to run on every refresh and easy to test. It
// favours actionable signal over completeness: transient states get a grace
// period before they count, a workload is only reported when none of its
// pods already explains the problem, and each object is reported once, with
// its most severe problem and the most concrete reason available (exit
// code, scheduler message, condition message, last warning event).
package problems

import (
	"cmp"
	"slices"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Severity orders problems: Critical is broken now, Warning is degraded or
// at risk.
type Severity int

const (
	Warning Severity = iota + 1
	Critical
)

// String implements fmt.Stringer.
func (s Severity) String() string {
	if s == Critical {
		return "critical"
	}
	return "warning"
}

// Problem is one object that needs attention.
type Problem struct {
	// Ref is the object (its UID is set when known).
	Ref resource.Ref
	// Severity is the worst problem found on the object.
	Severity Severity
	// Status is a short label: "CrashLoopBackOff", "0/3 available",
	// "NotReady", "FailedMount".
	Status string
	// Message says why, on one line: last exit reason and code, scheduler
	// or condition message, last warning event. May be empty.
	Message string
	// Since is when the problem started, best effort (zero = unknown).
	Since time.Time
	// Owner is the top-level controller of the object (the Deployment of a
	// pod, the CronJob of a job), nil when it has none.
	Owner *resource.Ref
	// Restarts is the restart count of a pod's containers (0 otherwise).
	Restarts int32
	// ResourceVersion is the object's, when it is in the snapshot: it
	// changes whenever the object does.
	ResourceVersion string
	// Source is who found the problem: empty for Vigie, else a plugin.
	Source contrib.Source
}

// Summary counts problems by severity.
type Summary struct {
	Critical, Warning int
}

// Total is the number of problems.
func (s Summary) Total() int { return s.Critical + s.Warning }

// Summarize counts ps by severity.
func Summarize(ps []Problem) Summary {
	var s Summary
	for i := range ps {
		if ps[i].Severity == Critical {
			s.Critical++
		} else {
			s.Warning++
		}
	}
	return s
}

// Custom is a list of custom resources of one kind.
type Custom struct {
	Kind  resource.Kind
	Items []*unstructured.Unstructured
}

// Input is the snapshot to examine. Every list is optional; ReplicaSets
// and Jobs are also used to resolve the owner of pods.
type Input struct {
	Now                time.Time
	Pods               []*corev1.Pod
	ReplicaSets        []*appsv1.ReplicaSet
	Deployments        []*appsv1.Deployment
	StatefulSets       []*appsv1.StatefulSet
	DaemonSets         []*appsv1.DaemonSet
	Jobs               []*batchv1.Job
	HPAs               []*autoscalingv2.HorizontalPodAutoscaler
	PDBs               []*policyv1.PodDisruptionBudget
	Nodes              []*corev1.Node
	PVCs               []*corev1.PersistentVolumeClaim
	ValidatingWebhooks []*admissionv1.ValidatingWebhookConfiguration
	MutatingWebhooks   []*admissionv1.MutatingWebhookConfiguration
	Services           []*corev1.Service
	Endpoints          []*corev1.Endpoints //nolint:staticcheck // still written by every supported cluster
	Events             []*corev1.Event
	Custom             []Custom
	// NodeUsage is the live usage of nodes by name (optional): memory,
	// CPU and disk saturation are reported on the node (ADR 0010).
	NodeUsage map[string]NodeUsage
	// Volumes is the fill of persistent volume claims (optional): a claim
	// nearly full is reported on the claim.
	Volumes []VolumeUsage
	// Unlisted are the kind IDs whose list is unavailable (RBAC): events
	// about their objects are kept even though the objects are not in
	// the snapshot.
	Unlisted map[string]bool
}

// NodeUsage is the live usage of one node, against its allocatable or
// capacity. Zero values mean unknown (not checked).
type NodeUsage struct {
	// CPUAvgMilli is the average CPU usage over the last 5 minutes (a
	// short spike is not saturation).
	CPUAvgMilli, CPUAllocMilli       int64
	MemoryBytes, MemAllocBytes       int64
	DiskUsedBytes, DiskCapacityBytes int64
}

// VolumeUsage is the fill of one persistent volume claim.
type VolumeUsage struct {
	Namespace, PVC           string
	UsedBytes, CapacityBytes int64
	// OnNodeDisk: the claim is a directory of the disk of a node (hostPath,
	// local-path), whose figures these are. The node is what is full.
	OnNodeDisk bool
}

// Saturation thresholds, in percent (ADR 0010).
const (
	NodeMemoryWarnPercent     = 90
	NodeMemoryCriticalPercent = 97
	NodeCPUWarnPercent        = 90 // 5-minute average; never critical
	DiskWarnPercent           = 85
	DiskCriticalPercent       = 95
	VolumeWarnPercent         = 90
	VolumeCriticalPercent     = 97
)

// Options tune detection. The zero value uses the defaults.
type Options struct {
	// Grace is how long a transient state (Pending, ContainerCreating, not
	// ready, rollout) may last before it counts. Default 3 minutes.
	Grace time.Duration
	// RestartWindow is how recent a container restart must be to count
	// for a pod that is running again. Default 1 hour.
	RestartWindow time.Duration
	// EventWindow is how recent a warning event must be to count.
	// Default 15 minutes.
	EventWindow time.Duration
}

// Default thresholds.
const (
	DefaultGrace         = 3 * time.Minute
	DefaultRestartWindow = time.Hour
	DefaultEventWindow   = 15 * time.Minute
)

func (o Options) withDefaults() Options {
	if o.Grace <= 0 {
		o.Grace = DefaultGrace
	}
	if o.RestartWindow <= 0 {
		o.RestartWindow = DefaultRestartWindow
	}
	if o.EventWindow <= 0 {
		o.EventWindow = DefaultEventWindow
	}
	return o
}

// Detect returns the problems of in, worst first (see Compare).
func Detect(in Input, opts Options) []Problem {
	d := newDetector(in, opts.withDefaults())
	d.pods()
	d.deployments()
	d.statefulSets()
	d.daemonSets()
	d.jobs()
	d.hpas()
	d.pdbs()
	d.nodes()
	d.pvcs()
	d.webhooks()
	d.saturation()
	d.custom()
	d.events()
	out := make([]Problem, 0, len(d.found))
	for k, p := range d.found {
		p.ResourceVersion = d.exists[k]
		out = append(out, *p)
	}
	slices.SortFunc(out, Compare)
	return out
}

// Merge adds problems found by others (plugins) to the detected ones. Each
// object stays reported once, with its most severe problem; at the same
// severity the one already there wins (Vigie's own).
func Merge(detected, extra []Problem) []Problem {
	if len(extra) == 0 {
		return detected
	}
	out := slices.Clone(detected)
	at := make(map[objKey]int, len(out))
	for i, p := range out {
		at[objKey{p.Ref.Kind, p.Ref.Namespace, p.Ref.Name}] = i
	}
	for _, p := range extra {
		k := objKey{p.Ref.Kind, p.Ref.Namespace, p.Ref.Name}
		i, known := at[k]
		switch {
		case !known:
			at[k] = len(out)
			out = append(out, p)
		case p.Severity > out[i].Severity:
			p.Owner, p.Restarts, p.ResourceVersion = out[i].Owner, out[i].Restarts, out[i].ResourceVersion
			if p.Ref.UID == "" {
				p.Ref.UID = out[i].Ref.UID
			}
			out[i] = p
		}
	}
	slices.SortFunc(out, Compare)
	return out
}

// Compare orders problems: critical first, then by namespace, kind and
// name. The order does not depend on time, so a refreshed list keeps its
// rows in place.
func Compare(a, b Problem) int {
	return cmp.Or(
		cmp.Compare(b.Severity, a.Severity),
		cmp.Compare(a.Ref.Namespace, b.Ref.Namespace),
		cmp.Compare(kindRank(a.Ref.Kind), kindRank(b.Ref.Kind)),
		cmp.Compare(a.Ref.Kind, b.Ref.Kind),
		cmp.Compare(a.Ref.Name, b.Ref.Name),
	)
}

// kindRank lists infrastructure first (a NotReady node explains the rest),
// then workloads before their pods.
func kindRank(id string) int {
	switch id {
	case resource.Nodes.ID(), resource.ValidatingWebhookConfigurations.ID(), resource.MutatingWebhookConfigurations.ID():
		return 0
	case resource.Deployments.ID(), resource.StatefulSets.ID(), resource.DaemonSets.ID():
		return 1
	case resource.CronJobs.ID(), resource.Jobs.ID():
		return 2
	case resource.Pods.ID():
		return 3
	case resource.PersistentVolumeClaims.ID():
		return 4
	default:
		return 5
	}
}

type objKey struct {
	kind, ns, name string
}

type detector struct {
	in   Input
	opts Options
	now  time.Time

	found map[objKey]*Problem
	// owners resolves controller UIDs (ReplicaSets, Jobs) to their own
	// controller, to report a pod under its Deployment or CronJob.
	rsOwner  map[types.UID]*resource.Ref
	jobOwner map[types.UID]*resource.Ref
	// podsOf counts the reported pods of each top-level controller: a
	// workload is only reported itself when none of its pods is.
	podsOf map[objKey]int
	// warnings indexes the recent warning events by involved object.
	warnings map[objKey]*corev1.Event
	// exists records the objects of the snapshot (with their resource
	// version), to drop events about objects that are gone.
	exists map[objKey]string
	// podOwners is the top-level controller of each pod (by pod key) and
	// newestPod the creation time of the newest pod of each controller.
	podOwners map[objKey]*resource.Ref
	newestPod map[objKey]time.Time
	// podDirect is the direct controller of each pod (its ReplicaSet or
	// Job), to match a pod event against a reported Job.
	podDirect map[objKey]*resource.Ref
	// settling marks the controllers with a pod that is still starting or
	// just turned unready: the workload gets the same grace as the pod.
	settling map[objKey]bool
	// held are the objects a detector deliberately left out while they
	// settle (within a grace period): their warning events are left out
	// too, or the grace would never apply.
	held map[objKey]bool
}

func newDetector(in Input, opts Options) *detector {
	d := &detector{
		in: in, opts: opts, now: in.Now,
		found:    map[objKey]*Problem{},
		rsOwner:  map[types.UID]*resource.Ref{},
		jobOwner: map[types.UID]*resource.Ref{},
		podsOf:   map[objKey]int{},
		warnings: map[objKey]*corev1.Event{},
		exists:   map[objKey]string{},

		podOwners: map[objKey]*resource.Ref{},
		newestPod: map[objKey]time.Time{},
		podDirect: map[objKey]*resource.Ref{},
		settling:  map[objKey]bool{},
		held:      map[objKey]bool{},
	}
	if d.now.IsZero() {
		d.now = time.Now()
	}
	for _, rs := range in.ReplicaSets {
		if o := controllerRef(rs.Namespace, rs.OwnerReferences); o != nil {
			d.rsOwner[rs.UID] = o
		}
	}
	for _, j := range in.Jobs {
		if o := controllerRef(j.Namespace, j.OwnerReferences); o != nil {
			d.jobOwner[j.UID] = o
		}
	}
	for _, p := range in.Pods {
		o := d.podOwner(p)
		if o == nil {
			continue
		}
		pk := objKey{resource.Pods.ID(), p.Namespace, p.Name}
		d.podOwners[pk] = o
		d.podDirect[pk] = controllerRef(p.Namespace, p.OwnerReferences)
		ok := objKey{o.Kind, o.Namespace, o.Name}
		if t := p.CreationTimestamp.Time; t.After(d.newestPod[ok]) {
			d.newestPod[ok] = t
		}
		if d.podSettling(p) {
			d.settling[ok] = true
		}
	}
	d.indexExisting()
	for _, e := range in.Events {
		if e.Type != corev1.EventTypeWarning || d.now.Sub(eventTime(e)) > opts.EventWindow {
			continue
		}
		k := involvedKey(e)
		if cur, ok := d.warnings[k]; !ok || eventTime(e).After(eventTime(cur)) {
			d.warnings[k] = e
		}
	}
	return d
}

func (d *detector) indexExisting() {
	add := func(kind resource.Kind, o metav1.Object) {
		d.exists[objKey{kind.ID(), o.GetNamespace(), o.GetName()}] = o.GetResourceVersion()
	}
	for _, o := range d.in.Pods {
		add(resource.Pods, o)
	}
	for _, o := range d.in.ReplicaSets {
		add(resource.ReplicaSets, o)
	}
	for _, o := range d.in.Deployments {
		add(resource.Deployments, o)
	}
	for _, o := range d.in.StatefulSets {
		add(resource.StatefulSets, o)
	}
	for _, o := range d.in.DaemonSets {
		add(resource.DaemonSets, o)
	}
	for _, o := range d.in.Jobs {
		add(resource.Jobs, o)
	}
	for _, o := range d.in.HPAs {
		add(resource.HorizontalPodAutoscalers, o)
	}
	for _, o := range d.in.PDBs {
		add(resource.PodDisruptionBudgets, o)
	}
	for _, o := range d.in.Nodes {
		add(resource.Nodes, o)
	}
	for _, o := range d.in.PVCs {
		add(resource.PersistentVolumeClaims, o)
	}
	for _, o := range d.in.ValidatingWebhooks {
		add(resource.ValidatingWebhookConfigurations, o)
	}
	for _, o := range d.in.MutatingWebhooks {
		add(resource.MutatingWebhookConfigurations, o)
	}
	for _, c := range d.in.Custom {
		for _, o := range c.Items {
			add(c.Kind, o)
		}
	}
}

// report records p, keeping the most severe problem of each object.
func (d *detector) report(p Problem) {
	k := objKey{p.Ref.Kind, p.Ref.Namespace, p.Ref.Name}
	if cur, ok := d.found[k]; ok && cur.Severity >= p.Severity {
		return
	}
	d.found[k] = &p
}

// warning returns the latest recent warning event about an object.
func (d *detector) warning(kind resource.Kind, ns, name string) *corev1.Event {
	return d.warnings[objKey{kind.ID(), ns, name}]
}

// pastGrace reports whether a state that started at since has lasted
// longer than the grace period (unknown start: yes).
func (d *detector) pastGrace(since time.Time) bool {
	return since.IsZero() || d.now.Sub(since) >= d.opts.Grace
}

func ref(kind resource.Kind, ns, name string, uid types.UID) resource.Ref {
	return resource.Ref{Kind: kind.ID(), Namespace: ns, Name: name, UID: uid}
}

// ---- events ------------------------------------------------------------------------------

// events reports recent warning events about objects that have no other
// problem (probe failures on a running pod, FailedMount, HPA metrics…).
func (d *detector) events() {
	for k, e := range d.warnings {
		if _, done := d.found[k]; done || d.held[k] {
			continue
		}
		// Objects of a listed kind that are gone: the event is stale.
		if _, ok := d.exists[k]; listedKind(k.kind) && !d.in.Unlisted[k.kind] && !ok {
			continue
		}
		// Pods of a reported workload: the workload row is enough.
		if k.kind == resource.Pods.ID() && d.podOwnerReported(k) {
			continue
		}
		p := Problem{
			Ref:      resource.Ref{Kind: k.kind, Namespace: k.ns, Name: k.name, UID: e.InvolvedObject.UID},
			Severity: Warning,
			Status:   e.Reason,
			Message:  eventMessage(e),
			Since:    eventFirstTime(e),
		}
		if k.kind == resource.Pods.ID() {
			p.Owner = d.podOwnerByName(k.ns, k.name)
		}
		d.found[k] = &p
	}
}

// podOwnerReported reports whether the pod's top-level controller, or
// its direct one (the Job of a CronJob's pod), is reported.
func (d *detector) podOwnerReported(k objKey) bool {
	for _, o := range []*resource.Ref{d.podOwnerByName(k.ns, k.name), d.podDirect[k]} {
		if o == nil {
			continue
		}
		if _, ok := d.found[objKey{o.Kind, o.Namespace, o.Name}]; ok {
			return true
		}
	}
	return false
}

// hold records an object left out while it settles (see held).
func (d *detector) hold(kind resource.Kind, ns, name string) {
	d.held[objKey{kind.ID(), ns, name}] = true
}

// podSettling reports whether a pod is starting (pending within the
// grace period) or turned unready within the grace period.
func (d *detector) podSettling(p *corev1.Pod) bool {
	if p.DeletionTimestamp != nil || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
		return false
	}
	if p.Status.Phase == corev1.PodPending && !d.pastGrace(p.CreationTimestamp.Time) {
		return true
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status != corev1.ConditionTrue && !c.LastTransitionTime.IsZero() && !d.pastGrace(c.LastTransitionTime.Time) {
			return true
		}
	}
	return false
}

func (d *detector) podOwnerByName(ns, name string) *resource.Ref {
	return d.podOwners[objKey{resource.Pods.ID(), ns, name}]
}

// listedKind reports whether the snapshot holds every object of the kind,
// so an event about a missing object is stale.
func listedKind(id string) bool {
	switch id {
	case resource.Pods.ID(), resource.Deployments.ID(), resource.StatefulSets.ID(), resource.DaemonSets.ID(),
		resource.ReplicaSets.ID(), resource.Jobs.ID(),
		resource.HorizontalPodAutoscalers.ID(), resource.PodDisruptionBudgets.ID(),
		resource.Nodes.ID(), resource.PersistentVolumeClaims.ID():
		return true
	}
	return false
}

func involvedKey(e *corev1.Event) objKey {
	o := e.InvolvedObject
	return objKey{kindID(o.APIVersion, o.Kind), o.Namespace, o.Name}
}

// eventTime is the last time the event was observed.
func eventTime(e *corev1.Event) time.Time {
	switch {
	case e.Series != nil && !e.Series.LastObservedTime.IsZero():
		return e.Series.LastObservedTime.Time
	case !e.LastTimestamp.IsZero():
		return e.LastTimestamp.Time
	case !e.EventTime.IsZero():
		return e.EventTime.Time
	case !e.FirstTimestamp.IsZero():
		return e.FirstTimestamp.Time
	}
	return e.CreationTimestamp.Time
}

func eventFirstTime(e *corev1.Event) time.Time {
	switch {
	case !e.FirstTimestamp.IsZero():
		return e.FirstTimestamp.Time
	case !e.EventTime.IsZero():
		return e.EventTime.Time
	}
	return e.CreationTimestamp.Time
}

func eventCount(e *corev1.Event) int32 {
	if e.Series != nil && e.Series.Count > 0 {
		return e.Series.Count
	}
	return e.Count
}

// eventMessage is the event message, with its repeat count when > 1.
func eventMessage(e *corev1.Event) string {
	msg := oneLine(e.Message)
	if n := eventCount(e); n > 1 {
		msg += " (×" + itoa(int64(n)) + ")"
	}
	return msg
}
