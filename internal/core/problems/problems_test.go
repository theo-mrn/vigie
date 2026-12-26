package problems_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// ---- fixtures --------------------------------------------------------------------------------

var now = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

const ns = "default"

// at is a timestamp d before now.
func at(d time.Duration) metav1.Time { return metav1.NewTime(now.Add(-d)) }

func tp(d time.Duration) *metav1.Time { t := at(d); return &t }

func ptrTo[T any](v T) *T { return &v }

func uid(name string) types.UID { return types.UID("uid-" + name) }

func meta(name string, age time.Duration) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name: name, Namespace: ns, UID: uid(name),
		ResourceVersion: "rv-" + name, CreationTimestamp: at(age),
	}
}

func ctrl(apiVersion, kind, name string) metav1.OwnerReference {
	return metav1.OwnerReference{APIVersion: apiVersion, Kind: kind, Name: name, UID: uid(name), Controller: ptrTo(true)}
}

type podMod func(*corev1.Pod)

// mkPod is a healthy running pod (one container "app", ready for 1h).
func mkPod(name string, mods ...podMod) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: meta(name, time.Hour),
		Spec: corev1.PodSpec{
			Containers:    []corev1.Container{{Name: "app"}},
			RestartPolicy: corev1.RestartPolicyAlways,
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: at(time.Hour)},
				{Type: corev1.ContainersReady, Status: corev1.ConditionTrue, LastTransitionTime: at(time.Hour)},
				{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: at(time.Hour)},
			},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "app", Ready: true,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: at(time.Hour)}},
			}},
		},
	}
	for _, m := range mods {
		m(p)
	}
	return p
}

func phase(ph corev1.PodPhase) podMod { return func(p *corev1.Pod) { p.Status.Phase = ph } }

func created(age time.Duration) podMod {
	return func(p *corev1.Pod) { p.CreationTimestamp = at(age) }
}

func ownedBy(apiVersion, kind, name string) podMod {
	return func(p *corev1.Pod) { p.OwnerReferences = []metav1.OwnerReference{ctrl(apiVersion, kind, name)} }
}

func setCond(p *corev1.Pod, t corev1.PodConditionType, s corev1.ConditionStatus, reason, msg string, since time.Duration) {
	c := corev1.PodCondition{Type: t, Status: s, Reason: reason, Message: msg, LastTransitionTime: at(since)}
	for i := range p.Status.Conditions {
		if p.Status.Conditions[i].Type == t {
			p.Status.Conditions[i] = c
			return
		}
	}
	p.Status.Conditions = append(p.Status.Conditions, c)
}

// notReady marks the pod and its first container not ready since d.
func notReady(since time.Duration) podMod {
	return func(p *corev1.Pod) {
		setCond(p, corev1.PodReady, corev1.ConditionFalse, "ContainersNotReady", "", since)
		setCond(p, corev1.ContainersReady, corev1.ConditionFalse, "ContainersNotReady", "", since)
		p.Status.ContainerStatuses[0].Ready = false
	}
}

// waiting puts the first container in a waiting state (and the pod unready).
func waiting(reason, msg string) podMod {
	return func(p *corev1.Pod) {
		notReady(10 * time.Minute)(p)
		p.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: msg}}
	}
}

// lastTerm records a previous termination of the first container.
func lastTerm(reason string, code int32, finished time.Duration, restarts int32) podMod {
	return func(p *corev1.Pod) {
		cs := &p.Status.ContainerStatuses[0]
		cs.RestartCount = restarts
		cs.LastTerminationState = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			Reason: reason, ExitCode: code, StartedAt: at(finished + time.Minute), FinishedAt: at(finished),
		}}
	}
}

// pending is a pod not yet started: phase Pending, created age ago, no ready.
func pending(age time.Duration) podMod {
	return func(p *corev1.Pod) {
		p.CreationTimestamp = at(age)
		p.Status.Phase = corev1.PodPending
		p.Status.Conditions = []corev1.PodCondition{
			{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: at(age)},
		}
		p.Status.ContainerStatuses = nil
	}
}

func unschedulable(since time.Duration) podMod {
	return func(p *corev1.Pod) {
		pending(time.Hour)(p)
		setCond(p, corev1.PodScheduled, corev1.ConditionFalse, corev1.PodReasonUnschedulable,
			"0/3 nodes are available: 3 Insufficient cpu.", since)
	}
}

// withInit adds an init container "init-db" with the given state; the main
// container waits in PodInitializing.
func withInit(state corev1.ContainerState, last *corev1.ContainerStateTerminated) podMod {
	return func(p *corev1.Pod) {
		p.Status.Phase = corev1.PodPending
		p.Spec.InitContainers = []corev1.Container{{Name: "init-db"}}
		p.Status.InitContainerStatuses = []corev1.ContainerStatus{{
			Name: "init-db", State: state, RestartCount: 3,
			LastTerminationState: corev1.ContainerState{Terminated: last},
		}}
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name:  "app",
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}},
		}}
		setCond(p, corev1.PodReady, corev1.ConditionFalse, "", "", 10*time.Minute)
		setCond(p, corev1.ContainersReady, corev1.ConditionFalse, "", "", 10*time.Minute)
	}
}

func rs(name, deployment string) *appsv1.ReplicaSet {
	r := &appsv1.ReplicaSet{ObjectMeta: meta(name, 24*time.Hour)}
	if deployment != "" {
		r.OwnerReferences = []metav1.OwnerReference{ctrl("apps/v1", "Deployment", deployment)}
	}
	return r
}

type deployMod func(*appsv1.Deployment)

// mkDeploy is a deployment whose rollout is complete, with avail available
// replicas (Available=False since 10m when avail < replicas).
func mkDeploy(name string, replicas, avail int32, mods ...deployMod) *appsv1.Deployment {
	availCond := appsv1.DeploymentCondition{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue,
		Reason: "MinimumReplicasAvailable", LastTransitionTime: at(24 * time.Hour)}
	if avail < replicas {
		availCond.Status, availCond.Reason, availCond.LastTransitionTime = corev1.ConditionFalse, "MinimumReplicasUnavailable", at(10*time.Minute)
	}
	d := &appsv1.Deployment{
		ObjectMeta: meta(name, 48*time.Hour),
		Spec:       appsv1.DeploymentSpec{Replicas: ptrTo(replicas)},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 1, Replicas: replicas, UpdatedReplicas: replicas,
			ReadyReplicas: avail, AvailableReplicas: avail,
			Conditions: []appsv1.DeploymentCondition{
				availCond,
				{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "NewReplicaSetAvailable",
					LastUpdateTime: at(24 * time.Hour), LastTransitionTime: at(24 * time.Hour)},
			},
		},
	}
	d.Generation = 1
	for _, m := range mods {
		m(d)
	}
	return d
}

func deployCond(t appsv1.DeploymentConditionType, s corev1.ConditionStatus, reason, msg string) deployMod {
	return func(d *appsv1.Deployment) {
		c := appsv1.DeploymentCondition{Type: t, Status: s, Reason: reason, Message: msg,
			LastUpdateTime: at(5 * time.Minute), LastTransitionTime: at(5 * time.Minute)}
		for i := range d.Status.Conditions {
			if d.Status.Conditions[i].Type == t {
				d.Status.Conditions[i] = c
				return
			}
		}
		d.Status.Conditions = append(d.Status.Conditions, c)
	}
}

func mkSts(name string, replicas, ready int32) *appsv1.StatefulSet {
	s := &appsv1.StatefulSet{
		ObjectMeta: meta(name, 48*time.Hour),
		Spec:       appsv1.StatefulSetSpec{Replicas: ptrTo(replicas)},
		Status:     appsv1.StatefulSetStatus{ObservedGeneration: 1, Replicas: replicas, ReadyReplicas: ready},
	}
	s.Generation = 1
	return s
}

func mkDs(name string, desired, ready, misscheduled int32) *appsv1.DaemonSet {
	s := &appsv1.DaemonSet{
		ObjectMeta: meta(name, 48*time.Hour),
		Status: appsv1.DaemonSetStatus{ObservedGeneration: 1, DesiredNumberScheduled: desired,
			CurrentNumberScheduled: desired, NumberReady: ready, NumberMisscheduled: misscheduled},
	}
	s.Generation = 1
	return s
}

// mkJob is a job created age ago; cond is "" (running), "Failed" or
// "Complete", set finished ago; cronjob is its owner ("" for none).
func mkJob(name, cronjob string, age time.Duration, cond batchv1.JobConditionType, finished time.Duration) *batchv1.Job {
	j := &batchv1.Job{ObjectMeta: meta(name, age)}
	if cronjob != "" {
		j.OwnerReferences = []metav1.OwnerReference{ctrl("batch/v1", "CronJob", cronjob)}
	}
	switch cond {
	case batchv1.JobFailed:
		j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
			Reason: "BackoffLimitExceeded", Message: "Job has reached the specified backoff limit",
			LastTransitionTime: at(finished)}}
	case batchv1.JobComplete:
		j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue,
			LastTransitionTime: at(finished)}}
	}
	return j
}

func nodeCond(t corev1.NodeConditionType, s corev1.ConditionStatus, msg string) corev1.NodeCondition {
	return corev1.NodeCondition{Type: t, Status: s, Message: msg, LastTransitionTime: at(5 * time.Minute)}
}

func mkNode(name string, cordoned bool, conds ...corev1.NodeCondition) *corev1.Node {
	n := &corev1.Node{ObjectMeta: meta(name, 48*time.Hour)}
	n.Namespace = ""
	n.Spec.Unschedulable = cordoned
	n.Status.Conditions = conds
	return n
}

func healthyNode(name string) *corev1.Node {
	return mkNode(name, false,
		nodeCond(corev1.NodeReady, corev1.ConditionTrue, "kubelet is posting ready status"),
		nodeCond(corev1.NodeMemoryPressure, corev1.ConditionFalse, ""))
}

func mkPVC(name string, ph corev1.PersistentVolumeClaimPhase, age time.Duration) *corev1.PersistentVolumeClaim {
	c := &corev1.PersistentVolumeClaim{ObjectMeta: meta(name, age)}
	c.Status.Phase = ph
	return c
}

func involved(apiVersion, kind, namespace, name string) corev1.ObjectReference {
	return corev1.ObjectReference{APIVersion: apiVersion, Kind: kind, Namespace: namespace, Name: name, UID: uid(name)}
}

func podRef(name string) corev1.ObjectReference { return involved("v1", "Pod", ns, name) }

// mkEvent is an event first seen 20m ago and last seen last ago.
func mkEvent(typ, reason, msg string, obj corev1.ObjectReference, last time.Duration, count int32) *corev1.Event {
	return &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: obj.Name + "." + reason, Namespace: ns},
		InvolvedObject: obj, Type: typ, Reason: reason, Message: msg, Count: count,
		FirstTimestamp: at(20 * time.Minute), LastTimestamp: at(last),
	}
}

func warn(reason, msg string, obj corev1.ObjectReference, last time.Duration, count int32) *corev1.Event {
	return mkEvent(corev1.EventTypeWarning, reason, msg, obj, last, count)
}

func crdKind(group, res, kind string) resource.Kind {
	return resource.Kind{
		GVR: schema.GroupVersionResource{Group: group, Version: "v1", Resource: res},
		GVK: schema.GroupVersionKind{Group: group, Version: "v1", Kind: kind}, Namespaced: true, CRD: true,
	}
}

var (
	argoKind  = crdKind("argoproj.io", "applications", "Application")
	certKind  = crdKind("cert-manager.io", "certificates", "Certificate")
	helmKind  = crdKind("helm.toolkit.fluxcd.io", "helmreleases", "HelmRelease")
	argoNS    = "argocd"
	rfc3339At = func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
)

func mkCustom(name, namespace string, status map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"status": status}}
	u.SetName(name)
	u.SetNamespace(namespace)
	u.SetUID(uid(name))
	u.SetResourceVersion("rv-" + name)
	return u
}

func cond(t, status, reason, msg string, since time.Duration) map[string]any {
	return map[string]any{"type": t, "status": status, "reason": reason, "message": msg,
		"lastTransitionTime": rfc3339At(since)}
}

func conds(cs ...map[string]any) []any {
	out := make([]any, len(cs))
	for i := range cs {
		out[i] = cs[i]
	}
	return out
}

// ---- assertions ------------------------------------------------------------------------------

// want is the expected shape of one problem. msg is matched exactly unless
// msgContains is set; owner is Owner.String(), "" meaning no owner.
type want struct {
	ref         string
	sev         problems.Severity
	status      string
	msg         string
	msgContains bool
	owner       string
}

type tcase struct {
	name  string
	in    problems.Input
	opts  problems.Options
	want  []want
	check func(t *testing.T, got []problems.Problem)
}

func run(t *testing.T, cases []tcase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.in
			if in.Now.IsZero() {
				in.Now = now
			}
			got := problems.Detect(in, tc.opts)
			assertProblems(t, got, tc.want)
			if tc.check != nil && !t.Failed() {
				tc.check(t, got)
			}
		})
	}
}

func assertProblems(t *testing.T, got []problems.Problem, ws []want) {
	t.Helper()
	if len(got) != len(ws) {
		t.Fatalf("got %d problems, want %d:\n%s", len(got), len(ws), dump(got))
	}
	for i, w := range ws {
		g := got[i]
		if g.Ref.String() != w.ref {
			t.Errorf("[%d] ref = %q, want %q\n%s", i, g.Ref.String(), w.ref, dump(got))
			continue
		}
		if g.Severity != w.sev {
			t.Errorf("%s: severity = %v, want %v", w.ref, g.Severity, w.sev)
		}
		if g.Status != w.status {
			t.Errorf("%s: status = %q, want %q", w.ref, g.Status, w.status)
		}
		if w.msgContains {
			if !strings.Contains(g.Message, w.msg) {
				t.Errorf("%s: message = %q, want it to contain %q", w.ref, g.Message, w.msg)
			}
		} else if g.Message != w.msg {
			t.Errorf("%s: message = %q, want %q", w.ref, g.Message, w.msg)
		}
		owner := ""
		if g.Owner != nil {
			owner = g.Owner.String()
		}
		if owner != w.owner {
			t.Errorf("%s: owner = %q, want %q", w.ref, owner, w.owner)
		}
	}
}

func dump(ps []problems.Problem) string {
	var b strings.Builder
	for _, p := range ps {
		b.WriteString("  " + p.Severity.String() + " " + p.Ref.String() + " [" + p.Status + "] " + p.Message + "\n")
	}
	return b.String()
}

func since(want time.Duration) func(t *testing.T, got []problems.Problem) {
	return func(t *testing.T, got []problems.Problem) {
		t.Helper()
		if exp := now.Add(-want); !got[0].Since.Equal(exp) {
			t.Errorf("Since = %v, want %v", got[0].Since, exp)
		}
	}
}

// ---- pods ------------------------------------------------------------------------------------

func TestPods(t *testing.T) {
	podOf := func(p *corev1.Pod) problems.Input { return problems.Input{Pods: []*corev1.Pod{p}} }
	running := func(name string, mods ...podMod) problems.Input { return podOf(mkPod(name, mods...)) }

	run(t, []tcase{
		{name: "healthy running pod", in: running("web")},
		{
			name: "succeeded pod is ignored",
			in: running("done", phase(corev1.PodSucceeded), func(p *corev1.Pod) {
				p.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}}
			}),
		},
		{
			name: "CrashLoopBackOff shows the last exit reason and code",
			in: running("web", waiting("CrashLoopBackOff", "back-off 5m0s restarting failed container"),
				lastTerm("OOMKilled", 137, 2*time.Minute, 5)),
			want: []want{{ref: "pods/default/web", sev: problems.Critical, status: "CrashLoopBackOff",
				msg: "last exit: OOMKilled (exit 137) · 5 restarts"}},
			check: func(t *testing.T, got []problems.Problem) {
				since(10*time.Minute)(t, got)
				if got[0].Restarts != 5 {
					t.Errorf("Restarts = %d, want 5", got[0].Restarts)
				}
				if got[0].Ref.UID != uid("web") || got[0].ResourceVersion != "rv-web" {
					t.Errorf("UID/ResourceVersion = %q/%q", got[0].Ref.UID, got[0].ResourceVersion)
				}
			},
		},
		{
			name: "CrashLoopBackOff in a multi-container pod names the container",
			in: running("web", func(p *corev1.Pod) {
				p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: "sidecar"})
			}, waiting("CrashLoopBackOff", ""), lastTerm("Error", 1, time.Minute, 2)),
			want: []want{{ref: "pods/default/web", sev: problems.Critical, status: "CrashLoopBackOff",
				msg: "app: last exit: Error (exit 1) · 2 restarts"}},
		},
		{
			// Recent kubelets (seen on Kubernetes 1.37) keep the container
			// terminated during the back-off instead of waiting.
			name: "crash loop reported terminated during the back-off is CrashLoopBackOff",
			in: running("web", notReady(10*time.Minute), func(p *corev1.Pod) {
				p.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					Reason: "Error", ExitCode: 1, StartedAt: at(40 * time.Second), FinishedAt: at(35 * time.Second),
				}}
			}, lastTerm("Error", 1, 2*time.Minute, 5)),
			want: []want{{ref: "pods/default/web", sev: problems.Critical, status: "CrashLoopBackOff",
				msg: "last exit: Error (exit 1) · 5 restarts"}},
		},
		{
			name: "a terminated container that never restarted is not a crash loop yet",
			in: running("web", func(p *corev1.Pod) {
				p.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					Reason: "Error", ExitCode: 1, FinishedAt: at(5 * time.Second),
				}}
			}),
		},
		{
			name: "ImagePullBackOff is critical with the kubelet message",
			in: running("web", phase(corev1.PodPending), created(30*time.Second),
				waiting("ImagePullBackOff", "Back-off pulling image \"nginx:nope\"")),
			want: []want{{ref: "pods/default/web", sev: problems.Critical, status: "ImagePullBackOff",
				msg: "Back-off pulling image \"nginx:nope\""}},
		},
		{
			name: "CreateContainerConfigError is critical at once",
			in: running("web", phase(corev1.PodPending), created(10*time.Second),
				waiting("CreateContainerConfigError", "secret \"db\" not found")),
			want: []want{{ref: "pods/default/web", sev: problems.Critical, status: "CreateContainerConfigError",
				msg: "secret \"db\" not found"}},
		},
		{
			name: "init container in CrashLoopBackOff is prefixed Init:",
			in: running("web", withInit(
				corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
				&corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 1, FinishedAt: at(time.Minute)})),
			want: []want{{ref: "pods/default/web", sev: problems.Critical, status: "Init:CrashLoopBackOff",
				msg: "init-db: last exit: Error (exit 1) · 3 restarts"}},
			check: func(t *testing.T, got []problems.Problem) {
				if got[0].Restarts != 3 {
					t.Errorf("Restarts = %d, want 3 (init restarts count)", got[0].Restarts)
				}
			},
		},
		{
			name: "init container failed with restartPolicy Never (pod still Pending)",
			in: running("web", withInit(
				corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 2, FinishedAt: at(time.Minute)}}, nil),
				func(p *corev1.Pod) { p.Spec.RestartPolicy = corev1.RestartPolicyNever }),
			want: []want{{ref: "pods/default/web", sev: problems.Critical, status: "Init:Error",
				msg: "init container init-db: Error (exit 2)"}},
			check: since(time.Minute),
		},
		{
			name: "init container failed with restartPolicy Always is not final",
			in: running("web", withInit(
				corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 2, FinishedAt: at(time.Minute)}}, nil),
				created(time.Minute)),
		},
		{
			name: "init container failed with restartPolicy Never (pod phase Failed)",
			in: running("web", withInit(
				corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 2, FinishedAt: at(time.Minute)}}, nil),
				phase(corev1.PodFailed),
				func(p *corev1.Pod) { p.Spec.RestartPolicy = corev1.RestartPolicyNever }),
			want: []want{{ref: "pods/default/web", sev: problems.Critical, status: "Init:Error",
				msg: "init container init-db: Error (exit 2)"}},
		},
		{name: "pending pod within grace is ignored", in: running("web", pending(time.Minute))},
		{
			name:  "pending pod past grace without detail",
			in:    running("web", pending(10*time.Minute)),
			want:  []want{{ref: "pods/default/web", sev: problems.Warning, status: "Pending"}},
			check: since(10 * time.Minute),
		},
		{
			name: "ContainerCreating past grace carries the FailedMount event",
			in: problems.Input{
				Pods: []*corev1.Pod{mkPod("web", pending(10*time.Minute), func(p *corev1.Pod) {
					p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app",
						State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}}}
				})},
				Events: []*corev1.Event{warn("FailedMount",
					"MountVolume.SetUp failed for volume \"cfg\" : configmap \"cfg\" not found", podRef("web"), time.Minute, 4)},
			},
			want: []want{{ref: "pods/default/web", sev: problems.Warning, status: "ContainerCreating · FailedMount",
				msg: "MountVolume.SetUp failed for volume \"cfg\" : configmap \"cfg\" not found (×4)"}},
		},
		{
			name: "unschedulable pod is critical with the scheduler message",
			in:   running("web", unschedulable(2*time.Minute)),
			want: []want{{ref: "pods/default/web", sev: problems.Critical, status: "Unschedulable",
				msg: "0/3 nodes are available: 3 Insufficient cpu."}},
			check: since(2 * time.Minute),
		},
		{
			name: "unschedulable for less than Grace/3 is ignored",
			in:   running("web", unschedulable(30*time.Second)),
		},
		{
			name: "unschedulable for less than Grace/3 is ignored even with its FailedScheduling event",
			in: problems.Input{
				Pods: []*corev1.Pod{mkPod("web", unschedulable(30*time.Second))},
				Events: []*corev1.Event{warn("FailedScheduling", "0/3 nodes are available: 3 Insufficient cpu.",
					podRef("web"), 30*time.Second, 1)},
			},
		},
		{
			name:  "running pod not ready past grace",
			in:    running("web", notReady(5*time.Minute)),
			want:  []want{{ref: "pods/default/web", sev: problems.Warning, status: "NotReady", msg: "not ready: app"}},
			check: since(5 * time.Minute),
		},
		{
			name: "running pod not ready past grace takes the Unhealthy event message",
			in: problems.Input{
				Pods: []*corev1.Pod{mkPod("web", notReady(5*time.Minute))},
				Events: []*corev1.Event{warn("Unhealthy", "Readiness probe failed: HTTP probe failed with statuscode: 503",
					podRef("web"), time.Minute, 12)},
			},
			want: []want{{ref: "pods/default/web", sev: problems.Warning, status: "NotReady",
				msg: "Readiness probe failed: HTTP probe failed with statuscode: 503 (×12)"}},
		},
		{name: "running pod not ready within grace is ignored", in: running("web", notReady(time.Minute))},
		{
			name: "not ready without a running unready container (readiness gate) is ignored",
			in: running("web", notReady(5*time.Minute), func(p *corev1.Pod) {
				p.Status.ContainerStatuses[0].Ready = true
			}),
		},
		{
			name: "recent restart is a warning",
			in:   running("web", lastTerm("Error", 1, 10*time.Minute, 1)),
			want: []want{{ref: "pods/default/web", sev: problems.Warning, status: "Restarted",
				msg: "restarted 10m ago: Error (exit 1)"}},
			check: func(t *testing.T, got []problems.Problem) {
				since(10*time.Minute)(t, got)
				if got[0].Restarts != 1 {
					t.Errorf("Restarts = %d, want 1", got[0].Restarts)
				}
			},
		},
		{
			name: "recent OOMKilled restart",
			in:   running("web", lastTerm("OOMKilled", 137, 30*time.Second, 3)),
			want: []want{{ref: "pods/default/web", sev: problems.Warning, status: "OOMKilled",
				msg: "restarted just now: OOMKilled (exit 137)"}},
		},
		{
			name: "recent restart in a multi-container pod names the container",
			in: running("web", func(p *corev1.Pod) {
				p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: "sidecar"})
				p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, corev1.ContainerStatus{
					Name: "sidecar", Ready: true, RestartCount: 1,
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
					LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
						Reason: "Error", ExitCode: 2, FinishedAt: at(5 * time.Minute)}},
				})
			}, lastTerm("Error", 1, 30*time.Minute, 1)),
			want: []want{{ref: "pods/default/web", sev: problems.Warning, status: "Restarted",
				msg: "sidecar restarted 5m ago: Error (exit 2)"}},
		},
		{name: "old restart is ignored", in: running("web", lastTerm("OOMKilled", 137, 2*time.Hour, 1))},
		{
			name: "stuck terminating pod lists its finalizers",
			in: running("web", func(p *corev1.Pod) {
				p.DeletionTimestamp = tp(10 * time.Minute)
				p.Finalizers = []string{"example.com/protect"}
			}),
			want: []want{{ref: "pods/default/web", sev: problems.Warning, status: "Terminating",
				msg: "deletion requested 10m ago · finalizers: example.com/protect"}},
		},
		{
			name: "terminating for days",
			in:   running("web", func(p *corev1.Pod) { p.DeletionTimestamp = tp(50 * time.Hour) }),
			want: []want{{ref: "pods/default/web", sev: problems.Warning, status: "Terminating",
				msg: "deletion requested 2d ago"}},
		},
		{
			name: "terminating for hours",
			in:   running("web", func(p *corev1.Pod) { p.DeletionTimestamp = tp(3 * time.Hour) }),
			want: []want{{ref: "pods/default/web", sev: problems.Warning, status: "Terminating",
				msg: "deletion requested 3h ago"}},
		},
		{
			name: "terminating within its grace period is ignored",
			in:   running("web", func(p *corev1.Pod) { p.DeletionTimestamp = tp(-30 * time.Second) }),
		},
		{
			name: "evicted pod is a warning",
			in: running("web", phase(corev1.PodFailed), func(p *corev1.Pod) {
				p.Status.Reason = "Evicted"
				p.Status.Message = "The node was low on resource: memory."
			}),
			want: []want{{ref: "pods/default/web", sev: problems.Warning, status: "Evicted",
				msg: "The node was low on resource: memory."}},
		},
		{
			name: "failed pod is critical with the container exit",
			in: running("web", phase(corev1.PodFailed), func(p *corev1.Pod) {
				p.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					Reason: "Error", ExitCode: 1, FinishedAt: at(time.Minute)}}
			}),
			want: []want{{ref: "pods/default/web", sev: problems.Critical, status: "Failed", msg: "Error (exit 1)"}},
		},
		{
			name: "failed pod of a Job is left to the Job",
			in:   running("migrate-x", phase(corev1.PodFailed), ownedBy("batch/v1", "Job", "migrate")),
		},
		{
			name: "unknown phase",
			in:   running("web", phase(corev1.PodUnknown)),
			want: []want{{ref: "pods/default/web", sev: problems.Critical, status: "Unknown",
				msg: "the node stopped reporting this pod's status"}},
		},
	})
}

// ---- owners ----------------------------------------------------------------------------------

func TestOwners(t *testing.T) {
	crash := []podMod{waiting("CrashLoopBackOff", ""), lastTerm("Error", 1, time.Minute, 4)}
	run(t, []tcase{
		{
			name: "pod → ReplicaSet → Deployment, and the deployment is not reported again",
			in: problems.Input{
				Pods:        []*corev1.Pod{mkPod("web-7d4b9-abcde", append(crash, ownedBy("apps/v1", "ReplicaSet", "web-7d4b9"))...)},
				ReplicaSets: []*appsv1.ReplicaSet{rs("web-7d4b9", "web")},
				Deployments: []*appsv1.Deployment{mkDeploy("web", 1, 0)},
			},
			want: []want{{ref: "pods/default/web-7d4b9-abcde", sev: problems.Critical, status: "CrashLoopBackOff",
				msg: "last exit: Error (exit 1) · 4 restarts", owner: "deployments.apps/default/web"}},
		},
		{
			name: "pod → Job → CronJob",
			in: problems.Input{
				Pods: []*corev1.Pod{mkPod("backup-1-xyz", append(crash, ownedBy("batch/v1", "Job", "backup-1"))...)},
				Jobs: []*batchv1.Job{mkJob("backup-1", "backup", time.Hour, "", 0)},
			},
			want: []want{{ref: "pods/default/backup-1-xyz", sev: problems.Critical, status: "CrashLoopBackOff",
				msg: "last exit: Error (exit 1) · 4 restarts", owner: "cronjobs.batch/default/backup"}},
		},
		{
			name: "pod whose ReplicaSet is not in the snapshot is owned by the ReplicaSet",
			in: problems.Input{
				Pods: []*corev1.Pod{mkPod("web-x-1", append(crash, ownedBy("apps/v1", "ReplicaSet", "web-x"))...)},
			},
			want: []want{{ref: "pods/default/web-x-1", sev: problems.Critical, status: "CrashLoopBackOff",
				msg: "last exit: Error (exit 1) · 4 restarts", owner: "replicasets.apps/default/web-x"}},
		},
		{
			name: "pod of a StatefulSet",
			in: problems.Input{
				Pods:         []*corev1.Pod{mkPod("db-0", append(crash, ownedBy("apps/v1", "StatefulSet", "db"))...)},
				StatefulSets: []*appsv1.StatefulSet{mkSts("db", 1, 0)},
			},
			want: []want{{ref: "pods/default/db-0", sev: problems.Critical, status: "CrashLoopBackOff",
				msg: "last exit: Error (exit 1) · 4 restarts", owner: "statefulsets.apps/default/db"}},
		},
		{
			name: "pod with no controller",
			in:   problems.Input{Pods: []*corev1.Pod{mkPod("bare", crash...)}},
			want: []want{{ref: "pods/default/bare", sev: problems.Critical, status: "CrashLoopBackOff",
				msg: "last exit: Error (exit 1) · 4 restarts"}},
		},
	})
}

// ---- workloads -------------------------------------------------------------------------------

func TestDeployments(t *testing.T) {
	deploys := func(ds ...*appsv1.Deployment) problems.Input { return problems.Input{Deployments: ds} }
	run(t, []tcase{
		{name: "healthy deployment", in: deploys(mkDeploy("web", 3, 3))},
		{
			name: "ProgressDeadlineExceeded",
			in: deploys(mkDeploy("web", 3, 3, deployCond(appsv1.DeploymentProgressing, corev1.ConditionFalse,
				"ProgressDeadlineExceeded", "ReplicaSet \"web-2\" has timed out progressing."),
				func(d *appsv1.Deployment) { d.Status.UpdatedReplicas = 1 })),
			want: []want{{ref: "deployments.apps/default/web", sev: problems.Critical, status: "ProgressDeadlineExceeded",
				msg: "ReplicaSet \"web-2\" has timed out progressing."}},
			check: since(5 * time.Minute),
		},
		{
			name: "ReplicaFailure (quota)",
			in: deploys(mkDeploy("web", 3, 0, deployCond(appsv1.DeploymentReplicaFailure, corev1.ConditionTrue,
				"FailedCreate", "pods \"web-1\" is forbidden: exceeded quota: compute"))),
			want: []want{{ref: "deployments.apps/default/web", sev: problems.Critical, status: "FailedCreate",
				msg: "pods \"web-1\" is forbidden: exceeded quota: compute"}},
		},
		{
			name: "0/N available is critical",
			in:   deploys(mkDeploy("web", 3, 0)),
			want: []want{{ref: "deployments.apps/default/web", sev: problems.Critical, status: "0/3 available"}},
			check: func(t *testing.T, got []problems.Problem) {
				since(10*time.Minute)(t, got)
				if got[0].ResourceVersion != "rv-web" {
					t.Errorf("ResourceVersion = %q", got[0].ResourceVersion)
				}
			},
		},
		{
			name: "partial availability is a warning, with its warning event",
			in: problems.Input{
				Deployments: []*appsv1.Deployment{mkDeploy("web", 3, 1)},
				Events: []*corev1.Event{warn("FailedRollout", "something odd",
					involved("apps/v1", "Deployment", ns, "web"), time.Minute, 1)},
			},
			want: []want{{ref: "deployments.apps/default/web", sev: problems.Warning, status: "1/3 available",
				msg: "FailedRollout: something odd"}},
		},
		{
			name: "missing replicas within grace are ignored",
			in: deploys(mkDeploy("web", 3, 1, func(d *appsv1.Deployment) {
				d.Status.Conditions[0].LastTransitionTime = at(time.Minute)
			})),
		},
		{
			name: "rollout in progress is ignored",
			in:   deploys(mkDeploy("web", 3, 1, func(d *appsv1.Deployment) { d.Status.UpdatedReplicas = 1 })),
		},
		{
			name: "unobserved generation is ignored",
			in:   deploys(mkDeploy("web", 3, 1, func(d *appsv1.Deployment) { d.Generation = 2 })),
		},
		{
			name: "recently created pod: replicas still starting",
			in: problems.Input{
				Deployments: []*appsv1.Deployment{mkDeploy("web", 1, 0)},
				ReplicaSets: []*appsv1.ReplicaSet{rs("web-1", "web")},
				Pods:        []*corev1.Pod{mkPod("web-1-a", pending(time.Minute), ownedBy("apps/v1", "ReplicaSet", "web-1"))},
			},
		},
		{
			name: "zero replicas are ignored",
			in:   deploys(mkDeploy("web", 0, 0)),
		},
		{
			name: "paused deployment is ignored",
			in:   deploys(mkDeploy("web", 3, 0, func(d *appsv1.Deployment) { d.Spec.Paused = true })),
		},
		{
			name: "nil replicas means 1",
			in:   deploys(mkDeploy("web", 1, 0, func(d *appsv1.Deployment) { d.Spec.Replicas = nil })),
			want: []want{{ref: "deployments.apps/default/web", sev: problems.Critical, status: "0/1 available"}},
		},
		{
			name: "a pod that just turned unready does not get its deployment reported",
			in: problems.Input{
				Deployments: []*appsv1.Deployment{mkDeploy("web", 4, 3, func(d *appsv1.Deployment) {
					d.Status.Conditions[0] = appsv1.DeploymentCondition{Type: appsv1.DeploymentAvailable,
						Status: corev1.ConditionTrue, LastTransitionTime: at(24 * time.Hour)}
				})},
				ReplicaSets: []*appsv1.ReplicaSet{rs("web-1", "web")},
				Pods:        []*corev1.Pod{mkPod("web-1-a", notReady(30*time.Second), ownedBy("apps/v1", "ReplicaSet", "web-1"))},
			},
		},
		{
			name: "a lingering evicted pod does not hide a failing deployment",
			in: problems.Input{
				Deployments: []*appsv1.Deployment{mkDeploy("web", 3, 0, deployCond(appsv1.DeploymentReplicaFailure,
					corev1.ConditionTrue, "FailedCreate", "exceeded quota"))},
				ReplicaSets: []*appsv1.ReplicaSet{rs("web-1", "web")},
				Pods: []*corev1.Pod{mkPod("web-1-old", phase(corev1.PodFailed), created(48*time.Hour),
					ownedBy("apps/v1", "ReplicaSet", "web-1"), func(p *corev1.Pod) { p.Status.Reason = "Evicted" })},
			},
			want: []want{
				{ref: "deployments.apps/default/web", sev: problems.Critical, status: "FailedCreate", msg: "exceeded quota"},
				{ref: "pods/default/web-1-old", sev: problems.Warning, status: "Evicted", owner: "deployments.apps/default/web"},
			},
		},
	})
}

func TestStatefulSetsAndDaemonSets(t *testing.T) {
	run(t, []tcase{
		{name: "ready statefulset", in: problems.Input{StatefulSets: []*appsv1.StatefulSet{mkSts("db", 3, 3)}}},
		{
			name: "statefulset with no ready replica",
			in:   problems.Input{StatefulSets: []*appsv1.StatefulSet{mkSts("db", 3, 0)}},
			want: []want{{ref: "statefulsets.apps/default/db", sev: problems.Critical, status: "0/3 ready"}},
		},
		{
			name: "statefulset missing a replica, with its event",
			in: problems.Input{
				StatefulSets: []*appsv1.StatefulSet{mkSts("db", 3, 2)},
				Events: []*corev1.Event{warn("FailedCreate", "create Pod db-2 failed: quota",
					involved("apps/v1", "StatefulSet", ns, "db"), time.Minute, 2)},
			},
			want: []want{{ref: "statefulsets.apps/default/db", sev: problems.Warning, status: "2/3 ready",
				msg: "FailedCreate: create Pod db-2 failed: quota (×2)"}},
		},
		{
			name: "statefulset with an unobserved generation is ignored",
			in: problems.Input{StatefulSets: []*appsv1.StatefulSet{func() *appsv1.StatefulSet {
				s := mkSts("db", 3, 0)
				s.Generation = 2
				return s
			}()}},
		},
		{
			name: "statefulset with a recently created pod is ignored",
			in: problems.Input{
				StatefulSets: []*appsv1.StatefulSet{mkSts("db", 3, 2)},
				Pods:         []*corev1.Pod{mkPod("db-2", pending(time.Minute), ownedBy("apps/v1", "StatefulSet", "db"))},
			},
		},
		{
			name: "statefulset whose pod just turned unready is not reported",
			in: problems.Input{
				StatefulSets: []*appsv1.StatefulSet{mkSts("db", 3, 2)},
				Pods:         []*corev1.Pod{mkPod("db-1", notReady(30*time.Second), ownedBy("apps/v1", "StatefulSet", "db"))},
			},
		},
		{name: "ready daemonset", in: problems.Input{DaemonSets: []*appsv1.DaemonSet{mkDs("agent", 3, 3, 0)}}},
		{
			name: "daemonset missing ready pods",
			in:   problems.Input{DaemonSets: []*appsv1.DaemonSet{mkDs("agent", 3, 1, 0)}},
			want: []want{{ref: "daemonsets.apps/default/agent", sev: problems.Warning, status: "1/3 ready"}},
		},
		{
			name: "daemonset with no ready pod",
			in:   problems.Input{DaemonSets: []*appsv1.DaemonSet{mkDs("agent", 3, 0, 0)}},
			want: []want{{ref: "daemonsets.apps/default/agent", sev: problems.Critical, status: "0/3 ready"}},
		},
		{
			name: "misscheduled daemonset",
			in:   problems.Input{DaemonSets: []*appsv1.DaemonSet{mkDs("agent", 3, 3, 2)}},
			want: []want{{ref: "daemonsets.apps/default/agent", sev: problems.Warning, status: "Misscheduled",
				msg: "2 pod(s) running on nodes they should not"}},
		},
		{
			name: "daemonset scheduled nowhere is ignored",
			in:   problems.Input{DaemonSets: []*appsv1.DaemonSet{mkDs("agent", 0, 0, 0)}},
		},
		{
			name: "daemonset whose pod is reported is not reported",
			in: problems.Input{
				DaemonSets: []*appsv1.DaemonSet{mkDs("agent", 3, 2, 0)},
				Pods: []*corev1.Pod{mkPod("agent-x", waiting("CrashLoopBackOff", ""), lastTerm("Error", 1, time.Minute, 2),
					ownedBy("apps/v1", "DaemonSet", "agent"))},
			},
			want: []want{{ref: "pods/default/agent-x", sev: problems.Critical, status: "CrashLoopBackOff",
				msg: "last exit: Error (exit 1) · 2 restarts", owner: "daemonsets.apps/default/agent"}},
		},
	})
}

func TestJobs(t *testing.T) {
	jobs := func(js ...*batchv1.Job) problems.Input { return problems.Input{Jobs: js} }
	run(t, []tcase{
		{
			name: "failed standalone job is critical",
			in:   jobs(mkJob("migrate", "", time.Hour, batchv1.JobFailed, 5*time.Minute)),
			want: []want{{ref: "jobs.batch/default/migrate", sev: problems.Critical, status: "BackoffLimitExceeded",
				msg: "Job has reached the specified backoff limit"}},
			check: since(5 * time.Minute),
		},
		{
			name: "failed job older than 24h is a warning",
			in:   jobs(mkJob("migrate", "", 48*time.Hour, batchv1.JobFailed, 25*time.Hour)),
			want: []want{{ref: "jobs.batch/default/migrate", sev: problems.Warning, status: "BackoffLimitExceeded",
				msg: "Job has reached the specified backoff limit"}},
		},
		{name: "running job", in: jobs(mkJob("migrate", "", time.Minute, "", 0))},
		{name: "complete job", in: jobs(mkJob("migrate", "", time.Hour, batchv1.JobComplete, time.Minute))},
		{
			name: "CronJob whose latest job succeeded after a failure",
			in: jobs(
				mkJob("backup-1", "backup", 2*time.Hour, batchv1.JobFailed, 110*time.Minute),
				mkJob("backup-2", "backup", time.Hour, batchv1.JobComplete, 50*time.Minute)),
		},
		{
			name: "CronJob whose latest job is running after a failure",
			in: jobs(
				mkJob("backup-1", "backup", 2*time.Hour, batchv1.JobFailed, 110*time.Minute),
				mkJob("backup-2", "backup", time.Minute, "", 0)),
		},
		{
			name: "CronJob whose latest job failed",
			in: jobs(
				mkJob("backup-2", "backup", time.Hour, batchv1.JobFailed, 50*time.Minute),
				mkJob("backup-1", "backup", 2*time.Hour, batchv1.JobComplete, 110*time.Minute)),
			want: []want{{ref: "jobs.batch/default/backup-2", sev: problems.Critical, status: "BackoffLimitExceeded",
				msg: "Job has reached the specified backoff limit", owner: "cronjobs.batch/default/backup"}},
		},
		{
			name: "events about pods of a failed standalone job are not duplicated",
			in: problems.Input{
				Jobs: []*batchv1.Job{mkJob("migrate", "", time.Hour, batchv1.JobFailed, 5*time.Minute)},
				Pods: []*corev1.Pod{mkPod("migrate-abc", phase(corev1.PodFailed), ownedBy("batch/v1", "Job", "migrate"))},
				Events: []*corev1.Event{warn("Evicted", "The node was low on resource: ephemeral-storage.",
					podRef("migrate-abc"), 6*time.Minute, 1)},
			},
			want: []want{{ref: "jobs.batch/default/migrate", sev: problems.Critical, status: "BackoffLimitExceeded",
				msg: "Job has reached the specified backoff limit"}},
		},
		{
			name: "events about pods of a failed CronJob job are not duplicated",
			in: problems.Input{
				Jobs: []*batchv1.Job{mkJob("backup-2", "backup", time.Hour, batchv1.JobFailed, 5*time.Minute)},
				Pods: []*corev1.Pod{mkPod("backup-2-abc", phase(corev1.PodFailed), ownedBy("batch/v1", "Job", "backup-2"))},
				Events: []*corev1.Event{warn("Evicted", "The node was low on resource: ephemeral-storage.",
					podRef("backup-2-abc"), 6*time.Minute, 1)},
			},
			want: []want{{ref: "jobs.batch/default/backup-2", sev: problems.Critical, status: "BackoffLimitExceeded",
				msg: "Job has reached the specified backoff limit", owner: "cronjobs.batch/default/backup"}},
		},
	})
}

func TestNodes(t *testing.T) {
	nodes := func(list ...*corev1.Node) problems.Input { return problems.Input{Nodes: list} }
	run(t, []tcase{
		{name: "healthy node", in: nodes(healthyNode("n1"))},
		{
			name: "NotReady",
			in:   nodes(mkNode("n1", false, nodeCond(corev1.NodeReady, corev1.ConditionFalse, "PLEG is not healthy"))),
			want: []want{{ref: "nodes/n1", sev: problems.Critical, status: "NotReady", msg: "PLEG is not healthy"}},
			check: func(t *testing.T, got []problems.Problem) {
				since(5*time.Minute)(t, got)
				if got[0].Ref.Namespace != "" || got[0].ResourceVersion != "rv-n1" {
					t.Errorf("ref = %+v, rv = %q", got[0].Ref, got[0].ResourceVersion)
				}
			},
		},
		{
			name: "unreachable",
			in: nodes(mkNode("n1", false,
				nodeCond(corev1.NodeReady, corev1.ConditionUnknown, "Kubelet stopped posting node status."))),
			want: []want{{ref: "nodes/n1", sev: problems.Critical, status: "NotReady (unreachable)",
				msg: "Kubelet stopped posting node status."}},
		},
		{
			name: "network unavailable",
			in: nodes(mkNode("n1", false, nodeCond(corev1.NodeReady, corev1.ConditionTrue, ""),
				nodeCond(corev1.NodeNetworkUnavailable, corev1.ConditionTrue, "no route"))),
			want: []want{{ref: "nodes/n1", sev: problems.Critical, status: "NetworkUnavailable", msg: "no route"}},
		},
		{
			name: "memory pressure is a warning",
			in: nodes(mkNode("n1", false, nodeCond(corev1.NodeReady, corev1.ConditionTrue, ""),
				nodeCond(corev1.NodeMemoryPressure, corev1.ConditionTrue, "kubelet has insufficient memory available"))),
			want: []want{{ref: "nodes/n1", sev: problems.Warning, status: "MemoryPressure",
				msg: "kubelet has insufficient memory available"}},
		},
		{
			name: "cordoned",
			in:   nodes(mkNode("n1", true, nodeCond(corev1.NodeReady, corev1.ConditionTrue, ""))),
			want: []want{{ref: "nodes/n1", sev: problems.Warning, status: "SchedulingDisabled",
				msg: "cordoned: no new pods are scheduled here"}},
		},
		{
			name: "the worst problem is kept, once per node",
			in: nodes(mkNode("n1", true,
				nodeCond(corev1.NodeDiskPressure, corev1.ConditionTrue, "disk"),
				nodeCond(corev1.NodeReady, corev1.ConditionFalse, "kubelet down"),
				nodeCond(corev1.NodePIDPressure, corev1.ConditionTrue, "pids"))),
			want: []want{{ref: "nodes/n1", sev: problems.Critical, status: "NotReady", msg: "kubelet down"}},
		},
		{
			name: "several warnings: the first one is kept",
			in: nodes(mkNode("n1", true, nodeCond(corev1.NodeReady, corev1.ConditionTrue, ""),
				nodeCond(corev1.NodeDiskPressure, corev1.ConditionTrue, "disk"))),
			want: []want{{ref: "nodes/n1", sev: problems.Warning, status: "DiskPressure", msg: "disk"}},
		},
	})
}

func TestPVCs(t *testing.T) {
	pvcRef := func(name string) corev1.ObjectReference { return involved("v1", "PersistentVolumeClaim", ns, name) }
	withNode := func(c *corev1.PersistentVolumeClaim) *corev1.PersistentVolumeClaim {
		c.Annotations = map[string]string{"volume.kubernetes.io/selected-node": "n1"}
		return c
	}
	run(t, []tcase{
		{name: "bound claim", in: problems.Input{PVCs: []*corev1.PersistentVolumeClaim{mkPVC("data", corev1.ClaimBound, time.Hour)}}},
		{
			name: "lost claim",
			in: problems.Input{PVCs: []*corev1.PersistentVolumeClaim{func() *corev1.PersistentVolumeClaim {
				c := mkPVC("data", corev1.ClaimLost, time.Hour)
				c.Spec.VolumeName = "pv-1"
				return c
			}()}},
			want: []want{{ref: "persistentvolumeclaims/default/data", sev: problems.Critical, status: "Lost",
				msg: "the bound volume pv-1 no longer exists"}},
		},
		{
			name: "pending without event or consumer (WaitForFirstConsumer)",
			in:   problems.Input{PVCs: []*corev1.PersistentVolumeClaim{mkPVC("data", corev1.ClaimPending, time.Hour)}},
		},
		{
			name:  "pending with a selected node past grace",
			in:    problems.Input{PVCs: []*corev1.PersistentVolumeClaim{withNode(mkPVC("data", corev1.ClaimPending, 10*time.Minute))}},
			want:  []want{{ref: "persistentvolumeclaims/default/data", sev: problems.Warning, status: "Pending"}},
			check: since(10 * time.Minute),
		},
		{
			name: "pending with a selected node within grace",
			in:   problems.Input{PVCs: []*corev1.PersistentVolumeClaim{withNode(mkPVC("data", corev1.ClaimPending, time.Minute))}},
		},
		{
			name: "pending with a ProvisioningFailed event is critical",
			in: problems.Input{
				PVCs: []*corev1.PersistentVolumeClaim{mkPVC("data", corev1.ClaimPending, 10*time.Minute)},
				Events: []*corev1.Event{warn("ProvisioningFailed", "storageclass.storage.k8s.io \"fast\" not found",
					pvcRef("data"), time.Minute, 3)},
			},
			want: []want{{ref: "persistentvolumeclaims/default/data", sev: problems.Critical, status: "Pending · ProvisioningFailed",
				msg: "storageclass.storage.k8s.io \"fast\" not found (×3)"}},
		},
		{
			name: "pending with a ProvisioningFailed event within grace is ignored",
			in: problems.Input{
				PVCs: []*corev1.PersistentVolumeClaim{mkPVC("data", corev1.ClaimPending, time.Minute)},
				Events: []*corev1.Event{warn("ProvisioningFailed", "storageclass.storage.k8s.io \"fast\" not found",
					pvcRef("data"), 30*time.Second, 1)},
			},
		},
	})
}

// ---- events ----------------------------------------------------------------------------------

func TestEvents(t *testing.T) {
	healthy := func() []*corev1.Pod { return []*corev1.Pod{mkPod("web")} }
	unhealthy := func(last time.Duration) *corev1.Event {
		return warn("Unhealthy", "Liveness probe failed: Get \"http://10.0.0.1:8080/healthz\": timeout",
			podRef("web"), last, 3)
	}
	run(t, []tcase{
		{
			name: "recent warning on a healthy pod",
			in: problems.Input{
				Pods:        []*corev1.Pod{mkPod("web-1-a", ownedBy("apps/v1", "ReplicaSet", "web-1"))},
				ReplicaSets: []*appsv1.ReplicaSet{rs("web-1", "web")},
				Deployments: []*appsv1.Deployment{mkDeploy("web", 1, 1)},
				Events: []*corev1.Event{warn("Unhealthy", "Liveness probe failed: timeout",
					podRef("web-1-a"), 2*time.Minute, 3)},
			},
			want: []want{{ref: "pods/default/web-1-a", sev: problems.Warning, status: "Unhealthy",
				msg: "Liveness probe failed: timeout (×3)", owner: "deployments.apps/default/web"}},
			check: func(t *testing.T, got []problems.Problem) {
				since(20*time.Minute)(t, got)
				if got[0].Ref.UID != uid("web-1-a") || got[0].ResourceVersion != "rv-web-1-a" {
					t.Errorf("UID/RV = %q/%q", got[0].Ref.UID, got[0].ResourceVersion)
				}
			},
		},
		{
			name: "a single occurrence has no count",
			in: problems.Input{Pods: healthy(), Events: []*corev1.Event{
				warn("Unhealthy", "Liveness probe failed", podRef("web"), time.Minute, 1)}},
			want: []want{{ref: "pods/default/web", sev: problems.Warning, status: "Unhealthy", msg: "Liveness probe failed"}},
		},
		{
			name: "normal events are ignored",
			in: problems.Input{Pods: healthy(), Events: []*corev1.Event{
				mkEvent(corev1.EventTypeNormal, "Pulled", "image pulled", podRef("web"), time.Minute, 1)}},
		},
		{
			name: "events older than the window are ignored",
			in:   problems.Input{Pods: healthy(), Events: []*corev1.Event{unhealthy(20 * time.Minute)}},
		},
		{
			name: "events about a pod that is gone are ignored",
			in:   problems.Input{Events: []*corev1.Event{unhealthy(time.Minute)}},
		},
		{
			name: "events about an unlisted kind are kept (RBAC denies listing it)",
			in: problems.Input{
				Unlisted: map[string]bool{"pods": true},
				Events:   []*corev1.Event{unhealthy(time.Minute)},
			},
			want: []want{{ref: "pods/default/web", sev: problems.Warning, status: "Unhealthy",
				msg: "Liveness probe failed: Get \"http://10.0.0.1:8080/healthz\": timeout (×3)"}},
		},
		{
			name: "event on a kind not in the snapshot",
			in: problems.Input{Events: []*corev1.Event{warn("FailedToUpdateEndpointSlices",
				"error updating endpoint slices: timed out",
				involved("v1", "Service", ns, "web"), time.Minute, 40)}},
			want: []want{{ref: "services/default/web", sev: problems.Warning,
				status: "FailedToUpdateEndpointSlices", msg: "error updating endpoint slices: timed out (×40)"}},
			check: func(t *testing.T, got []problems.Problem) {
				if got[0].ResourceVersion != "" || got[0].Owner != nil {
					t.Errorf("RV = %q, owner = %v; want none", got[0].ResourceVersion, got[0].Owner)
				}
			},
		},
		{
			name: "event about a pod whose deployment is reported is not duplicated",
			in: problems.Input{
				Pods:        []*corev1.Pod{mkPod("web-2-a", ownedBy("apps/v1", "ReplicaSet", "web-2"))},
				ReplicaSets: []*appsv1.ReplicaSet{rs("web-2", "web")},
				Deployments: []*appsv1.Deployment{mkDeploy("web", 3, 3, deployCond(appsv1.DeploymentProgressing,
					corev1.ConditionFalse, "ProgressDeadlineExceeded", "timed out"))},
				Events: []*corev1.Event{warn("Unhealthy", "Liveness probe failed", podRef("web-2-a"), time.Minute, 2)},
			},
			want: []want{{ref: "deployments.apps/default/web", sev: problems.Critical, status: "ProgressDeadlineExceeded",
				msg: "timed out"}},
		},
		{
			name: "event about a reported pod does not replace its problem",
			in: problems.Input{
				Pods:   []*corev1.Pod{mkPod("web", waiting("CrashLoopBackOff", ""), lastTerm("Error", 1, time.Minute, 2))},
				Events: []*corev1.Event{warn("BackOff", "Back-off restarting failed container", podRef("web"), time.Minute, 9)},
			},
			want: []want{{ref: "pods/default/web", sev: problems.Critical, status: "CrashLoopBackOff", msg: "last exit: Error (exit 1) · 2 restarts"}},
		},
		{
			name: "the latest warning about an object wins",
			in: problems.Input{Pods: healthy(), Events: []*corev1.Event{
				warn("Unhealthy", "probe", podRef("web"), 5*time.Minute, 1),
				warn("FailedMount", "mount", podRef("web"), time.Minute, 1),
				warn("BackOff", "older", podRef("web"), 10*time.Minute, 1),
			}},
			want: []want{{ref: "pods/default/web", sev: problems.Warning, status: "FailedMount", msg: "mount"}},
		},
		{
			name: "event series: last observation and series count",
			in: problems.Input{Pods: healthy(), Events: []*corev1.Event{func() *corev1.Event {
				e := warn("Unhealthy", "probe", podRef("web"), time.Hour, 1)
				e.Series = &corev1.EventSeries{Count: 7, LastObservedTime: metav1.NewMicroTime(now.Add(-time.Minute))}
				return e
			}()}},
			want: []want{{ref: "pods/default/web", sev: problems.Warning, status: "Unhealthy", msg: "probe (×7)"}},
		},
		{
			name: "events.k8s.io style event with only eventTime",
			in: problems.Input{Pods: healthy(), Events: []*corev1.Event{{
				InvolvedObject: podRef("web"), Type: corev1.EventTypeWarning, Reason: "Unhealthy", Message: "probe",
				EventTime: metav1.NewMicroTime(now.Add(-2 * time.Minute)),
			}}},
			want:  []want{{ref: "pods/default/web", sev: problems.Warning, status: "Unhealthy", msg: "probe"}},
			check: since(2 * time.Minute),
		},
		{
			name: "event with no time at all is ignored",
			in: problems.Input{Pods: healthy(), Events: []*corev1.Event{{
				InvolvedObject: podRef("web"), Type: corev1.EventTypeWarning, Reason: "Unhealthy",
			}}},
		},
		{
			name: "event on a healthy node",
			in: problems.Input{
				Nodes:  []*corev1.Node{healthyNode("n1")},
				Events: []*corev1.Event{warn("FreeDiskSpaceFailed", "failed to garbage collect", involved("v1", "Node", "", "n1"), time.Minute, 1)},
			},
			want: []want{{ref: "nodes/n1", sev: problems.Warning, status: "FreeDiskSpaceFailed", msg: "failed to garbage collect"}},
		},
		{
			name: "event on a custom resource",
			in: problems.Input{Events: []*corev1.Event{warn("Failed", "issuer not ready",
				involved("cert-manager.io/v1", "Certificate", ns, "tls"), time.Minute, 1)}},
			want: []want{{ref: "certificates.cert-manager.io/default/tls", sev: problems.Warning, status: "Failed", msg: "issuer not ready"}},
		},
	})
}

// ---- custom resources ------------------------------------------------------------------------

func TestCustom(t *testing.T) {
	argo := func(status map[string]any) problems.Input {
		return problems.Input{Custom: []problems.Custom{{Kind: argoKind, Items: []*unstructured.Unstructured{mkCustom("shop", argoNS, status)}}}}
	}
	healthSync := func(health, sync string) map[string]any {
		return map[string]any{
			"health": map[string]any{"status": health, "message": "Deployment \"web\" exceeded its progress deadline"},
			"sync":   map[string]any{"status": sync},
		}
	}
	cert := func(cs ...map[string]any) problems.Input {
		return problems.Input{Custom: []problems.Custom{{Kind: certKind,
			Items: []*unstructured.Unstructured{mkCustom("tls", ns, map[string]any{"conditions": conds(cs...)})}}}}
	}
	helm := func(cs ...map[string]any) problems.Input {
		return problems.Input{Custom: []problems.Custom{{Kind: helmKind,
			Items: []*unstructured.Unstructured{mkCustom("podinfo", ns, map[string]any{"conditions": conds(cs...)})}}}}
	}
	const app = "applications.argoproj.io/argocd/shop"

	run(t, []tcase{
		{name: "Argo Healthy and Synced", in: argo(healthSync("Healthy", "Synced"))},
		{name: "Argo Progressing", in: argo(healthSync("Progressing", "Synced"))},
		{
			name: "Argo Degraded is critical",
			in:   argo(healthSync("Degraded", "OutOfSync")),
			want: []want{{ref: app, sev: problems.Critical, status: "Degraded",
				msg: "Deployment \"web\" exceeded its progress deadline"}},
			check: func(t *testing.T, got []problems.Problem) {
				if got[0].Ref.UID != uid("shop") || got[0].ResourceVersion != "rv-shop" {
					t.Errorf("UID/RV = %q/%q", got[0].Ref.UID, got[0].ResourceVersion)
				}
			},
		},
		{
			name: "Argo OutOfSync is a warning",
			in:   argo(healthSync("Healthy", "OutOfSync")),
			want: []want{{ref: app, sev: problems.Warning, status: "OutOfSync", msg: "the live state differs from git"}},
		},
		{
			name: "Argo Missing",
			in:   argo(map[string]any{"health": map[string]any{"status": "Missing"}}),
			want: []want{{ref: app, sev: problems.Warning, status: "Missing", msg: "resources are not created yet"}},
		},
		{
			name: "Argo health Unknown",
			in:   argo(map[string]any{"health": map[string]any{"status": "Unknown", "message": "?"}}),
			want: []want{{ref: app, sev: problems.Warning, status: "Health unknown", msg: "?"}},
		},
		{
			name: "Argo failed sync operation",
			in: argo(map[string]any{
				"health": map[string]any{"status": "Healthy"},
				"sync":   map[string]any{"status": "OutOfSync"},
				"operationState": map[string]any{"phase": "Failed", "message": "one or more objects\nfailed to apply",
					"finishedAt": rfc3339At(7 * time.Minute)},
			}),
			want:  []want{{ref: app, sev: problems.Critical, status: "SyncFailed", msg: "one or more objects failed to apply"}},
			check: since(7 * time.Minute),
		},
		{
			name: "Argo succeeded sync operation",
			in: argo(map[string]any{
				"health":         map[string]any{"status": "Healthy"},
				"sync":           map[string]any{"status": "Synced"},
				"operationState": map[string]any{"phase": "Succeeded"},
			}),
		},
		{
			name: "Argo comparison error condition",
			in: argo(map[string]any{
				"health":     map[string]any{"status": "Healthy"},
				"sync":       map[string]any{"status": "Unknown"},
				"conditions": conds(map[string]any{"type": "ComparisonError", "message": "repository not found"}),
			}),
			want: []want{{ref: app, sev: problems.Critical, status: "ComparisonError", msg: "ComparisonError: repository not found"}},
		},
		{
			name: "Certificate Ready=False past grace is critical",
			in:   cert(cond("Ready", "False", "DoesNotExist", "Issuing certificate as Secret does not exist", 10*time.Minute)),
			want: []want{{ref: "certificates.cert-manager.io/default/tls", sev: problems.Critical,
				status: "NotReady · DoesNotExist", msg: "Issuing certificate as Secret does not exist"}},
			check: since(10 * time.Minute),
		},
		{
			name: "Certificate Ready=False without reason",
			in:   cert(cond("Ready", "False", "", "", 10*time.Minute)),
			want: []want{{ref: "certificates.cert-manager.io/default/tls", sev: problems.Critical, status: "NotReady"}},
		},
		{
			name: "Certificate Ready=False within grace is ignored",
			in:   cert(cond("Ready", "False", "Issuing", "Issuing certificate", time.Minute)),
		},
		{
			name: "Certificate Ready=Unknown past grace is a warning",
			in:   cert(cond("Ready", "Unknown", "", "pending", 10*time.Minute)),
			want: []want{{ref: "certificates.cert-manager.io/default/tls", sev: problems.Warning, status: "Ready unknown", msg: "pending"}},
		},
		{name: "Certificate Ready=True", in: cert(cond("Ready", "True", "Ready", "", time.Hour))},
		{
			name: "Flux Stalled=True is critical at once, over a recent Ready=False",
			in: helm(cond("Ready", "False", "InstallFailed", "install retries exhausted", 30*time.Second),
				cond("Stalled", "True", "InstallFailed", "install retries exhausted", 30*time.Second)),
			want: []want{{ref: "helmreleases.helm.toolkit.fluxcd.io/default/podinfo", sev: problems.Critical,
				status: "InstallFailed", msg: "install retries exhausted"}},
		},
		{
			name: "Flux Stalled without reason",
			in:   helm(cond("Stalled", "True", "", "", time.Minute)),
			want: []want{{ref: "helmreleases.helm.toolkit.fluxcd.io/default/podinfo", sev: problems.Critical, status: "Stalled"}},
		},
		{name: "Flux Stalled=False", in: helm(cond("Ready", "True", "", "", time.Hour), cond("Stalled", "False", "", "", time.Hour))},
		{name: "no status at all", in: cert()},
	})
}

// ---- order, summary, options -----------------------------------------------------------------

func TestCompare(t *testing.T) {
	p := func(sev problems.Severity, kind resource.Kind, namespace, name string) problems.Problem {
		return problems.Problem{Severity: sev, Ref: resource.Ref{Kind: kind.ID(), Namespace: namespace, Name: name}}
	}
	want := []problems.Problem{
		p(problems.Critical, resource.Nodes, "", "n1"),
		p(problems.Critical, resource.Pods, "a", "x"),
		p(problems.Critical, resource.Deployments, "b", "web"),
		p(problems.Warning, resource.Nodes, "", "n2"),
		p(problems.Warning, resource.DaemonSets, "a", "agent"),
		p(problems.Warning, resource.Deployments, "a", "api"),
		p(problems.Warning, resource.StatefulSets, "a", "db"),
		p(problems.Warning, resource.Jobs, "a", "migrate"),
		p(problems.Warning, resource.Pods, "a", "a"),
		p(problems.Warning, resource.Pods, "a", "b"),
		p(problems.Warning, resource.PersistentVolumeClaims, "a", "data"),
		p(problems.Warning, argoKind, "a", "shop"),
		p(problems.Warning, certKind, "a", "tls"),
		p(problems.Warning, resource.Pods, "b", "a"),
	}
	got := slices.Clone(want)
	slices.Reverse(got)
	slices.SortFunc(got, problems.Compare)
	for i := range want {
		if got[i].Ref != want[i].Ref || got[i].Severity != want[i].Severity {
			t.Errorf("[%d] = %v %s, want %v %s", i, got[i].Severity, got[i].Ref, want[i].Severity, want[i].Ref)
		}
	}
	if problems.Compare(want[0], want[0]) != 0 {
		t.Error("Compare(x, x) != 0")
	}
}

func TestDetectOrder(t *testing.T) {
	in := problems.Input{
		Now:   now,
		Nodes: []*corev1.Node{mkNode("n1", false, nodeCond(corev1.NodeReady, corev1.ConditionFalse, "down"))},
		Pods: []*corev1.Pod{
			mkPod("crash", waiting("CrashLoopBackOff", ""), lastTerm("Error", 1, time.Minute, 2)),
			mkPod("restarted", lastTerm("Error", 1, 5*time.Minute, 1)),
		},
		Deployments: []*appsv1.Deployment{mkDeploy("api", 2, 0)},
		PVCs:        []*corev1.PersistentVolumeClaim{mkPVC("data", corev1.ClaimLost, time.Hour)},
	}
	got := problems.Detect(in, problems.Options{})
	want := []string{
		"nodes/n1", "deployments.apps/default/api", "pods/default/crash",
		"persistentvolumeclaims/default/data", "pods/default/restarted",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d problems, want %d:\n%s", len(got), len(want), dump(got))
	}
	for i := range want {
		if got[i].Ref.String() != want[i] {
			t.Errorf("[%d] = %s, want %s\n%s", i, got[i].Ref, want[i], dump(got))
		}
	}
	if s := problems.Summarize(got); s != (problems.Summary{Critical: 4, Warning: 1}) || s.Total() != 5 {
		t.Errorf("Summarize = %+v (total %d)", s, s.Total())
	}
}

func TestSummarize(t *testing.T) {
	if s := problems.Summarize(nil); s != (problems.Summary{}) || s.Total() != 0 {
		t.Errorf("Summarize(nil) = %+v", s)
	}
	ps := []problems.Problem{{Severity: problems.Warning}, {Severity: problems.Critical}, {Severity: problems.Critical}}
	if s := problems.Summarize(ps); s != (problems.Summary{Critical: 2, Warning: 1}) || s.Total() != 3 {
		t.Errorf("Summarize = %+v (total %d)", s, s.Total())
	}
}

func TestSeverityString(t *testing.T) {
	if problems.Critical.String() != "critical" || problems.Warning.String() != "warning" {
		t.Errorf("String() = %q, %q", problems.Critical.String(), problems.Warning.String())
	}
	if problems.Critical <= problems.Warning {
		t.Error("Critical must order above Warning")
	}
}

func TestOptions(t *testing.T) {
	pendingFor := func(age time.Duration) problems.Input {
		return problems.Input{Now: now, Pods: []*corev1.Pod{mkPod("web", pending(age))}}
	}
	restartedAgo := func(d time.Duration) problems.Input {
		return problems.Input{Now: now, Pods: []*corev1.Pod{mkPod("web", lastTerm("Error", 1, d, 1))}}
	}
	eventAgo := func(d time.Duration) problems.Input {
		return problems.Input{Now: now, Pods: []*corev1.Pod{mkPod("web")},
			Events: []*corev1.Event{warn("Unhealthy", "probe", podRef("web"), d, 1)}}
	}
	defaults := problems.Options{Grace: problems.DefaultGrace, RestartWindow: problems.DefaultRestartWindow,
		EventWindow: problems.DefaultEventWindow}
	negative := problems.Options{Grace: -1, RestartWindow: -1, EventWindow: -1}

	cases := []struct {
		name string
		in   problems.Input
		opts problems.Options
		n    int
	}{
		{"default grace: just before", pendingFor(problems.DefaultGrace - time.Second), problems.Options{}, 0},
		{"default grace: at the limit", pendingFor(problems.DefaultGrace), problems.Options{}, 1},
		{"explicit defaults: just before", pendingFor(problems.DefaultGrace - time.Second), defaults, 0},
		{"explicit defaults: at the limit", pendingFor(problems.DefaultGrace), defaults, 1},
		{"negative values use defaults", pendingFor(problems.DefaultGrace - time.Second), negative, 0},
		{"custom grace", pendingFor(2 * time.Minute), problems.Options{Grace: time.Minute}, 1},
		{"default restart window: inside", restartedAgo(59 * time.Minute), problems.Options{}, 1},
		{"default restart window: outside", restartedAgo(61 * time.Minute), problems.Options{}, 0},
		{"custom restart window", restartedAgo(10 * time.Minute), problems.Options{RestartWindow: 5 * time.Minute}, 0},
		{"default event window: inside", eventAgo(14 * time.Minute), problems.Options{}, 1},
		{"default event window: outside", eventAgo(16 * time.Minute), problems.Options{}, 0},
		{"custom event window", eventAgo(16 * time.Minute), problems.Options{EventWindow: 30 * time.Minute}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := problems.Detect(tc.in, tc.opts); len(got) != tc.n {
				t.Errorf("got %d problems, want %d:\n%s", len(got), tc.n, dump(got))
			}
		})
	}

	t.Run("zero Now uses the wall clock", func(t *testing.T) {
		p := mkPod("web", pending(0))
		p.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
		got := problems.Detect(problems.Input{Pods: []*corev1.Pod{p}}, problems.Options{})
		if len(got) != 1 || got[0].Status != "Pending" {
			t.Errorf("got:\n%s", dump(got))
		}
	})
	t.Run("empty input", func(t *testing.T) {
		if got := problems.Detect(problems.Input{}, problems.Options{}); len(got) != 0 {
			t.Errorf("got:\n%s", dump(got))
		}
	})
}

// ---- text ------------------------------------------------------------------------------------

func TestMessagesOnOneLine(t *testing.T) {
	unknownWith := func(msg string) string {
		p := mkPod("web", phase(corev1.PodUnknown), func(p *corev1.Pod) { p.Status.Message = msg })
		got := problems.Detect(problems.Input{Now: now, Pods: []*corev1.Pod{p}}, problems.Options{})
		if len(got) != 1 {
			t.Fatalf("got:\n%s", dump(got))
		}
		return got[0].Message
	}
	if got := unknownWith("line one\n\n   line   two\tend\n"); got != "line one line two end" {
		t.Errorf("collapsed = %q", got)
	}
	exact := strings.Repeat("é", 300)
	if got := unknownWith(exact); got != exact {
		t.Errorf("a 300-rune message must be kept, got %d runes", len([]rune(got)))
	}
	got := []rune(unknownWith(strings.Repeat("é", 400)))
	if len(got) != 300 || got[299] != '…' || string(got[:299]) != strings.Repeat("é", 299) {
		t.Errorf("truncated = %d runes, ends with %q", len(got), string(got[len(got)-1]))
	}
}

// ---- HPAs and PDBs ---------------------------------------------------------------------------

func mkHPA(name string, cur, desired, maxRep int32, conds ...autoscalingv2.HorizontalPodAutoscalerCondition) *autoscalingv2.HorizontalPodAutoscaler {
	return &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: meta(name, time.Hour),
		Spec:       autoscalingv2.HorizontalPodAutoscalerSpec{MaxReplicas: maxRep},
		Status: autoscalingv2.HorizontalPodAutoscalerStatus{
			CurrentReplicas: cur,
			DesiredReplicas: desired,
			Conditions:      conds,
		},
	}
}

func mkPDB(name string, expected, healthy, desired, allowed int32, conds ...metav1.Condition) *policyv1.PodDisruptionBudget {
	return &policyv1.PodDisruptionBudget{
		ObjectMeta: meta(name, time.Hour),
		Status: policyv1.PodDisruptionBudgetStatus{
			ExpectedPods:       expected,
			CurrentHealthy:     healthy,
			DesiredHealthy:     desired,
			DisruptionsAllowed: allowed,
			Conditions:         conds,
		},
	}
}

func TestHPAsAndPDBs(t *testing.T) {
	t.Run("HPA healthy", func(t *testing.T) {
		h := mkHPA("api", 3, 3, 10,
			autoscalingv2.HorizontalPodAutoscalerCondition{Type: autoscalingv2.ScalingActive, Status: corev1.ConditionTrue},
			autoscalingv2.HorizontalPodAutoscalerCondition{Type: autoscalingv2.ScalingLimited, Status: corev1.ConditionFalse},
		)
		if got := problems.Detect(problems.Input{Now: now, HPAs: []*autoscalingv2.HorizontalPodAutoscaler{h}}, problems.Options{}); len(got) != 0 {
			t.Errorf("want none, got:\n%s", dump(got))
		}
	})
	t.Run("HPA ScalingDisabled is not flagged", func(t *testing.T) {
		h := mkHPA("api", 0, 0, 10,
			autoscalingv2.HorizontalPodAutoscalerCondition{
				Type: autoscalingv2.ScalingActive, Status: corev1.ConditionFalse,
				Reason: "ScalingDisabled", Message: "scaling is disabled since the replica count of the target is zero",
				LastTransitionTime: at(time.Hour),
			},
		)
		if got := problems.Detect(problems.Input{Now: now, HPAs: []*autoscalingv2.HorizontalPodAutoscaler{h}}, problems.Options{}); len(got) != 0 {
			t.Errorf("want none, got:\n%s", dump(got))
		}
	})
	t.Run("HPA ScalingActive=False respects grace and holds events", func(t *testing.T) {
		ev := warn("FailedGetResourceMetric", "missing cpu request", involved("autoscaling/v2", "HorizontalPodAutoscaler", ns, "api"), time.Minute, 5)
		fresh := mkHPA("api", 2, 2, 10, autoscalingv2.HorizontalPodAutoscalerCondition{
			Type: autoscalingv2.ScalingActive, Status: corev1.ConditionFalse,
			Reason: "FailedGetResourceMetric", Message: "missing cpu request", LastTransitionTime: at(time.Minute),
		})
		if got := problems.Detect(problems.Input{Now: now, HPAs: []*autoscalingv2.HorizontalPodAutoscaler{fresh}, Events: []*corev1.Event{ev}}, problems.Options{}); len(got) != 0 {
			t.Errorf("within grace want none, got:\n%s", dump(got))
		}
		old := mkHPA("api", 2, 2, 10, autoscalingv2.HorizontalPodAutoscalerCondition{
			Type: autoscalingv2.ScalingActive, Status: corev1.ConditionFalse,
			Reason: "FailedGetResourceMetric", Message: "missing cpu request", LastTransitionTime: at(10 * time.Minute),
		})
		got := problems.Detect(problems.Input{Now: now, HPAs: []*autoscalingv2.HorizontalPodAutoscaler{old}, Events: []*corev1.Event{ev}}, problems.Options{})
		if len(got) != 1 || got[0].Severity != problems.Warning || got[0].Status != "FailedGetResourceMetric" {
			t.Errorf("past grace got:\n%s", dump(got))
		}
	})
	t.Run("HPA ScalingLimited=True respects grace", func(t *testing.T) {
		fresh := mkHPA("api", 10, 12, 10, autoscalingv2.HorizontalPodAutoscalerCondition{
			Type: autoscalingv2.ScalingLimited, Status: corev1.ConditionTrue,
			Reason: "TooManyReplicas", Message: "desired exceeds max", LastTransitionTime: at(time.Minute),
		})
		if got := problems.Detect(problems.Input{Now: now, HPAs: []*autoscalingv2.HorizontalPodAutoscaler{fresh}}, problems.Options{}); len(got) != 0 {
			t.Errorf("within grace want none, got:\n%s", dump(got))
		}
		old := mkHPA("api", 10, 12, 10, autoscalingv2.HorizontalPodAutoscalerCondition{
			Type: autoscalingv2.ScalingLimited, Status: corev1.ConditionTrue,
			Reason: "TooManyReplicas", Message: "desired exceeds max", LastTransitionTime: at(10 * time.Minute),
		})
		got := problems.Detect(problems.Input{Now: now, HPAs: []*autoscalingv2.HorizontalPodAutoscaler{old}}, problems.Options{})
		if len(got) != 1 || got[0].Severity != problems.Warning || got[0].Status != "TooManyReplicas" {
			t.Errorf("past grace got:\n%s", dump(got))
		}
	})
	t.Run("HPA maxed at maxReplicas respects grace", func(t *testing.T) {
		fresh := mkHPA("api", 10, 10, 10)
		fresh.Status.LastScaleTime = tp(time.Minute)
		if got := problems.Detect(problems.Input{Now: now, HPAs: []*autoscalingv2.HorizontalPodAutoscaler{fresh}}, problems.Options{}); len(got) != 0 {
			t.Errorf("within grace want none, got:\n%s", dump(got))
		}
		old := mkHPA("api", 10, 10, 10)
		old.Status.LastScaleTime = tp(10 * time.Minute)
		got := problems.Detect(problems.Input{Now: now, HPAs: []*autoscalingv2.HorizontalPodAutoscaler{old}}, problems.Options{})
		if len(got) != 1 || got[0].Severity != problems.Warning || got[0].Status != "AtMaxReplicas" {
			t.Errorf("past grace got:\n%s", dump(got))
		}
	})
	t.Run("PDB skipped when expected=0 or stale generation", func(t *testing.T) {
		empty := mkPDB("empty", 0, 0, 0, 0)
		stale := mkPDB("stale", 3, 3, 3, 0)
		stale.Generation = 2
		stale.Status.ObservedGeneration = 1
		if got := problems.Detect(problems.Input{Now: now, PDBs: []*policyv1.PodDisruptionBudget{empty, stale}}, problems.Options{}); len(got) != 0 {
			t.Errorf("want none, got:\n%s", dump(got))
		}
	})
	t.Run("PDB SyncFailed reported as warning", func(t *testing.T) {
		p := mkPDB("api", 3, 3, 2, 0, metav1.Condition{
			Type: policyv1.DisruptionAllowedCondition, Status: metav1.ConditionFalse,
			Reason: policyv1.SyncFailedReason, Message: "selector error", LastTransitionTime: at(time.Minute),
		})
		got := problems.Detect(problems.Input{Now: now, PDBs: []*policyv1.PodDisruptionBudget{p}}, problems.Options{})
		if len(got) != 1 || got[0].Severity != problems.Warning || got[0].Status != "SyncFailed" {
			t.Errorf("got:\n%s", dump(got))
		}
	})
	t.Run("PDB structural 0 allowed reported immediately", func(t *testing.T) {
		p := mkPDB("api", 3, 3, 3, 0, metav1.Condition{
			Type: policyv1.DisruptionAllowedCondition, Status: metav1.ConditionFalse,
			Reason: policyv1.InsufficientPodsReason, LastTransitionTime: at(10 * time.Second),
		})
		got := problems.Detect(problems.Input{Now: now, PDBs: []*policyv1.PodDisruptionBudget{p}}, problems.Options{})
		if len(got) != 1 || got[0].Severity != problems.Warning || got[0].Status != "NoDisruptionsAllowed" {
			t.Errorf("got:\n%s", dump(got))
		}
	})
	t.Run("PDB transient 0 allowed respects grace", func(t *testing.T) {
		ev := warn("NoPods", "waiting for pods", involved("policy/v1", "PodDisruptionBudget", ns, "api"), time.Minute, 1)
		fresh := mkPDB("api", 3, 2, 3, 0, metav1.Condition{
			Type: policyv1.DisruptionAllowedCondition, Status: metav1.ConditionFalse,
			Reason: policyv1.InsufficientPodsReason, LastTransitionTime: at(time.Minute),
		})
		if got := problems.Detect(problems.Input{Now: now, PDBs: []*policyv1.PodDisruptionBudget{fresh}, Events: []*corev1.Event{ev}}, problems.Options{}); len(got) != 0 {
			t.Errorf("within grace want none, got:\n%s", dump(got))
		}
		old := mkPDB("api", 3, 2, 3, 0, metav1.Condition{
			Type: policyv1.DisruptionAllowedCondition, Status: metav1.ConditionFalse,
			Reason: policyv1.InsufficientPodsReason, LastTransitionTime: at(10 * time.Minute),
		})
		got := problems.Detect(problems.Input{Now: now, PDBs: []*policyv1.PodDisruptionBudget{old}}, problems.Options{})
		if len(got) != 1 || got[0].Severity != problems.Warning || got[0].Status != "NoDisruptionsAllowed" {
			t.Errorf("past grace got:\n%s", dump(got))
		}
	})
}
