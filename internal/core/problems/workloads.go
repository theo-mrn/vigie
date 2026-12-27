package problems

import (
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// A workload is reported only when none of its pods is: a pod row carries
// the concrete reason (exit code, scheduler message) and links to its
// owner, the workload row would only repeat it. Workloads are reported for
// what pods cannot show: a stalled rollout, pods that cannot be created
// (quota, admission), missing replicas.

func (d *detector) deployments() {
	for _, dp := range d.in.Deployments {
		desired := replicas(dp.Spec.Replicas)
		if desired == 0 || dp.Spec.Paused || d.podsOf[objKey{resource.Deployments.ID(), dp.Namespace, dp.Name}] > 0 {
			continue
		}
		r := ref(resource.Deployments, dp.Namespace, dp.Name, dp.UID)
		if c := deployCond(dp, appsv1.DeploymentReplicaFailure); c != nil && c.Status == corev1.ConditionTrue {
			d.report(Problem{Ref: r, Severity: Critical, Status: firstNonEmpty(c.Reason, "ReplicaFailure"),
				Message: oneLine(c.Message), Since: c.LastTransitionTime.Time})
			continue
		}
		prog := deployCond(dp, appsv1.DeploymentProgressing)
		if prog != nil && prog.Status == corev1.ConditionFalse && prog.Reason == "ProgressDeadlineExceeded" {
			d.report(Problem{Ref: r, Severity: Critical, Status: "ProgressDeadlineExceeded",
				Message: oneLine(prog.Message), Since: prog.LastTransitionTime.Time})
			continue
		}
		avail := dp.Status.AvailableReplicas
		if avail >= desired {
			continue
		}
		// A rollout in progress has its own deadline (reported above).
		if dp.Status.ObservedGeneration < dp.Generation || dp.Status.UpdatedReplicas < desired {
			continue
		}
		var since time.Time
		if c := deployCond(dp, appsv1.DeploymentAvailable); c != nil && c.Status == corev1.ConditionFalse {
			since = c.LastTransitionTime.Time
		} else if prog != nil {
			since = prog.LastUpdateTime.Time
		}
		if !d.pastGrace(since) || d.recentPod(resource.Deployments, dp.Namespace, dp.Name) {
			continue
		}
		d.report(Problem{Ref: r, Severity: missingSeverity(avail), Status: ratio(avail, desired, "available"),
			Message: d.eventOr(resource.Deployments, dp.Namespace, dp.Name, ""), Since: since})
	}
}

func (d *detector) statefulSets() {
	for _, s := range d.in.StatefulSets {
		desired := replicas(s.Spec.Replicas)
		if desired == 0 || d.podsOf[objKey{resource.StatefulSets.ID(), s.Namespace, s.Name}] > 0 {
			continue
		}
		ready := s.Status.ReadyReplicas
		if ready >= desired || s.Status.ObservedGeneration < s.Generation ||
			d.recentPod(resource.StatefulSets, s.Namespace, s.Name) {
			continue
		}
		d.report(Problem{
			Ref:      ref(resource.StatefulSets, s.Namespace, s.Name, s.UID),
			Severity: missingSeverity(ready), Status: ratio(ready, desired, "ready"),
			Message: d.eventOr(resource.StatefulSets, s.Namespace, s.Name, ""),
		})
	}
}

func (d *detector) daemonSets() {
	for _, s := range d.in.DaemonSets {
		desired := s.Status.DesiredNumberScheduled
		if desired == 0 || d.podsOf[objKey{resource.DaemonSets.ID(), s.Namespace, s.Name}] > 0 ||
			s.Status.ObservedGeneration < s.Generation || d.recentPod(resource.DaemonSets, s.Namespace, s.Name) {
			continue
		}
		r := ref(resource.DaemonSets, s.Namespace, s.Name, s.UID)
		switch {
		case s.Status.NumberReady < desired:
			d.report(Problem{Ref: r, Severity: missingSeverity(s.Status.NumberReady),
				Status:  ratio(s.Status.NumberReady, desired, "ready"),
				Message: d.eventOr(resource.DaemonSets, s.Namespace, s.Name, "")})
		case s.Status.NumberMisscheduled > 0:
			d.report(Problem{Ref: r, Severity: Warning, Status: "Misscheduled",
				Message: itoa(int64(s.Status.NumberMisscheduled)) + " pod(s) running on nodes they should not"})
		}
	}
}

// jobs reports failed jobs. For a CronJob only its latest job counts: an
// older failure followed by a success is history, not a problem.
func (d *detector) jobs() {
	latest := map[objKey]*batchv1.Job{}
	for _, j := range d.in.Jobs {
		o := d.jobOwner[j.UID]
		if o == nil {
			continue
		}
		k := objKey{o.Kind, o.Namespace, o.Name}
		if cur, ok := latest[k]; !ok || j.CreationTimestamp.After(cur.CreationTimestamp.Time) {
			latest[k] = j
		}
	}
	for _, j := range d.in.Jobs {
		owner := d.jobOwner[j.UID]
		if owner != nil && latest[objKey{owner.Kind, owner.Namespace, owner.Name}] != j {
			continue
		}
		c := jobCond(j, batchv1.JobFailed)
		if c == nil || c.Status != corev1.ConditionTrue {
			continue
		}
		sev := Critical
		if d.now.Sub(c.LastTransitionTime.Time) > 24*time.Hour {
			// Still there, still failed, but old news.
			sev = Warning
		}
		d.report(Problem{
			Ref:      ref(resource.Jobs, j.Namespace, j.Name, j.UID),
			Severity: sev, Status: firstNonEmpty(c.Reason, "Failed"),
			Message: oneLine(c.Message), Since: c.LastTransitionTime.Time, Owner: owner,
		})
	}
}

func (d *detector) nodes() {
	for _, n := range d.in.Nodes {
		r := ref(resource.Nodes, "", n.Name, n.UID)
		for _, c := range n.Status.Conditions {
			switch {
			case c.Type == corev1.NodeReady && c.Status != corev1.ConditionTrue:
				status := "NotReady"
				if c.Status == corev1.ConditionUnknown {
					status = "NotReady (unreachable)"
				}
				d.report(Problem{Ref: r, Severity: Critical, Status: status,
					Message: oneLine(c.Message), Since: c.LastTransitionTime.Time})
			case c.Type == corev1.NodeNetworkUnavailable && c.Status == corev1.ConditionTrue:
				d.report(Problem{Ref: r, Severity: Critical, Status: string(c.Type),
					Message: oneLine(c.Message), Since: c.LastTransitionTime.Time})
			case (c.Type == corev1.NodeMemoryPressure || c.Type == corev1.NodeDiskPressure ||
				c.Type == corev1.NodePIDPressure) && c.Status == corev1.ConditionTrue:
				d.report(Problem{Ref: r, Severity: Warning, Status: string(c.Type),
					Message: oneLine(c.Message), Since: c.LastTransitionTime.Time})
			}
		}
		if n.Spec.Unschedulable {
			d.report(Problem{Ref: r, Severity: Warning, Status: "SchedulingDisabled",
				Message: "cordoned: no new pods are scheduled here"})
		}
	}
}

// selectedNodeAnnotation is set by the scheduler on a claim whose consumer
// pod was placed: from then on, the claim is expected to bind.
const selectedNodeAnnotation = "volume.kubernetes.io/selected-node"

func (d *detector) pvcs() {
	for _, c := range d.in.PVCs {
		r := ref(resource.PersistentVolumeClaims, c.Namespace, c.Name, c.UID)
		switch c.Status.Phase {
		case corev1.ClaimLost:
			d.report(Problem{Ref: r, Severity: Critical, Status: "Lost",
				Message: "the bound volume " + c.Spec.VolumeName + " no longer exists"})
		case corev1.ClaimPending:
			e := d.warning(resource.PersistentVolumeClaims, c.Namespace, c.Name)
			// Without a warning or a consumer, the claim may simply be
			// waiting for its first pod (WaitForFirstConsumer).
			_, consumer := c.Annotations[selectedNodeAnnotation]
			if e == nil && !consumer {
				continue
			}
			if !d.pastGrace(c.CreationTimestamp.Time) {
				d.hold(resource.PersistentVolumeClaims, c.Namespace, c.Name)
				continue
			}
			p := Problem{Ref: r, Severity: Warning, Status: "Pending", Since: c.CreationTimestamp.Time}
			if e != nil {
				p.Severity, p.Status, p.Message = Critical, "Pending · "+e.Reason, eventMessage(e)
			}
			d.report(p)
		}
	}
}

// recentPod reports whether a pod of the workload was created within the
// grace period: replicas are still starting.
// It also covers a pod that just turned unready: the workload gets the
// grace its pod gets.
func (d *detector) recentPod(kind resource.Kind, ns, name string) bool {
	k := objKey{kind.ID(), ns, name}
	t := d.newestPod[k]
	return d.settling[k] || (!t.IsZero() && d.now.Sub(t) < d.opts.Grace)
}

// eventOr is the latest warning event message about an object, or def.
func (d *detector) eventOr(kind resource.Kind, ns, name, def string) string {
	if e := d.warning(kind, ns, name); e != nil {
		return e.Reason + ": " + eventMessage(e)
	}
	return def
}

func missingSeverity(ready int32) Severity {
	if ready == 0 {
		return Critical
	}
	return Warning
}

func ratio(n, of int32, what string) string {
	return itoa(int64(n)) + "/" + itoa(int64(of)) + " " + what
}

func replicas(p *int32) int32 {
	if p == nil {
		return 1
	}
	return *p
}

func deployCond(dp *appsv1.Deployment, t appsv1.DeploymentConditionType) *appsv1.DeploymentCondition {
	for i := range dp.Status.Conditions {
		if dp.Status.Conditions[i].Type == t {
			return &dp.Status.Conditions[i]
		}
	}
	return nil
}

func (d *detector) hpas() {
	for _, h := range d.in.HPAs {
		r := ref(resource.HorizontalPodAutoscalers, h.Namespace, h.Name, h.UID)
		if c := hpaCond(h, autoscalingv2.ScalingActive); c != nil && c.Status == corev1.ConditionFalse {
			if c.Reason == "ScalingDisabled" {
				// Intentionally scaled to zero.
				continue
			}
			if !d.pastGrace(c.LastTransitionTime.Time) {
				d.hold(resource.HorizontalPodAutoscalers, h.Namespace, h.Name)
				continue
			}
			d.report(Problem{
				Ref:      r,
				Severity: Warning,
				Status:   firstNonEmpty(c.Reason, "ScalingInactive"),
				Message:  oneLine(c.Message),
				Since:    c.LastTransitionTime.Time,
			})
			continue
		}
		if c := hpaCond(h, autoscalingv2.ScalingLimited); c != nil && c.Status == corev1.ConditionTrue {
			if !d.pastGrace(c.LastTransitionTime.Time) {
				d.hold(resource.HorizontalPodAutoscalers, h.Namespace, h.Name)
				continue
			}
			d.report(Problem{
				Ref:      r,
				Severity: Warning,
				Status:   firstNonEmpty(c.Reason, "ScalingLimited"),
				Message:  oneLine(c.Message),
				Since:    c.LastTransitionTime.Time,
			})
			continue
		}
		if h.Spec.MaxReplicas > 0 && h.Status.CurrentReplicas >= h.Spec.MaxReplicas && h.Status.DesiredReplicas >= h.Spec.MaxReplicas {
			var since time.Time
			if h.Status.LastScaleTime != nil {
				since = h.Status.LastScaleTime.Time
			}
			if !d.pastGrace(since) {
				d.hold(resource.HorizontalPodAutoscalers, h.Namespace, h.Name)
				continue
			}
			d.report(Problem{
				Ref:      r,
				Severity: Warning,
				Status:   "AtMaxReplicas",
				Message:  "at maxReplicas (" + itoa(int64(h.Spec.MaxReplicas)) + ")",
				Since:    since,
			})
		}
	}
}

func (d *detector) pdbs() {
	for _, p := range d.in.PDBs {
		if p.Status.ExpectedPods == 0 {
			continue
		}
		if p.Status.ObservedGeneration > 0 && p.Status.ObservedGeneration < p.Generation {
			continue
		}
		r := ref(resource.PodDisruptionBudgets, p.Namespace, p.Name, p.UID)
		var disruptionCond *metav1.Condition
		syncFailed := false
		for i := range p.Status.Conditions {
			c := &p.Status.Conditions[i]
			if c.Type == policyv1.DisruptionAllowedCondition {
				disruptionCond = c
			}
			if (c.Type == policyv1.DisruptionAllowedCondition && c.Reason == policyv1.SyncFailedReason) ||
				(c.Type == "SyncFailed" && c.Status == metav1.ConditionTrue) {
				d.report(Problem{
					Ref:      r,
					Severity: Warning,
					Status:   "SyncFailed",
					Message:  oneLine(c.Message),
					Since:    c.LastTransitionTime.Time,
				})
				syncFailed = true
				break
			}
		}
		if syncFailed || p.Status.DisruptionsAllowed != 0 {
			continue
		}
		var since time.Time
		if disruptionCond != nil {
			since = disruptionCond.LastTransitionTime.Time
		}
		// Structural block (enough healthy pods, yet 0 allowed) is reported
		// immediately; transient block during rollout respects the grace period.
		if p.Status.CurrentHealthy < p.Status.DesiredHealthy && !d.pastGrace(since) {
			d.hold(resource.PodDisruptionBudgets, p.Namespace, p.Name)
			continue
		}
		d.report(Problem{
			Ref:      r,
			Severity: Warning,
			Status:   "NoDisruptionsAllowed",
			Message:  ratio(p.Status.CurrentHealthy, p.Status.DesiredHealthy, "healthy") + ", disruptions allowed: 0",
			Since:    since,
		})
	}
}

func hpaCond(h *autoscalingv2.HorizontalPodAutoscaler, t autoscalingv2.HorizontalPodAutoscalerConditionType) *autoscalingv2.HorizontalPodAutoscalerCondition {
	for i := range h.Status.Conditions {
		if h.Status.Conditions[i].Type == t {
			return &h.Status.Conditions[i]
		}
	}
	return nil
}

func jobCond(j *batchv1.Job, t batchv1.JobConditionType) *batchv1.JobCondition {
	for i := range j.Status.Conditions {
		if j.Status.Conditions[i].Type == t {
			return &j.Status.Conditions[i]
		}
	}
	return nil
}
