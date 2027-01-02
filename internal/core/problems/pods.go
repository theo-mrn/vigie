package problems

import (
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Container waiting reasons that mean the container cannot run without a
// fix: reported at once, no grace period.
var brokenWaiting = map[string]bool{
	"CrashLoopBackOff":           true,
	"ImagePullBackOff":           true,
	"ErrImagePull":               true,
	"ErrImageNeverPull":          true,
	"InvalidImageName":           true,
	"CreateContainerConfigError": true,
	"CreateContainerError":       true,
	"RunContainerError":          true,
	"PreStartHookError":          true,
	"PostStartHookError":         true,
}

// Waiting reasons of a container that is still being set up: reported once
// they outlast the grace period.
var startingWaiting = map[string]bool{
	"ContainerCreating": true,
	"PodInitializing":   true,
}

func (d *detector) pods() {
	for _, p := range d.in.Pods {
		prob, ok := d.pod(p)
		if !ok {
			continue
		}
		prob.Ref = ref(resource.Pods, p.Namespace, p.Name, p.UID)
		prob.Owner = d.podOwner(p)
		prob.Restarts = restarts(p)
		d.report(prob)
		// A leftover pod (evicted, failed for good, stuck terminating)
		// does not explain its workload's state: the controller replaced
		// it, so the workload is still checked on its own.
		if prob.Owner != nil && p.DeletionTimestamp == nil && p.Status.Phase != corev1.PodFailed {
			d.podsOf[objKey{prob.Owner.Kind, prob.Owner.Namespace, prob.Owner.Name}]++
		}
	}
}

// pod returns the problem of one pod, if any (Ref, Owner and Restarts are
// filled by the caller). A pod left out only while it settles is held
// (see detector.held).
func (d *detector) pod(p *corev1.Pod) (Problem, bool) {
	if p.Status.Phase == corev1.PodSucceeded {
		return Problem{}, false
	}
	if p.DeletionTimestamp != nil {
		return d.terminatingPod(p)
	}
	if p.Status.Phase == corev1.PodFailed {
		// A failed pod of a Job is accounted for by the Job (backoff
		// retries leave failed pods behind on purpose).
		if o := controllerRef(p.Namespace, p.OwnerReferences); o != nil && o.Kind == resource.Jobs.ID() {
			return Problem{}, false
		}
		// An init container that failed for good fails the pod: say which.
		if prob, ok := d.brokenContainer(p); ok {
			return prob, true
		}
		return failedPod(p), true
	}
	if prob, ok := d.brokenContainer(p); ok {
		return prob, true
	}
	if p.Status.Phase == corev1.PodPending || p.Status.Phase == "" {
		return d.pendingPod(p)
	}
	if p.Status.Phase == corev1.PodUnknown {
		return Problem{
			Severity: Critical, Status: "Unknown",
			Message: firstNonEmpty(oneLine(p.Status.Message), "the node stopped reporting this pod's status"),
			Since:   condTime(p, corev1.PodReady),
		}, true
	}
	if prob, ok := d.notReadyPod(p); ok {
		return prob, true
	}
	return d.restartedPod(p)
}

func (d *detector) terminatingPod(p *corev1.Pod) (Problem, bool) {
	// DeletionTimestamp is when the kubelet may kill the pod: past it (plus
	// the grace period), the pod is stuck (finalizer, lost node…).
	if d.now.Sub(p.DeletionTimestamp.Time) < d.opts.Grace {
		d.hold(resource.Pods, p.Namespace, p.Name)
		return Problem{}, false
	}
	msg := "deletion requested " + ago(d.now, p.DeletionTimestamp.Time)
	if len(p.Finalizers) > 0 {
		msg += " · finalizers: " + strings.Join(p.Finalizers, ", ")
	}
	return Problem{Severity: Warning, Status: "Terminating", Message: msg, Since: p.DeletionTimestamp.Time}, true
}

func failedPod(p *corev1.Pod) Problem {
	reason := firstNonEmpty(p.Status.Reason, "Failed")
	sev := Critical
	if reason == "Evicted" || reason == "Shutdown" || reason == "Terminated" || reason == "NodeShutdown" {
		// Evicted pods are leftovers: their controller replaced them.
		sev = Warning
	}
	msg := oneLine(p.Status.Message)
	if msg == "" {
		t := lastTerminated(p.Status.ContainerStatuses)
		if t == nil {
			t = lastTerminated(p.Status.InitContainerStatuses)
		}
		if t != nil {
			msg = terminatedText(t)
		}
	}
	since := condTime(p, corev1.PodReady)
	if since.IsZero() {
		since = p.CreationTimestamp.Time
	}
	return Problem{Severity: sev, Status: reason, Message: msg, Since: since}
}

// brokenContainer finds a container (init first) that cannot start.
func (d *detector) brokenContainer(p *corev1.Pod) (Problem, bool) {
	statuses := [][]corev1.ContainerStatus{p.Status.InitContainerStatuses, p.Status.ContainerStatuses}
	for i, list := range statuses {
		for j := range list {
			cs := &list[j]
			w := cs.State.Waiting
			if w != nil && brokenWaiting[w.Reason] {
				status := w.Reason
				if i == 0 {
					status = "Init:" + status
				}
				return Problem{
					Severity: Critical, Status: status,
					Message: containerMessage(cs, len(p.Spec.Containers)+len(p.Spec.InitContainers) > 1),
					Since:   brokenSince(p, cs),
				}, true
			}
			// A crash loop in its back-off: recent kubelets leave the
			// container terminated until the next restart instead of
			// waiting with reason CrashLoopBackOff.
			if prob, ok := crashLoopTerminated(p, cs); i == 1 && ok {
				return prob, true
			}
			// An init container that failed for good (restartPolicy Never).
			if t := cs.State.Terminated; i == 0 && t != nil && t.ExitCode != 0 && p.Spec.RestartPolicy == corev1.RestartPolicyNever {
				return Problem{
					Severity: Critical, Status: "Init:" + firstNonEmpty(t.Reason, "Error"),
					Message: "init container " + cs.Name + ": " + terminatedText(t),
					Since:   t.FinishedAt.Time,
				}, true
			}
		}
	}
	return Problem{}, false
}

// brokenSince is when a broken container stopped working: when the pod
// last became unready, else when it was created.
func brokenSince(p *corev1.Pod, cs *corev1.ContainerStatus) time.Time {
	if t := condTime(p, corev1.ContainersReady); !t.IsZero() && conditionFalse(p, corev1.ContainersReady) {
		return t
	}
	if cs.LastTerminationState.Terminated != nil && !cs.LastTerminationState.Terminated.StartedAt.IsZero() {
		return cs.LastTerminationState.Terminated.StartedAt.Time
	}
	return p.CreationTimestamp.Time
}

// containerMessage explains a waiting container: the last termination for
// a crash loop (what the operator needs: exit code, OOMKilled), else the
// kubelet's message.
func containerMessage(cs *corev1.ContainerStatus, named bool) string {
	var msg string
	if t := cs.LastTerminationState.Terminated; t != nil && cs.State.Waiting != nil && cs.State.Waiting.Reason == "CrashLoopBackOff" {
		msg = "last exit: " + terminatedText(t)
		if cs.RestartCount > 1 {
			msg += " · " + itoa(int64(cs.RestartCount)) + " restarts"
		}
	} else if cs.State.Waiting != nil {
		msg = oneLine(cs.State.Waiting.Message)
	}
	if named && msg != "" {
		msg = cs.Name + ": " + msg
	} else if named {
		msg = "container " + cs.Name
	}
	return msg
}

func (d *detector) pendingPod(p *corev1.Pod) (Problem, bool) {
	if c := condition(p, corev1.PodScheduled); c != nil && c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable {
		since := c.LastTransitionTime.Time
		if since.IsZero() {
			since = p.CreationTimestamp.Time
		}
		if d.now.Sub(since) < d.opts.Grace/3 {
			// A scale-up of the cluster may be on its way: give it a minute.
			d.hold(resource.Pods, p.Namespace, p.Name)
			return Problem{}, false
		}
		return Problem{Severity: Critical, Status: "Unschedulable", Message: oneLine(c.Message), Since: since}, true
	}
	if !d.pastGrace(p.CreationTimestamp.Time) {
		d.hold(resource.Pods, p.Namespace, p.Name)
		return Problem{}, false
	}
	status := "Pending"
	for _, list := range [][]corev1.ContainerStatus{p.Status.InitContainerStatuses, p.Status.ContainerStatuses} {
		for j := range list {
			if w := list[j].State.Waiting; w != nil && startingWaiting[w.Reason] {
				status = w.Reason
				break
			}
		}
	}
	msg := ""
	if e := d.warning(resource.Pods, p.Namespace, p.Name); e != nil {
		status, msg = status+" · "+e.Reason, eventMessage(e)
	}
	return Problem{Severity: Warning, Status: status, Message: msg, Since: p.CreationTimestamp.Time}, true
}

// notReadyPod reports a running pod whose containers have not been ready
// for longer than the grace period (failing readiness probe…).
func (d *detector) notReadyPod(p *corev1.Pod) (Problem, bool) {
	c := condition(p, corev1.PodReady)
	if c == nil || c.Status == corev1.ConditionTrue {
		return Problem{}, false
	}
	if !d.pastGrace(c.LastTransitionTime.Time) {
		d.hold(resource.Pods, p.Namespace, p.Name)
		return Problem{}, false
	}
	var notReady []string
	for _, cs := range p.Status.ContainerStatuses {
		if !cs.Ready && cs.State.Running != nil {
			notReady = append(notReady, cs.Name)
		}
	}
	if len(notReady) == 0 {
		// Readiness gates or terminated sidecars: nothing actionable here.
		return Problem{}, false
	}
	msg := "not ready: " + strings.Join(notReady, ", ")
	if e := d.warning(resource.Pods, p.Namespace, p.Name); e != nil {
		msg = eventMessage(e)
	}
	return Problem{Severity: Warning, Status: "NotReady", Message: msg, Since: c.LastTransitionTime.Time}, true
}

// restartedPod reports a running pod whose container restarted recently.
func (d *detector) restartedPod(p *corev1.Pod) (Problem, bool) {
	var last *corev1.ContainerStateTerminated
	var name string
	for i := range p.Status.ContainerStatuses {
		cs := &p.Status.ContainerStatuses[i]
		t := cs.LastTerminationState.Terminated
		if cs.RestartCount == 0 || t == nil || d.now.Sub(t.FinishedAt.Time) > d.opts.RestartWindow {
			continue
		}
		if last == nil || t.FinishedAt.After(last.FinishedAt.Time) {
			last, name = t, cs.Name
		}
	}
	if last == nil {
		return Problem{}, false
	}
	status := "Restarted"
	if last.Reason == "OOMKilled" {
		status = "OOMKilled"
	}
	msg := "restarted " + ago(d.now, last.FinishedAt.Time) + ": " + terminatedText(last)
	if len(p.Spec.Containers) > 1 {
		msg = name + " " + msg
	}
	return Problem{Severity: Warning, Status: status, Message: msg, Since: last.FinishedAt.Time}, true
}

// podOwner resolves the top-level controller of a pod: ReplicaSet →
// Deployment, Job → CronJob.
func (d *detector) podOwner(p *corev1.Pod) *resource.Ref {
	o := controllerRef(p.Namespace, p.OwnerReferences)
	if o == nil {
		return nil
	}
	switch o.Kind {
	case resource.ReplicaSets.ID():
		if up := d.rsOwner[o.UID]; up != nil {
			return up
		}
	case resource.Jobs.ID():
		if up := d.jobOwner[o.UID]; up != nil {
			return up
		}
	}
	return o
}

func restarts(p *corev1.Pod) int32 {
	var n int32
	for _, cs := range p.Status.ContainerStatuses {
		n += cs.RestartCount
	}
	for _, cs := range p.Status.InitContainerStatuses {
		n += cs.RestartCount
	}
	return n
}

func lastTerminated(list []corev1.ContainerStatus) *corev1.ContainerStateTerminated {
	var last *corev1.ContainerStateTerminated
	for i := range list {
		t := list[i].State.Terminated
		if t == nil {
			t = list[i].LastTerminationState.Terminated
		}
		if t != nil && (last == nil || t.FinishedAt.After(last.FinishedAt.Time)) {
			last = t
		}
	}
	return last
}

// terminatedText is "OOMKilled (exit 137)", "Error (exit 1): <message>".
func terminatedText(t *corev1.ContainerStateTerminated) string {
	s := firstNonEmpty(t.Reason, "Terminated") + " (exit " + itoa(int64(t.ExitCode)) + ")"
	if m := oneLine(t.Message); m != "" {
		s += ": " + m
	}
	return s
}

func condition(p *corev1.Pod, t corev1.PodConditionType) *corev1.PodCondition {
	for i := range p.Status.Conditions {
		if p.Status.Conditions[i].Type == t {
			return &p.Status.Conditions[i]
		}
	}
	return nil
}

func condTime(p *corev1.Pod, t corev1.PodConditionType) time.Time {
	if c := condition(p, t); c != nil {
		return c.LastTransitionTime.Time
	}
	return time.Time{}
}

func conditionFalse(p *corev1.Pod, t corev1.PodConditionType) bool {
	c := condition(p, t)
	return c != nil && c.Status == corev1.ConditionFalse
}

// ControllerRef returns the controller owner of an object as a ref (nil
// when it has none).
func ControllerRef(ns string, owners []metav1.OwnerReference) *resource.Ref {
	return controllerRef(ns, owners)
}

// controllerRef returns the controller owner of an object as a ref.
func controllerRef(ns string, owners []metav1.OwnerReference) *resource.Ref {
	for _, o := range owners {
		if o.Controller != nil && *o.Controller {
			id := kindID(o.APIVersion, o.Kind)
			r := resource.Ref{Kind: id, Name: o.Name, UID: o.UID}
			if id != resource.Nodes.ID() {
				r.Namespace = ns
			}
			return &r
		}
	}
	return nil
}

// crashLoopTerminated reports an app container that already restarted and
// is down again, waiting for the kubelet to restart it: a crash loop, shown
// as such whether the kubelet reports it waiting (CrashLoopBackOff) or, as
// recent kubelets do during the back-off, terminated. Init containers keep
// their own rules (see pendingPod).
func crashLoopTerminated(p *corev1.Pod, cs *corev1.ContainerStatus) (Problem, bool) {
	t := cs.State.Terminated
	if t == nil || cs.RestartCount == 0 || p.DeletionTimestamp != nil {
		return Problem{}, false
	}
	switch p.Spec.RestartPolicy {
	case corev1.RestartPolicyNever:
		return Problem{}, false
	case corev1.RestartPolicyOnFailure:
		if t.ExitCode == 0 {
			return Problem{}, false
		}
	}
	msg := "last exit: " + terminatedText(t)
	if cs.RestartCount > 1 {
		msg += " · " + itoa(int64(cs.RestartCount)) + " restarts"
	}
	if len(p.Spec.Containers)+len(p.Spec.InitContainers) > 1 {
		msg = cs.Name + ": " + msg
	}
	return Problem{Severity: Critical, Status: "CrashLoopBackOff", Message: msg, Since: brokenSince(p, cs)}, true
}
