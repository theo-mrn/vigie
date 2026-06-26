package render

import (
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// replicasHealth is the health of a controller from desired/ready counts:
// scaled to zero is Done (inactive), fully ready OK, otherwise Warn.
func replicasHealth(desired, ready, updated, available int32) Health {
	switch {
	case desired == 0 && ready == 0:
		return HealthDone
	case ready >= desired && updated >= desired && available >= desired:
		return HealthOK
	default:
		return HealthWarn
	}
}

func readyCell(ready, desired int32, h Health) Cell {
	c := Cell{Text: ratio32(ready, desired)}
	if h != HealthDone {
		if ready >= desired {
			c.Health = HealthOK
		} else {
			c.Health = HealthWarn
		}
	}
	return c
}

// --- Deployments ---------------------------------------------------------

type deploymentRenderer struct{}

// Columns implements Renderer.
func (deploymentRenderer) Columns() []Column { return deploymentColumns() }

func deploymentColumns() []Column {
	return append([]Column{
		nameColumn(),
		numColumn("ready", "READY", 5),
		numColumn("up-to-date", "UP-TO-DATE", 10),
		numColumn("available", "AVAILABLE", 9),
		ageColumn(),
	}, append(containersColumns(), selectorColumn())...)
}

func deploymentHealth(d *appsv1.Deployment) Health {
	desired := int32PtrValue(d.Spec.Replicas, 1)
	for i := range d.Status.Conditions {
		c := &d.Status.Conditions[i]
		switch {
		case c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse:
			return HealthBad // ProgressDeadlineExceeded
		case c.Type == appsv1.DeploymentReplicaFailure && c.Status == corev1.ConditionTrue:
			return HealthBad
		case c.Type == appsv1.DeploymentAvailable && c.Status == corev1.ConditionFalse && desired > 0:
			return HealthBad
		}
	}
	if d.Spec.Paused {
		return HealthWarn
	}
	return replicasHealth(desired, d.Status.ReadyReplicas, d.Status.UpdatedReplicas, d.Status.AvailableReplicas)
}

// Row implements Renderer.
func (deploymentRenderer) Row(obj runtime.Object, now time.Time) Row {
	d, ok := asTyped[appsv1.Deployment](obj)
	if !ok {
		return fallbackRow(obj, deploymentColumns(), now)
	}
	desired := int32PtrValue(d.Spec.Replicas, 1)
	h := deploymentHealth(d)
	row := baseRow(&d.ObjectMeta, 8)
	row.Cells = append(row.Cells,
		Text(d.Name),
		readyCell(d.Status.ReadyReplicas, desired, h),
		int32Cell(d.Status.UpdatedReplicas),
		int32Cell(d.Status.AvailableReplicas),
		ageCell(row.Created, now),
	)
	row.Cells = appendContainerCells(row.Cells, d.Spec.Template.Spec.Containers)
	row.Cells = append(row.Cells, selectorCell(d.Spec.Selector))
	row.Health = h
	return row
}

// Details implements Renderer.
func (deploymentRenderer) Details(obj runtime.Object) Details {
	d, ok := asTyped[appsv1.Deployment](obj)
	if !ok {
		return genericDetails(obj)
	}
	var spec, status fields
	spec.add("Replicas", strconv.FormatInt(int64(int32PtrValue(d.Spec.Replicas, 1)), 10))
	strategy := string(d.Spec.Strategy.Type)
	if ru := d.Spec.Strategy.RollingUpdate; ru != nil {
		var parts []string
		if ru.MaxSurge != nil {
			parts = append(parts, "maxSurge="+ru.MaxSurge.String())
		}
		if ru.MaxUnavailable != nil {
			parts = append(parts, "maxUnavailable="+ru.MaxUnavailable.String())
		}
		if len(parts) > 0 {
			strategy += " (" + strings.Join(parts, ", ") + ")"
		}
	}
	spec.add("Strategy", strategy)
	spec.addAttr("Selector", metav1.FormatLabelSelector(d.Spec.Selector), AttrCode)
	if d.Spec.MinReadySeconds > 0 {
		spec.add("Min ready", strconv.FormatInt(int64(d.Spec.MinReadySeconds), 10)+"s")
	}
	if d.Spec.Paused {
		spec.addHealth("Paused", "True", HealthWarn)
	}
	spec.add("Revision", d.Annotations["deployment.kubernetes.io/revision"])
	h := deploymentHealth(d)
	status.addHealth("Ready", ratio32(d.Status.ReadyReplicas, int32PtrValue(d.Spec.Replicas, 1)), h)
	status.add("Replicas", replicaSummary(d.Status.Replicas, d.Status.UpdatedReplicas, d.Status.AvailableReplicas, d.Status.UnavailableReplicas))
	conds := make([]cond, 0, len(d.Status.Conditions))
	for _, c := range d.Status.Conditions {
		conds = append(conds, cond{string(c.Type), string(c.Status), c.Reason, c.Message})
	}
	return templateDetails(d.Namespace, metadataSections(&d.ObjectMeta), spec, status, conds, &d.Spec.Template)
}

func replicaSummary(total, updated, available, unavailable int32) string {
	return strconv.FormatInt(int64(total), 10) + " total, " +
		strconv.FormatInt(int64(updated), 10) + " updated, " +
		strconv.FormatInt(int64(available), 10) + " available, " +
		strconv.FormatInt(int64(unavailable), 10) + " unavailable"
}

// --- StatefulSets ----------------------------------------------------------

type statefulSetRenderer struct{}

// Columns implements Renderer.
func (statefulSetRenderer) Columns() []Column { return statefulSetColumns() }

func statefulSetColumns() []Column {
	return append([]Column{nameColumn(), numColumn("ready", "READY", 5), ageColumn()}, containersColumns()...)
}

func statefulSetHealth(s *appsv1.StatefulSet) Health {
	desired := int32PtrValue(s.Spec.Replicas, 1)
	h := replicasHealth(desired, s.Status.ReadyReplicas, s.Status.UpdatedReplicas, s.Status.AvailableReplicas)
	if h == HealthOK && s.Status.UpdateRevision != "" && s.Status.CurrentRevision != s.Status.UpdateRevision {
		return HealthWarn // rolling update in progress
	}
	return h
}

// Row implements Renderer.
func (statefulSetRenderer) Row(obj runtime.Object, now time.Time) Row {
	s, ok := asTyped[appsv1.StatefulSet](obj)
	if !ok {
		return fallbackRow(obj, statefulSetColumns(), now)
	}
	h := statefulSetHealth(s)
	row := baseRow(&s.ObjectMeta, 5)
	row.Cells = append(row.Cells,
		Text(s.Name),
		readyCell(s.Status.ReadyReplicas, int32PtrValue(s.Spec.Replicas, 1), h),
		ageCell(row.Created, now),
	)
	row.Cells = appendContainerCells(row.Cells, s.Spec.Template.Spec.Containers)
	row.Health = h
	return row
}

// Details implements Renderer.
func (statefulSetRenderer) Details(obj runtime.Object) Details {
	s, ok := asTyped[appsv1.StatefulSet](obj)
	if !ok {
		return genericDetails(obj)
	}
	var spec, status fields
	spec.add("Replicas", strconv.FormatInt(int64(int32PtrValue(s.Spec.Replicas, 1)), 10))
	spec.addLink("Service", s.Spec.ServiceName, ref(resource.Services.ID(), s.Namespace, s.Spec.ServiceName))
	spec.add("Update strategy", string(s.Spec.UpdateStrategy.Type))
	spec.add("Pod management", string(s.Spec.PodManagementPolicy))
	spec.addAttr("Selector", metav1.FormatLabelSelector(s.Spec.Selector), AttrCode)
	for _, t := range s.Spec.VolumeClaimTemplates {
		v := t.Name
		if q, ok := t.Spec.Resources.Requests[corev1.ResourceStorage]; ok {
			v += " " + q.String()
		}
		if sc := strPtr(t.Spec.StorageClassName); sc != "" {
			v += " (" + sc + ")"
		}
		spec.add("Volume claim template", v)
	}
	status.addHealth("Ready", ratio32(s.Status.ReadyReplicas, int32PtrValue(s.Spec.Replicas, 1)), statefulSetHealth(s))
	status.add("Current revision", s.Status.CurrentRevision)
	status.add("Update revision", s.Status.UpdateRevision)
	conds := make([]cond, 0, len(s.Status.Conditions))
	for _, c := range s.Status.Conditions {
		conds = append(conds, cond{string(c.Type), string(c.Status), c.Reason, c.Message})
	}
	return templateDetails(s.Namespace, metadataSections(&s.ObjectMeta), spec, status, conds, &s.Spec.Template)
}

// --- DaemonSets ------------------------------------------------------------

type daemonSetRenderer struct{}

// Columns implements Renderer.
func (daemonSetRenderer) Columns() []Column { return daemonSetColumns() }

func daemonSetColumns() []Column {
	return append([]Column{
		nameColumn(),
		numColumn("desired", "DESIRED", 7),
		numColumn("current", "CURRENT", 7),
		numColumn("ready", "READY", 5),
		numColumn("up-to-date", "UP-TO-DATE", 10),
		numColumn("available", "AVAILABLE", 9),
		column("node-selector", "NODE SELECTOR", 13, 1),
		ageColumn(),
	}, append(containersColumns(), selectorColumn())...)
}

func daemonSetHealth(d *appsv1.DaemonSet) Health {
	s := &d.Status
	if s.NumberMisscheduled > 0 {
		return HealthWarn
	}
	return replicasHealth(s.DesiredNumberScheduled, s.NumberReady, s.UpdatedNumberScheduled, s.NumberAvailable)
}

// Row implements Renderer.
func (daemonSetRenderer) Row(obj runtime.Object, now time.Time) Row {
	d, ok := asTyped[appsv1.DaemonSet](obj)
	if !ok {
		return fallbackRow(obj, daemonSetColumns(), now)
	}
	h := daemonSetHealth(d)
	s := &d.Status
	row := baseRow(&d.ObjectMeta, 11)
	ready := int32Cell(s.NumberReady)
	if h != HealthDone {
		ready.Health = HealthOK
		if s.NumberReady < s.DesiredNumberScheduled {
			ready.Health = HealthWarn
		}
	}
	row.Cells = append(row.Cells,
		Text(d.Name),
		int32Cell(s.DesiredNumberScheduled),
		int32Cell(s.CurrentNumberScheduled),
		ready,
		int32Cell(s.UpdatedNumberScheduled),
		int32Cell(s.NumberAvailable),
		codeCell(formatMap(d.Spec.Template.Spec.NodeSelector)),
		ageCell(row.Created, now),
	)
	row.Cells = appendContainerCells(row.Cells, d.Spec.Template.Spec.Containers)
	row.Cells = append(row.Cells, selectorCell(d.Spec.Selector))
	row.Health = h
	return row
}

// Details implements Renderer.
func (daemonSetRenderer) Details(obj runtime.Object) Details {
	d, ok := asTyped[appsv1.DaemonSet](obj)
	if !ok {
		return genericDetails(obj)
	}
	var spec, status fields
	spec.add("Update strategy", string(d.Spec.UpdateStrategy.Type))
	spec.addAttr("Selector", metav1.FormatLabelSelector(d.Spec.Selector), AttrCode)
	s := &d.Status
	status.addHealth("Ready", ratio32(s.NumberReady, s.DesiredNumberScheduled), daemonSetHealth(d))
	status.add("Scheduled", strconv.FormatInt(int64(s.CurrentNumberScheduled), 10)+" current, "+
		strconv.FormatInt(int64(s.UpdatedNumberScheduled), 10)+" up-to-date, "+
		strconv.FormatInt(int64(s.NumberAvailable), 10)+" available")
	if s.NumberMisscheduled > 0 {
		status.addHealth("Misscheduled", strconv.FormatInt(int64(s.NumberMisscheduled), 10), HealthWarn)
	}
	conds := make([]cond, 0, len(s.Conditions))
	for _, c := range s.Conditions {
		conds = append(conds, cond{string(c.Type), string(c.Status), c.Reason, c.Message})
	}
	return templateDetails(d.Namespace, metadataSections(&d.ObjectMeta), spec, status, conds, &d.Spec.Template)
}

// --- ReplicaSets -----------------------------------------------------------

type replicaSetRenderer struct{}

// Columns implements Renderer.
func (replicaSetRenderer) Columns() []Column { return replicaSetColumns() }

func replicaSetColumns() []Column {
	return append([]Column{
		nameColumn(),
		numColumn("desired", "DESIRED", 7),
		numColumn("current", "CURRENT", 7),
		numColumn("ready", "READY", 5),
		ageColumn(),
	}, append(containersColumns(), selectorColumn())...)
}

func replicaSetHealth(r *appsv1.ReplicaSet) Health {
	desired := int32PtrValue(r.Spec.Replicas, 1)
	for i := range r.Status.Conditions {
		if r.Status.Conditions[i].Type == appsv1.ReplicaSetReplicaFailure && r.Status.Conditions[i].Status == corev1.ConditionTrue {
			return HealthBad
		}
	}
	return replicasHealth(desired, r.Status.ReadyReplicas, r.Status.ReadyReplicas, r.Status.AvailableReplicas)
}

// Row implements Renderer.
func (replicaSetRenderer) Row(obj runtime.Object, now time.Time) Row {
	r, ok := asTyped[appsv1.ReplicaSet](obj)
	if !ok {
		return fallbackRow(obj, replicaSetColumns(), now)
	}
	h := replicaSetHealth(r)
	desired := int32PtrValue(r.Spec.Replicas, 1)
	row := baseRow(&r.ObjectMeta, 8)
	ready := int32Cell(r.Status.ReadyReplicas)
	if h != HealthDone {
		ready.Health = HealthOK
		if r.Status.ReadyReplicas < desired {
			ready.Health = HealthWarn
		}
	}
	row.Cells = append(row.Cells,
		Text(r.Name),
		int32Cell(desired),
		int32Cell(r.Status.Replicas),
		ready,
		ageCell(row.Created, now),
	)
	row.Cells = appendContainerCells(row.Cells, r.Spec.Template.Spec.Containers)
	row.Cells = append(row.Cells, selectorCell(r.Spec.Selector))
	row.Health = h
	return row
}

// Details implements Renderer.
func (replicaSetRenderer) Details(obj runtime.Object) Details {
	r, ok := asTyped[appsv1.ReplicaSet](obj)
	if !ok {
		return genericDetails(obj)
	}
	var spec, status fields
	spec.add("Replicas", strconv.FormatInt(int64(int32PtrValue(r.Spec.Replicas, 1)), 10))
	spec.addAttr("Selector", metav1.FormatLabelSelector(r.Spec.Selector), AttrCode)
	spec.add("Revision", r.Annotations["deployment.kubernetes.io/revision"])
	status.addHealth("Ready", ratio32(r.Status.ReadyReplicas, int32PtrValue(r.Spec.Replicas, 1)), replicaSetHealth(r))
	status.add("Replicas", strconv.FormatInt(int64(r.Status.Replicas), 10)+" current, "+
		strconv.FormatInt(int64(r.Status.AvailableReplicas), 10)+" available")
	conds := make([]cond, 0, len(r.Status.Conditions))
	for _, c := range r.Status.Conditions {
		conds = append(conds, cond{string(c.Type), string(c.Status), c.Reason, c.Message})
	}
	return templateDetails(r.Namespace, metadataSections(&r.ObjectMeta), spec, status, conds, &r.Spec.Template)
}

// --- Jobs --------------------------------------------------------------------

type jobRenderer struct{}

// Columns implements Renderer.
func (jobRenderer) Columns() []Column { return jobColumns() }

func jobColumns() []Column {
	return append([]Column{
		nameColumn(),
		column("status", "STATUS", 8, 0),
		numColumn("completions", "COMPLETIONS", 11),
		numColumn("duration", "DURATION", 8),
		ageColumn(),
	}, append(containersColumns(), selectorColumn())...)
}

func hasJobCondition(j *batchv1.Job, t batchv1.JobConditionType) bool {
	for i := range j.Status.Conditions {
		if j.Status.Conditions[i].Type == t && j.Status.Conditions[i].Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// jobStatus is kubectl's (≥ 1.28) job STATUS column, with its health.
func jobStatus(j *batchv1.Job) (string, Health) {
	switch {
	case hasJobCondition(j, batchv1.JobComplete):
		return "Complete", HealthDone
	case hasJobCondition(j, batchv1.JobFailed):
		return "Failed", HealthBad
	case j.DeletionTimestamp != nil:
		return "Terminating", HealthWarn
	case hasJobCondition(j, batchv1.JobSuspended):
		return "Suspended", HealthWarn
	case hasJobCondition(j, batchv1.JobFailureTarget):
		return "FailureTarget", HealthBad
	case hasJobCondition(j, batchv1.JobSuccessCriteriaMet):
		return "SuccessCriteriaMet", HealthOK
	default:
		return "Running", HealthOK
	}
}

func jobCompletions(j *batchv1.Job) string {
	succeeded := strconv.FormatInt(int64(j.Status.Succeeded), 10)
	switch {
	case j.Spec.Completions != nil:
		return succeeded + "/" + strconv.FormatInt(int64(*j.Spec.Completions), 10)
	case j.Spec.Parallelism == nil:
		return succeeded + "/1"
	case *j.Spec.Parallelism > 1:
		return succeeded + "/1 of " + strconv.FormatInt(int64(*j.Spec.Parallelism), 10)
	default:
		return succeeded + "/1"
	}
}

func jobDuration(j *batchv1.Job, now time.Time) string {
	switch {
	case j.Status.StartTime == nil:
		return ""
	case j.Status.CompletionTime == nil:
		return humanDuration(now.Sub(j.Status.StartTime.Time))
	default:
		return humanDuration(j.Status.CompletionTime.Sub(j.Status.StartTime.Time))
	}
}

// jobDurationCell is the DURATION cell: time-relative while the job runs
// (it grows with the clock), fixed once it completed.
func jobDurationCell(j *batchv1.Job, now time.Time) Cell {
	c := Text(jobDuration(j, now))
	if j.Status.StartTime != nil && j.Status.CompletionTime == nil {
		c.Time = j.Status.StartTime.Time
	}
	return c
}

// Row implements Renderer.
func (jobRenderer) Row(obj runtime.Object, now time.Time) Row {
	j, ok := asTyped[batchv1.Job](obj)
	if !ok {
		return fallbackRow(obj, jobColumns(), now)
	}
	status, h := jobStatus(j)
	row := baseRow(&j.ObjectMeta, 8)
	row.Cells = append(row.Cells,
		Text(j.Name),
		Cell{Text: status, Health: h},
		Text(jobCompletions(j)),
		jobDurationCell(j, now),
		ageCell(row.Created, now),
	)
	row.Cells = appendContainerCells(row.Cells, j.Spec.Template.Spec.Containers)
	row.Cells = append(row.Cells, selectorCell(j.Spec.Selector))
	row.Health = h
	return row
}

// Details implements Renderer.
func (jobRenderer) Details(obj runtime.Object) Details {
	j, ok := asTyped[batchv1.Job](obj)
	if !ok {
		return genericDetails(obj)
	}
	var spec, status fields
	if j.Spec.Completions != nil {
		spec.add("Completions", strconv.FormatInt(int64(*j.Spec.Completions), 10))
	}
	if j.Spec.Parallelism != nil {
		spec.add("Parallelism", strconv.FormatInt(int64(*j.Spec.Parallelism), 10))
	}
	if j.Spec.CompletionMode != nil {
		spec.add("Completion mode", string(*j.Spec.CompletionMode))
	}
	if j.Spec.BackoffLimit != nil {
		spec.add("Backoff limit", strconv.FormatInt(int64(*j.Spec.BackoffLimit), 10))
	}
	if j.Spec.ActiveDeadlineSeconds != nil {
		spec.add("Active deadline", strconv.FormatInt(*j.Spec.ActiveDeadlineSeconds, 10)+"s")
	}
	if j.Spec.TTLSecondsAfterFinished != nil {
		spec.add("TTL after finished", strconv.FormatInt(int64(*j.Spec.TTLSecondsAfterFinished), 10)+"s")
	}
	if j.Spec.Suspend != nil {
		spec.add("Suspend", boolText(*j.Spec.Suspend))
	}
	spec.addAttr("Selector", metav1.FormatLabelSelector(j.Spec.Selector), AttrCode)
	st, h := jobStatus(j)
	status.addHealth("Status", st, h)
	status.add("Completions", jobCompletions(j))
	status.add("Started", formatMetaTime(j.Status.StartTime))
	status.add("Completed", formatMetaTime(j.Status.CompletionTime))
	if j.Status.StartTime != nil && j.Status.CompletionTime != nil {
		status.add("Duration", jobDuration(j, time.Time{}))
	}
	status.add("Pods", strconv.FormatInt(int64(j.Status.Active), 10)+" active, "+
		strconv.FormatInt(int64(j.Status.Succeeded), 10)+" succeeded, "+
		strconv.FormatInt(int64(j.Status.Failed), 10)+" failed")
	conds := make([]cond, 0, len(j.Status.Conditions))
	for _, c := range j.Status.Conditions {
		conds = append(conds, cond{string(c.Type), string(c.Status), c.Reason, c.Message})
	}
	return templateDetails(j.Namespace, metadataSections(&j.ObjectMeta), spec, status, conds, &j.Spec.Template)
}

// --- CronJobs ----------------------------------------------------------------

type cronJobRenderer struct{}

// Columns implements Renderer.
func (cronJobRenderer) Columns() []Column { return cronJobColumns() }

func cronJobColumns() []Column {
	return append([]Column{
		nameColumn(),
		column("schedule", "SCHEDULE", 10, 1),
		column("timezone", "TIMEZONE", 8, 0),
		column("suspend", "SUSPEND", 7, 0),
		numColumn("active", "ACTIVE", 6),
		sinceColumn("last-schedule", "LAST SCHEDULE"),
		ageColumn(),
	}, append(containersColumns(), selectorColumn())...)
}

func cronJobHealth(c *batchv1.CronJob) Health {
	if c.Spec.Suspend != nil && *c.Spec.Suspend {
		return HealthUnknown
	}
	return HealthOK
}

// Row implements Renderer.
func (cronJobRenderer) Row(obj runtime.Object, now time.Time) Row {
	c, ok := asTyped[batchv1.CronJob](obj)
	if !ok {
		return fallbackRow(obj, cronJobColumns(), now)
	}
	row := baseRow(&c.ObjectMeta, 10)
	suspend := Text(boolPtrText(c.Spec.Suspend))
	if c.Spec.Suspend != nil && *c.Spec.Suspend {
		suspend.Health = HealthWarn
	}
	row.Cells = append(row.Cells,
		Text(c.Name),
		codeCell(c.Spec.Schedule),
		textOrNone(strPtr(c.Spec.TimeZone)),
		suspend,
		intCell(len(c.Status.Active)),
		sinceCell(c.Status.LastScheduleTime, now),
		ageCell(row.Created, now),
	)
	row.Cells = appendContainerCells(row.Cells, c.Spec.JobTemplate.Spec.Template.Spec.Containers)
	row.Cells = append(row.Cells, selectorCell(c.Spec.JobTemplate.Spec.Selector))
	row.Health = cronJobHealth(c)
	return row
}

// Details implements Renderer.
func (cronJobRenderer) Details(obj runtime.Object) Details {
	c, ok := asTyped[batchv1.CronJob](obj)
	if !ok {
		return genericDetails(obj)
	}
	var spec, status fields
	spec.addAttr("Schedule", c.Spec.Schedule, AttrCode)
	spec.add("Time zone", strPtr(c.Spec.TimeZone))
	suspendH := HealthUnknown
	if c.Spec.Suspend != nil && *c.Spec.Suspend {
		suspendH = HealthWarn
	}
	spec.addHealth("Suspend", boolPtrText(c.Spec.Suspend), suspendH)
	spec.add("Concurrency policy", string(c.Spec.ConcurrencyPolicy))
	if c.Spec.StartingDeadlineSeconds != nil {
		spec.add("Starting deadline", strconv.FormatInt(*c.Spec.StartingDeadlineSeconds, 10)+"s")
	}
	if c.Spec.SuccessfulJobsHistoryLimit != nil {
		spec.add("Successful history", strconv.FormatInt(int64(*c.Spec.SuccessfulJobsHistoryLimit), 10))
	}
	if c.Spec.FailedJobsHistoryLimit != nil {
		spec.add("Failed history", strconv.FormatInt(int64(*c.Spec.FailedJobsHistoryLimit), 10))
	}
	status.add("Last schedule", formatMetaTime(c.Status.LastScheduleTime))
	status.add("Last success", formatMetaTime(c.Status.LastSuccessfulTime))
	for _, a := range c.Status.Active {
		ns := a.Namespace
		if ns == "" {
			ns = c.Namespace
		}
		status.addLink("Active job", a.Name, ref(resource.Jobs.ID(), ns, a.Name))
	}
	tmpl := c.Spec.JobTemplate.Spec.Template
	return templateDetails(c.Namespace, metadataSections(&c.ObjectMeta), spec, status, nil, &tmpl)
}
