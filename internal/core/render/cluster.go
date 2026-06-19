package render

import (
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// --- Nodes -----------------------------------------------------------------

const (
	nodeRolePrefix = "node-role.kubernetes.io/"
	nodeRoleLabel  = "kubernetes.io/role"
)

type nodeRenderer struct{}

// Columns implements Renderer.
func (nodeRenderer) Columns() []Column { return nodeColumns() }

func nodeColumns() []Column {
	return []Column{
		nameColumn(),
		column("status", "STATUS", 8, 1),
		column("roles", "ROLES", 6, 1),
		ageColumn(),
		column("version", "VERSION", 8, 0),
		wideColumn(column("internal-ip", "INTERNAL-IP", 11, 0)),
		wideColumn(column("external-ip", "EXTERNAL-IP", 11, 0)),
		wideColumn(column("os-image", "OS-IMAGE", 10, 1)),
		wideColumn(column("kernel-version", "KERNEL-VERSION", 14, 0)),
		wideColumn(column("container-runtime", "CONTAINER-RUNTIME", 17, 0)),
	}
}

// nodeStatus is kubectl's node STATUS ("Ready", "NotReady,SchedulingDisabled",
// "Unknown") with its health.
func nodeStatus(n *corev1.Node) (string, Health) {
	status, h := "Unknown", HealthBad
	for i := range n.Status.Conditions {
		c := &n.Status.Conditions[i]
		if c.Type != corev1.NodeReady {
			continue
		}
		if c.Status == corev1.ConditionTrue {
			status, h = "Ready", HealthOK
		} else {
			status, h = "NotReady", HealthBad
		}
	}
	if n.Spec.Unschedulable {
		status += ",SchedulingDisabled"
		if h == HealthOK {
			h = HealthWarn
		}
	}
	if h == HealthOK {
		for i := range n.Status.Conditions {
			c := &n.Status.Conditions[i]
			if c.Type != corev1.NodeReady && c.Status == corev1.ConditionTrue && negativeCondition(string(c.Type)) {
				h = HealthWarn // pressure conditions
			}
		}
	}
	return status, h
}

// nodeRoles is kubectl's findNodeRoles, sorted.
func nodeRoles(n *corev1.Node) string {
	var roles []string
	for k, v := range n.Labels {
		switch {
		case strings.HasPrefix(k, nodeRolePrefix):
			if role := strings.TrimPrefix(k, nodeRolePrefix); role != "" {
				roles = append(roles, role)
			}
		case k == nodeRoleLabel && v != "":
			roles = append(roles, v)
		}
	}
	slices.Sort(roles)
	roles = slices.Compact(roles)
	return strings.Join(roles, ",")
}

func nodeAddress(n *corev1.Node, t corev1.NodeAddressType) string {
	for _, a := range n.Status.Addresses {
		if a.Type == t {
			return a.Address
		}
	}
	return ""
}

func unknownIfEmpty(s string) string {
	if s == "" {
		return "<unknown>"
	}
	return s
}

// Row implements Renderer.
func (nodeRenderer) Row(obj runtime.Object, now time.Time) Row {
	n, ok := asTyped[corev1.Node](obj)
	if !ok {
		return fallbackRow(obj, nodeColumns(), now)
	}
	status, h := nodeStatus(n)
	info := &n.Status.NodeInfo
	row := baseRow(&n.ObjectMeta, 10)
	row.Cells = append(row.Cells,
		Text(n.Name),
		Cell{Text: status, Health: h},
		textOrNone(nodeRoles(n)),
		ageCell(row.Created, now),
		Text(info.KubeletVersion),
		codeCell(nodeAddress(n, corev1.NodeInternalIP)),
		codeCell(nodeAddress(n, corev1.NodeExternalIP)),
		Text(unknownIfEmpty(info.OSImage)),
		Text(unknownIfEmpty(info.KernelVersion)),
		Text(unknownIfEmpty(info.ContainerRuntimeVersion)),
	)
	row.Health = h
	return row
}

// Details implements Renderer.
func (nodeRenderer) Details(obj runtime.Object) Details {
	n, ok := asTyped[corev1.Node](obj)
	if !ok {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(&n.ObjectMeta)...)
	status, h := nodeStatus(n)
	var st fields
	st.addHealth("Status", status, h)
	st.add("Roles", nodeRoles(n))
	for _, a := range n.Status.Addresses {
		st.addAttr(string(a.Type), a.Address, AttrCode)
	}
	st.addAttr("Pod CIDR", strings.Join(n.Spec.PodCIDRs, ", "), AttrCode)
	st.addAttr("Provider ID", n.Spec.ProviderID, AttrCode|AttrMuted)
	b.section("Status", st)

	conds := make([]cond, 0, len(n.Status.Conditions))
	for _, c := range n.Status.Conditions {
		conds = append(conds, cond{string(c.Type), string(c.Status), c.Reason, c.Message})
	}
	b.add(conditionsSection(conds))

	var res fields
	for _, k := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourcePods, corev1.ResourceEphemeralStorage} {
		c, okc := n.Status.Capacity[k]
		a, oka := n.Status.Allocatable[k]
		if !okc && !oka {
			continue
		}
		res.add(string(k), a.String()+" allocatable / "+c.String()+" capacity")
	}
	b.section("Resources", res)

	info := &n.Status.NodeInfo
	var sys fields
	sys.add("Kubelet", info.KubeletVersion)
	sys.add("OS image", info.OSImage)
	sys.add("Kernel", info.KernelVersion)
	sys.add("Container runtime", info.ContainerRuntimeVersion)
	sys.add("Architecture", info.OperatingSystem+"/"+info.Architecture)
	b.section("System", sys)

	var taints fields
	for _, t := range n.Spec.Taints {
		v := t.Key
		if t.Value != "" {
			v += "=" + t.Value
		}
		v += ":" + string(t.Effect)
		th := HealthUnknown
		if t.Key == corev1.TaintNodeUnschedulable || t.Key == corev1.TaintNodeNotReady || t.Key == corev1.TaintNodeUnreachable {
			th = HealthWarn
		}
		taints.addField(Field{Key: "Taint", Value: v, Health: th, Attr: AttrCode})
	}
	if n.Spec.Unschedulable {
		taints.addHealth("Unschedulable", "True", HealthWarn)
	}
	b.section("Scheduling", taints)
	return b.details()
}

// --- Namespaces ------------------------------------------------------------

type namespaceRenderer struct{}

// Columns implements Renderer.
func (namespaceRenderer) Columns() []Column { return namespaceColumns() }

func namespaceColumns() []Column {
	return []Column{nameColumn(), column("status", "STATUS", 8, 0), ageColumn()}
}

func namespaceHealth(phase corev1.NamespacePhase) Health {
	switch phase {
	case corev1.NamespaceActive:
		return HealthOK
	case corev1.NamespaceTerminating:
		return HealthWarn
	}
	return HealthUnknown
}

// Row implements Renderer.
func (namespaceRenderer) Row(obj runtime.Object, now time.Time) Row {
	ns, ok := asTyped[corev1.Namespace](obj)
	if !ok {
		return fallbackRow(obj, namespaceColumns(), now)
	}
	h := namespaceHealth(ns.Status.Phase)
	row := baseRow(&ns.ObjectMeta, 3)
	row.Cells = append(row.Cells, Text(ns.Name), Cell{Text: string(ns.Status.Phase), Health: h}, ageCell(row.Created, now))
	row.Health = h
	return row
}

// Details implements Renderer.
func (namespaceRenderer) Details(obj runtime.Object) Details {
	ns, ok := asTyped[corev1.Namespace](obj)
	if !ok {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(&ns.ObjectMeta)...)
	var st fields
	st.addHealth("Status", string(ns.Status.Phase), namespaceHealth(ns.Status.Phase))
	if len(ns.Spec.Finalizers) > 0 {
		fin := make([]string, len(ns.Spec.Finalizers))
		for i, f := range ns.Spec.Finalizers {
			fin[i] = string(f)
		}
		st.addAttr("Spec finalizers", strings.Join(fin, ", "), AttrCode)
	}
	b.section("Status", st)
	conds := make([]cond, 0, len(ns.Status.Conditions))
	for _, c := range ns.Status.Conditions {
		conds = append(conds, cond{string(c.Type), string(c.Status), c.Reason, c.Message})
	}
	b.add(conditionsSection(conds))
	return b.details()
}

// --- Events ------------------------------------------------------------------

// event is the common view of core/v1 and events.k8s.io/v1 events.
type event struct {
	meta        *metav1.ObjectMeta
	typ, reason string
	message     string
	object      corev1.ObjectReference
	source      string
	first, last time.Time // zero when unknown
	count       int32
}

// eventFromCore follows kubectl's printEvent: firstTimestamp falls back to
// eventTime, lastTimestamp to firstTimestamp, series overrides both last
// seen and count, singleton events have a count of 1.
func eventFromCore(e *corev1.Event) event {
	ev := event{
		meta: &e.ObjectMeta, typ: e.Type, reason: e.Reason, message: strings.TrimSpace(e.Message),
		object: e.InvolvedObject,
		source: eventSource(firstNonEmpty(e.Source.Component, e.ReportingController), firstNonEmpty(e.Source.Host, e.ReportingInstance)),
		count:  e.Count,
	}
	ev.first = e.FirstTimestamp.Time
	if e.FirstTimestamp.IsZero() {
		ev.first = e.EventTime.Time
	}
	ev.last = e.LastTimestamp.Time
	if e.LastTimestamp.IsZero() {
		ev.last = ev.first
	}
	if e.Series != nil {
		ev.last = e.Series.LastObservedTime.Time
		ev.count = e.Series.Count
	} else if ev.count == 0 {
		ev.count = 1
	}
	return ev
}

// eventFromV1 maps events.k8s.io/v1 fields onto the same semantics.
func eventFromV1(e *eventsv1.Event) event {
	ev := event{
		meta: &e.ObjectMeta, typ: e.Type, reason: e.Reason, message: strings.TrimSpace(e.Note),
		object: e.Regarding,
		source: eventSource(firstNonEmpty(e.DeprecatedSource.Component, e.ReportingController), firstNonEmpty(e.DeprecatedSource.Host, e.ReportingInstance)),
		count:  e.DeprecatedCount,
	}
	ev.first = e.DeprecatedFirstTimestamp.Time
	if ev.first.IsZero() {
		ev.first = e.EventTime.Time
	}
	ev.last = e.DeprecatedLastTimestamp.Time
	if ev.last.IsZero() {
		ev.last = ev.first
	}
	if e.Series != nil {
		ev.last = e.Series.LastObservedTime.Time
		ev.count = e.Series.Count
	} else if ev.count == 0 {
		ev.count = 1
	}
	return ev
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func eventSource(component, instance string) string {
	if instance == "" {
		return component
	}
	return component + ", " + instance
}

// asEvent accepts *corev1.Event, *eventsv1.Event and their unstructured forms.
func asEvent(obj runtime.Object) (event, bool) {
	switch e := obj.(type) {
	case *corev1.Event:
		return eventFromCore(e), true
	case *eventsv1.Event:
		return eventFromV1(e), true
	case *unstructured.Unstructured:
		if strings.HasPrefix(e.GetAPIVersion(), eventsv1.GroupName+"/") {
			if v1e, ok := asTyped[eventsv1.Event](obj); ok {
				return eventFromV1(v1e), true
			}
			return event{}, false
		}
		if ce, ok := asTyped[corev1.Event](obj); ok {
			return eventFromCore(ce), true
		}
	}
	return event{}, false
}

func (e *event) target() string {
	kind := strings.ToLower(e.object.Kind)
	if e.object.Name == "" {
		return kind
	}
	return kind + "/" + e.object.Name
}

func (e *event) health() Health {
	if e.typ == corev1.EventTypeWarning {
		return HealthWarn
	}
	return HealthUnknown
}

type eventRenderer struct{}

// Columns implements Renderer.
func (eventRenderer) Columns() []Column { return eventColumns() }

func eventColumns() []Column {
	return []Column{
		sinceColumn("last-seen", "LAST SEEN"),
		column("type", "TYPE", 7, 0),
		column("reason", "REASON", 10, 1),
		column("object", "OBJECT", 15, 2),
		wideColumn(column("subobject", "SUBOBJECT", 10, 1)),
		wideColumn(column("source", "SOURCE", 10, 1)),
		column("message", "MESSAGE", 20, 5),
		wideColumn(sinceColumn("first-seen", "FIRST SEEN")),
		wideColumn(numColumn("count", "COUNT", 5)),
		wideColumn(column("name", "NAME", 20, 2)),
	}
}

// Row implements Renderer.
func (eventRenderer) Row(obj runtime.Object, now time.Time) Row {
	e, ok := asEvent(obj)
	if !ok {
		return fallbackRow(obj, eventColumns(), now)
	}
	h := e.health()
	row := baseRow(e.meta, 10)
	typ := Cell{Text: e.typ, Health: h}
	msg := Text(e.message)
	if h == HealthWarn {
		msg.Health = HealthWarn
	}
	row.Cells = append(row.Cells,
		timeCell(e.last, now),
		typ,
		Cell{Text: e.reason, Attr: AttrEmphasis},
		Text(e.target()),
		Text(e.object.FieldPath),
		Cell{Text: e.source, Attr: AttrMuted},
		msg,
		timeCell(e.first, now),
		Text(strconv.FormatInt(int64(e.count), 10)),
		Text(e.meta.Name),
	)
	row.Health = h
	return row
}

// Details implements Renderer.
func (eventRenderer) Details(obj runtime.Object) Details {
	e, ok := asEvent(obj)
	if !ok {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(e.meta)...)
	var f fields
	f.addHealth("Type", e.typ, e.health())
	f.add("Reason", e.reason)
	ns := e.object.Namespace
	if ns == "" {
		ns = e.meta.Namespace
	}
	if e.object.Kind != "" && e.object.Name != "" {
		kindID := kindIDFor(e.object.APIVersion, e.object.Kind)
		if !isNamespacedKind(kindID) {
			ns = ""
		}
		f.addLink("Object", e.object.Kind+"/"+e.object.Name, ref(kindID, ns, e.object.Name))
	} else {
		f.add("Object", e.target())
	}
	f.add("Sub-object", e.object.FieldPath)
	f.add("Message", e.message)
	f.add("Source", e.source)
	f.add("Count", strconv.FormatInt(int64(e.count), 10))
	f.add("First seen", formatTime(e.first))
	f.add("Last seen", formatTime(e.last))
	b.section("Event", f)
	return b.details()
}

// isNamespacedKind reports whether a well-known kind is namespaced; unknown
// kinds are assumed namespaced.
func isNamespacedKind(kindID string) bool {
	for _, k := range resource.Builtins() {
		if k.ID() == kindID {
			return k.Namespaced
		}
	}
	return true
}
