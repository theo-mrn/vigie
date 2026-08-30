package engine

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Drill returns the query to open when the user presses Enter on an object.
func (e *engine) Drill(ref resource.Ref) (Query, bool) {
	st, _ := e.current()
	if st == nil {
		return Query{}, false
	}
	pods := st.kind(resource.Pods)
	title := func(k resource.Kind) string { return shortName(k) + "/" + ref.Name }
	switch ref.Kind {
	case resource.Nodes.ID():
		return Query{Kind: pods, Namespace: AllNamespaces, NodeName: ref.Name, Title: title(resource.Nodes)}, true
	case resource.Namespaces.ID():
		return Query{Kind: pods, Namespace: ref.Name, Title: title(resource.Namespaces)}, true
	case resource.CronJobs.ID():
		uid := ref.UID
		if uid == "" {
			_, obj, err := e.object(st, ref)
			if err != nil {
				return Query{}, false
			}
			m, err := meta.Accessor(obj)
			if err != nil {
				return Query{}, false
			}
			uid = m.GetUID()
		}
		return Query{Kind: st.kind(resource.Jobs), Namespace: ref.Namespace, OwnerUID: uid, Title: title(resource.CronJobs)}, true
	}

	k, obj, err := e.object(st, ref)
	if err != nil {
		return Query{}, false
	}
	q := Query{Kind: pods, Namespace: ref.Namespace, Title: title(k)}
	switch o := obj.(type) {
	case *appsv1.Deployment:
		// Pods are owned by ReplicaSets, not by the Deployment: selector only.
		return withSelector(q, o.Spec.Selector, "")
	case *appsv1.StatefulSet:
		return withSelector(q, o.Spec.Selector, o.UID)
	case *appsv1.DaemonSet:
		return withSelector(q, o.Spec.Selector, o.UID)
	case *appsv1.ReplicaSet:
		return withSelector(q, o.Spec.Selector, o.UID)
	case *batchv1.Job:
		return withSelector(q, o.Spec.Selector, o.UID)
	case *corev1.Service:
		if len(o.Spec.Selector) == 0 {
			return Query{}, false // no selector: endpoints are managed by hand
		}
		q.LabelSelector = labels.SelectorFromSet(o.Spec.Selector).String()
		return q, true
	default:
		return Query{}, false
	}
}

// withSelector filters q by a workload selector, falling back to owner
// references when the selector is missing or matches everything.
func withSelector(q Query, sel *metav1.LabelSelector, owner types.UID) (Query, bool) {
	if sel != nil {
		if s, err := metav1.LabelSelectorAsSelector(sel); err == nil && !s.Empty() {
			q.LabelSelector = s.String()
			return q, true
		}
	}
	if owner == "" {
		return Query{}, false
	}
	q.OwnerUID = owner
	return q, true
}

// shortName is the kubectl short name used in breadcrumbs ("deploy").
func shortName(k resource.Kind) string {
	for _, b := range resource.Builtins() {
		if b.ID() == k.ID() && len(b.Aliases) > 0 {
			return b.Aliases[0]
		}
	}
	if len(k.Aliases) > 0 {
		return k.Aliases[0]
	}
	if k.Singular != "" {
		return k.Singular
	}
	return k.GVR.Resource
}

// containerColumns are the columns of the Containers view.
var containerColumns = []render.Column{
	{ID: "name", Title: "NAME", MinWidth: 16, Flex: 2},
	{ID: "type", Title: "TYPE", MinWidth: 9},
	{ID: "image", Title: "IMAGE", MinWidth: 20, Flex: 3},
	{ID: "ready", Title: "READY", MinWidth: 5},
	{ID: "state", Title: "STATE", MinWidth: 12, Flex: 1},
	{ID: "restarts", Title: "RESTARTS", MinWidth: 8, Align: render.AlignRight},
	{ID: "ports", Title: "PORTS", MinWidth: 10, Flex: 1},
	{ID: "last", Title: "LAST STATE", MinWidth: 14, Flex: 1, Wide: true},
	{ID: "age", Title: "AGE", MinWidth: 6, Align: render.AlignRight, Type: render.ColumnAge},
}

// Container types shown in the TYPE column.
const (
	containerInit      = "init"
	containerSidecar   = "sidecar"
	containerMain      = "main"
	containerEphemeral = "ephemeral"
)

// Containers lists the init, regular and ephemeral containers of a pod.
func (e *engine) Containers(ref resource.Ref) Snapshot {
	st, id := e.current()
	snap := Snapshot{SessionID: id, Kind: resource.Containers, Namespace: ref.Namespace, Columns: containerColumns}
	if st == nil {
		snap.Err = ErrNoSession
		return snap
	}
	if ref.Kind != resource.Pods.ID() {
		snap.Err = fmt.Errorf("containers: %s is not a pod", ref)
		return snap
	}
	cst := st.sess.Cache().Status(st.kind(resource.Pods), ref.Namespace)
	snap.Synced, snap.Forbidden, snap.Err = cst.Synced, cst.Forbidden, cst.Err
	_, obj, err := e.object(st, ref)
	if err != nil {
		if snap.Err == nil && snap.Synced {
			snap.Err = err
		}
		return snap
	}
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		snap.Err = fmt.Errorf("containers: unexpected object %T", obj)
		return snap
	}
	snap.Rows = ContainerRows(pod, e.now())
	return snap
}

// ContainerRows renders the containers of a pod with containerColumns.
func ContainerRows(pod *corev1.Pod, now time.Time) []render.Row {
	statuses := map[string]corev1.ContainerStatus{}
	for _, list := range [][]corev1.ContainerStatus{
		pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses, pod.Status.EphemeralContainerStatuses,
	} {
		for _, s := range list {
			statuses[s.Name] = s
		}
	}
	podRef := resource.Ref{Kind: resource.Pods.ID(), Namespace: pod.Namespace, Name: pod.Name, UID: pod.UID}
	var rows []render.Row
	add := func(c *corev1.Container, typ string) {
		s, hasStatus := statuses[c.Name]
		rows = append(rows, containerRow(podRef, c, typ, s, hasStatus, now))
	}
	for i := range pod.Spec.InitContainers {
		c := &pod.Spec.InitContainers[i]
		typ := containerInit
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			typ = containerSidecar
		}
		add(c, typ)
	}
	for i := range pod.Spec.Containers {
		add(&pod.Spec.Containers[i], containerMain)
	}
	for i := range pod.Spec.EphemeralContainers {
		c := corev1.Container(pod.Spec.EphemeralContainers[i].EphemeralContainerCommon)
		add(&c, containerEphemeral)
	}
	return rows
}

func containerRow(pod resource.Ref, c *corev1.Container, typ string, s corev1.ContainerStatus, hasStatus bool, now time.Time) render.Row {
	ref := resource.ContainerRef(pod, c.Name)
	state, stateHealth, started := containerState(s, hasStatus, typ)
	ready := s.Ready
	readyHealth := render.HealthBad
	switch {
	case ready:
		readyHealth = render.HealthOK
	case typ == containerInit && s.State.Terminated != nil && s.State.Terminated.ExitCode == 0:
		readyHealth = render.HealthDone
	case stateHealth == render.HealthWarn:
		readyHealth = render.HealthWarn
	}
	health := stateHealth
	if health == render.HealthOK && !ready {
		health = render.HealthWarn
	}
	restarts := render.Cell{Text: strconv.Itoa(int(s.RestartCount))}
	if s.RestartCount > 0 {
		restarts.Health = render.HealthWarn
	}
	return render.Row{
		UID: ref.UID, Namespace: pod.Namespace, Name: ref.Name, Created: started, Health: health,
		Cells: []render.Cell{
			{Text: c.Name, Attr: render.AttrEmphasis},
			{Text: typ, Attr: render.AttrMuted},
			{Text: c.Image, Attr: render.AttrCode},
			{Text: strconv.FormatBool(ready), Health: readyHealth},
			{Text: state, Health: stateHealth},
			restarts,
			{Text: ports(c.Ports), Attr: render.AttrCode},
			lastState(s),
			render.Text(render.FormatAge(started, now)),
		},
	}
}

// badWaitingReasons are waiting reasons that need attention.
var badWaitingReasons = map[string]bool{
	"CrashLoopBackOff": true, "ErrImagePull": true, "ImagePullBackOff": true, "InvalidImageName": true,
	"CreateContainerConfigError": true, "CreateContainerError": true, "RunContainerError": true,
	"ErrImageNeverPull": true, "PreStartHookError": true, "PostStartHookError": true,
}

func containerState(s corev1.ContainerStatus, hasStatus bool, typ string) (text string, h render.Health, started time.Time) {
	switch {
	case !hasStatus:
		return "Waiting", render.HealthWarn, time.Time{}
	case s.State.Running != nil:
		h := render.HealthOK
		if typ == containerInit {
			h = render.HealthWarn // a plain init container still running
		}
		return "Running", h, s.State.Running.StartedAt.Time
	case s.State.Terminated != nil:
		t := s.State.Terminated
		reason := t.Reason
		if reason == "" {
			reason = "Terminated"
		}
		if t.ExitCode == 0 {
			return reason, render.HealthDone, t.StartedAt.Time
		}
		return fmt.Sprintf("%s (exit %d)", reason, t.ExitCode), render.HealthBad, t.StartedAt.Time
	case s.State.Waiting != nil:
		reason := s.State.Waiting.Reason
		if reason == "" {
			reason = "Waiting"
		}
		if badWaitingReasons[reason] {
			return reason, render.HealthBad, time.Time{}
		}
		return reason, render.HealthWarn, time.Time{}
	default:
		return "Waiting", render.HealthWarn, time.Time{}
	}
}

func lastState(s corev1.ContainerStatus) render.Cell {
	t := s.LastTerminationState.Terminated
	if t == nil {
		return render.Cell{Text: "<none>", Attr: render.AttrMuted}
	}
	reason := t.Reason
	if reason == "" {
		reason = "Terminated"
	}
	c := render.Cell{Text: fmt.Sprintf("%s (exit %d)", reason, t.ExitCode)}
	if t.ExitCode != 0 {
		c.Health = render.HealthBad
	}
	return c
}

func ports(ps []corev1.ContainerPort) string {
	if len(ps) == 0 {
		return "<none>"
	}
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		proto := p.Protocol
		if proto == "" {
			proto = corev1.ProtocolTCP
		}
		s := strconv.Itoa(int(p.ContainerPort)) + "/" + string(proto)
		if p.Name != "" {
			s = p.Name + ":" + s
		}
		out = append(out, s)
	}
	return strings.Join(out, ",")
}

// Events lists the events about ref, newest first, from cache.
func (e *engine) Events(ref resource.Ref) Snapshot {
	st, id := e.current()
	snap := Snapshot{SessionID: id, Kind: resource.Events, Namespace: ref.Namespace}
	if st == nil {
		snap.Err = ErrNoSession
		return snap
	}
	evKind := st.kind(resource.Events)
	snap.Kind = evKind
	rr, gen := e.renderer(st, evKind)
	snap.Columns = rr.Columns()

	targetKind := ""
	if k, ok := st.kindByID(ref.Kind); ok {
		targetKind = k.GVK.Kind
	}
	// Events of cluster-scoped objects (nodes…) live in any namespace.
	objs, cst := st.sess.Cache().ListWithStatus(evKind, ref.Namespace)
	snap.Synced, snap.Forbidden, snap.Err = cst.Synced, cst.Forbidden, cst.Err
	type timed struct {
		obj  runtime.Object
		when time.Time
		name string
	}
	var matched []timed
	for _, o := range objs {
		ev, ok := o.(*corev1.Event)
		if !ok || !eventMatches(&ev.InvolvedObject, ref, targetKind) {
			continue
		}
		matched = append(matched, timed{obj: o, when: eventTime(ev), name: ev.Name})
	}
	sort.SliceStable(matched, func(i, j int) bool {
		if !matched[i].when.Equal(matched[j].when) {
			return matched[i].when.After(matched[j].when)
		}
		return matched[i].name < matched[j].name
	})
	sorted := make([]runtime.Object, len(matched))
	for i := range matched {
		sorted[i] = matched[i].obj
	}
	snap.Rows = st.rowCache(evKind.ID(), gen).render(rr, sorted, e.now())
	return snap
}

// eventMatches reports whether an event is about ref: same UID, or same
// kind/namespace/name when either UID is unknown.
func eventMatches(io *corev1.ObjectReference, ref resource.Ref, kind string) bool {
	if ref.UID != "" && io.UID != "" {
		return io.UID == ref.UID
	}
	if io.Name != ref.Name || io.Namespace != ref.Namespace {
		return false
	}
	return kind == "" || io.Kind == kind
}

// eventTime is the last time an event was observed.
func eventTime(ev *corev1.Event) time.Time {
	t := ev.LastTimestamp.Time
	if ev.Series != nil && ev.Series.LastObservedTime.After(t) {
		t = ev.Series.LastObservedTime.Time
	}
	if ev.EventTime.After(t) {
		t = ev.EventTime.Time
	}
	if t.IsZero() {
		t = ev.FirstTimestamp.Time
	}
	if t.IsZero() {
		t = ev.CreationTimestamp.Time
	}
	return t
}
