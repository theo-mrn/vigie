package render

import (
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// nodeUnreachablePodReason is the pod reason set by the node lifecycle
// controller when a node is lost (k8s.io/kubernetes/pkg/util/node).
const nodeUnreachablePodReason = "NodeLost"

// podRenderer reproduces `kubectl get pods` (printPod in
// k8s.io/kubernetes/pkg/printers/internalversion).
type podRenderer struct{}

// Columns implements Renderer.
func (podRenderer) Columns() []Column { return podColumns() }

func podColumns() []Column {
	return []Column{
		nameColumn(),
		numColumn("ready", "READY", 5),
		column("status", "STATUS", 10, 1),
		numColumn("restarts", "RESTARTS", 8),
		ageColumn(),
		wideColumn(column("ip", "IP", 10, 0)),
		wideColumn(column("node", "NODE", 10, 1)),
		wideColumn(column("nominated-node", "NOMINATED NODE", 14, 0)),
		wideColumn(column("readiness-gates", "READINESS GATES", 15, 0)),
	}
}

// podStatus is the result of kubectl's status computation for one pod.
type podStatus struct {
	Ready, Total int
	Reason       string
	Restarts     int
	LastRestart  time.Time
}

// computePodStatus is a line-by-line port of kubectl's printPod logic
// (kubectl ≥ 1.29: restartable init containers count as containers).
func computePodStatus(pod *corev1.Pod) podStatus {
	restarts := 0
	restartableInitRestarts := 0
	totalContainers := len(pod.Spec.Containers)
	readyContainers := 0
	var lastRestartDate, lastRestartableInitDate time.Time

	podPhase := pod.Status.Phase
	reason := string(podPhase)
	if pod.Status.Reason != "" {
		reason = pod.Status.Reason
	}

	// If the Pod carries {type:PodScheduled, reason:SchedulingGated}, set reason to 'SchedulingGated'.
	for i := range pod.Status.Conditions {
		c := &pod.Status.Conditions[i]
		if c.Type == corev1.PodScheduled && c.Reason == corev1.PodReasonSchedulingGated {
			reason = corev1.PodReasonSchedulingGated
		}
	}

	var restartableInit map[string]bool
	for i := range pod.Spec.InitContainers {
		if isRestartableInitContainer(&pod.Spec.InitContainers[i]) {
			if restartableInit == nil {
				restartableInit = make(map[string]bool, 1)
			}
			restartableInit[pod.Spec.InitContainers[i].Name] = true
			totalContainers++
		}
	}

	initializing := false
	for i := range pod.Status.InitContainerStatuses {
		container := &pod.Status.InitContainerStatuses[i]
		restarts += int(container.RestartCount)
		if t := container.LastTerminationState.Terminated; t != nil && lastRestartDate.Before(t.FinishedAt.Time) {
			lastRestartDate = t.FinishedAt.Time
		}
		restartable := restartableInit[container.Name]
		if restartable {
			restartableInitRestarts += int(container.RestartCount)
			if t := container.LastTerminationState.Terminated; t != nil && lastRestartableInitDate.Before(t.FinishedAt.Time) {
				lastRestartableInitDate = t.FinishedAt.Time
			}
		}
		switch {
		case container.State.Terminated != nil && container.State.Terminated.ExitCode == 0:
			continue
		case restartable && container.Started != nil && *container.Started:
			if container.Ready {
				readyContainers++
			}
			continue
		case container.State.Terminated != nil:
			// initialization is failed
			t := container.State.Terminated
			switch {
			case t.Reason != "":
				reason = "Init:" + t.Reason
			case t.Signal != 0:
				reason = "Init:Signal:" + strconv.FormatInt(int64(t.Signal), 10)
			default:
				reason = "Init:ExitCode:" + strconv.FormatInt(int64(t.ExitCode), 10)
			}
			initializing = true
		case container.State.Waiting != nil && container.State.Waiting.Reason != "" && container.State.Waiting.Reason != "PodInitializing":
			reason = "Init:" + container.State.Waiting.Reason
			initializing = true
		default:
			reason = "Init:" + strconv.Itoa(i) + "/" + strconv.Itoa(len(pod.Spec.InitContainers))
			initializing = true
		}
		break
	}

	if !initializing || isPodConditionTrue(&pod.Status, corev1.PodInitialized) {
		restarts = restartableInitRestarts
		lastRestartDate = lastRestartableInitDate
		hasRunning := false
		for i := len(pod.Status.ContainerStatuses) - 1; i >= 0; i-- {
			container := &pod.Status.ContainerStatuses[i]

			restarts += int(container.RestartCount)
			if t := container.LastTerminationState.Terminated; t != nil && lastRestartDate.Before(t.FinishedAt.Time) {
				lastRestartDate = t.FinishedAt.Time
			}
			switch {
			case container.State.Waiting != nil && container.State.Waiting.Reason != "":
				reason = container.State.Waiting.Reason
			case container.State.Terminated != nil && container.State.Terminated.Reason != "":
				reason = container.State.Terminated.Reason
			case container.State.Terminated != nil:
				if container.State.Terminated.Signal != 0 {
					reason = "Signal:" + strconv.FormatInt(int64(container.State.Terminated.Signal), 10)
				} else {
					reason = "ExitCode:" + strconv.FormatInt(int64(container.State.Terminated.ExitCode), 10)
				}
			case container.Ready && container.State.Running != nil:
				hasRunning = true
				readyContainers++
			}
		}

		// change pod status back to "Running" if there is at least one container still reporting as "Running" status
		if reason == "Completed" && hasRunning {
			if isPodConditionTrue(&pod.Status, corev1.PodReady) {
				reason = "Running"
			} else {
				reason = "NotReady"
			}
		}
	}

	if pod.DeletionTimestamp != nil && pod.Status.Reason == nodeUnreachablePodReason {
		reason = "Unknown"
	} else if pod.DeletionTimestamp != nil && podPhase != corev1.PodSucceeded && podPhase != corev1.PodFailed {
		reason = "Terminating"
	}

	return podStatus{
		Ready: readyContainers, Total: totalContainers, Reason: reason,
		Restarts: restarts, LastRestart: lastRestartDate,
	}
}

func isRestartableInitContainer(c *corev1.Container) bool {
	return c != nil && c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways
}

func isPodConditionTrue(s *corev1.PodStatus, t corev1.PodConditionType) bool {
	for i := range s.Conditions {
		if s.Conditions[i].Type == t {
			return s.Conditions[i].Status == corev1.ConditionTrue
		}
	}
	return false
}

// podHealth maps the kubectl status of a pod to a health.
func podHealth(st *podStatus, phase corev1.PodPhase) Health {
	switch st.Reason {
	case "Running":
		if st.Ready >= st.Total {
			return HealthOK
		}
		return HealthWarn
	case "Completed", "Succeeded":
		return HealthDone
	case "Terminating":
		return HealthWarn
	}
	if rest, ok := strings.CutPrefix(st.Reason, "Init:"); ok {
		if isInitProgress(rest) {
			return HealthWarn
		}
		return reasonHealth(rest, HealthBad)
	}
	def := HealthWarn
	if phase == corev1.PodFailed {
		def = HealthBad
	}
	return reasonHealth(st.Reason, def)
}

// isInitProgress reports whether s is "N/M" (init containers in progress).
func isInitProgress(s string) bool {
	n, m, ok := strings.Cut(s, "/")
	if !ok || n == "" || m == "" {
		return false
	}
	for _, r := range n + m {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// reasonHealth classifies a container/pod reason; unknown reasons get def.
func reasonHealth(reason string, def Health) Health {
	switch reason {
	case "Running":
		return HealthOK
	case "Completed", "Succeeded":
		return HealthDone
	case "Pending", "ContainerCreating", "PodInitializing", "SchedulingGated", "Terminating", "Waiting":
		return HealthWarn
	case "CrashLoopBackOff", "Error", "ImagePullBackOff", "ErrImagePull", "ErrImageNeverPull",
		"OOMKilled", "CreateContainerConfigError", "CreateContainerError", "InvalidImageName",
		"RunContainerError", "ContainerCannotRun", "DeadlineExceeded", "PostStartHookError",
		"PreStopHookError", "Failed", "Unknown", "NotReady", "Evicted", "NodeLost",
		"NodeAffinity", "OutOfcpu", "OutOfmemory", "UnexpectedAdmissionError", "StartError",
		"ContainerStatusUnknown", "RegistryUnavailable", "ImageInspectError":
		return HealthBad
	}
	if strings.HasPrefix(reason, "Signal:") || strings.HasPrefix(reason, "ExitCode:") ||
		strings.HasPrefix(reason, "OutOf") {
		return HealthBad
	}
	return def
}

// Row implements Renderer.
func (podRenderer) Row(obj runtime.Object, now time.Time) Row {
	pod, ok := asTyped[corev1.Pod](obj)
	if !ok {
		return fallbackRow(obj, podColumns(), now)
	}
	st := computePodStatus(pod)
	h := podHealth(&st, pod.Status.Phase)

	row := baseRow(&pod.ObjectMeta, 9)

	readyCell := Cell{Text: ratio(st.Ready, st.Total)}
	if h != HealthDone && st.Total > 0 {
		if st.Ready >= st.Total {
			readyCell.Health = HealthOK
		} else {
			readyCell.Health = HealthWarn
		}
	}

	restarts := Cell{Text: strconv.Itoa(st.Restarts)}
	if st.Restarts != 0 {
		restarts.Attr = AttrEmphasis
		if !st.LastRestart.IsZero() {
			// Time-relative: "14 (3m ago)" stays fresh between updates.
			restarts.Template = restarts.Text + " (" + AgePlaceholder + " ago)"
			restarts.Text += " (" + FormatAge(st.LastRestart, now) + " ago)"
			restarts.Time = st.LastRestart
		}
	}

	podIP := ""
	if len(pod.Status.PodIPs) > 0 {
		podIP = pod.Status.PodIPs[0].IP
	}

	row.Cells = append(row.Cells,
		Text(pod.Name),
		readyCell,
		Cell{Text: st.Reason, Health: h},
		restarts,
		ageCell(row.Created, now),
		codeCell(podIP),
		textOrNone(pod.Spec.NodeName),
		textOrNone(pod.Status.NominatedNodeName),
		readinessGatesCell(pod),
	)
	row.Health = h
	return row
}

func readinessGatesCell(pod *corev1.Pod) Cell {
	if len(pod.Spec.ReadinessGates) == 0 {
		return noneCell()
	}
	trueConditions := 0
	for _, g := range pod.Spec.ReadinessGates {
		for i := range pod.Status.Conditions {
			if pod.Status.Conditions[i].Type == g.ConditionType {
				if pod.Status.Conditions[i].Status == corev1.ConditionTrue {
					trueConditions++
				}
				break
			}
		}
	}
	return Text(ratio(trueConditions, len(pod.Spec.ReadinessGates)))
}

// Details implements Renderer.
func (podRenderer) Details(obj runtime.Object) Details {
	pod, ok := asTyped[corev1.Pod](obj)
	if !ok {
		return genericDetails(obj)
	}
	st := computePodStatus(pod)
	h := podHealth(&st, pod.Status.Phase)

	var b detailsBuilder
	b.add(metadataSections(&pod.ObjectMeta)...)

	var s fields
	s.addHealth("Status", st.Reason, h)
	s.add("Phase", string(pod.Status.Phase))
	s.add("Ready", ratio(st.Ready, st.Total))
	s.add("Restarts", strconv.Itoa(st.Restarts))
	s.addLink("Node", pod.Spec.NodeName, ref(resource.Nodes.ID(), "", pod.Spec.NodeName))
	s.add("Nominated node", pod.Status.NominatedNodeName)
	ips := make([]string, 0, len(pod.Status.PodIPs))
	for _, ip := range pod.Status.PodIPs {
		ips = append(ips, ip.IP)
	}
	s.addAttr("Pod IP", strings.Join(ips, ", "), AttrCode)
	s.addAttr("Host IP", pod.Status.HostIP, AttrCode)
	s.add("QoS class", string(pod.Status.QOSClass))
	s.add("Started", formatMetaTime(pod.Status.StartTime))
	s.add("Message", pod.Status.Message)
	b.section("Status", s)

	conds := make([]cond, 0, len(pod.Status.Conditions))
	for _, c := range pod.Status.Conditions {
		conds = append(conds, cond{string(c.Type), string(c.Status), c.Reason, c.Message})
	}
	b.add(conditionsSection(conds))
	b.add(podSpecSections(pod.Namespace, &pod.Spec, &pod.Status)...)
	return b.details()
}
