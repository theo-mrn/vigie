package render

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// Pod builders keep the table below readable.

func running() corev1.ContainerState {
	return corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: mt("2026-12-06T10:00:00Z")}}
}

func waiting(reason string) corev1.ContainerState {
	return corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}
}

func terminated(reason string, exitCode, signal int32) corev1.ContainerState {
	return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: reason, ExitCode: exitCode, Signal: signal}}
}

func cs(name string, ready bool, restarts int32, state corev1.ContainerState) corev1.ContainerStatus {
	return corev1.ContainerStatus{Name: name, Ready: ready, RestartCount: restarts, State: state}
}

func withLastTermination(s corev1.ContainerStatus, finishedAt string) corev1.ContainerStatus {
	s.LastTerminationState = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
		ExitCode: 1, Reason: "Error", FinishedAt: mt(finishedAt),
	}}
	return s
}

func started(s corev1.ContainerStatus) corev1.ContainerStatus {
	t := true
	s.Started = &t
	return s
}

func containers(names ...string) []corev1.Container {
	out := make([]corev1.Container, len(names))
	for i, n := range names {
		out[i] = corev1.Container{Name: n, Image: n + ":1"}
	}
	return out
}

func sidecar(name string) corev1.Container {
	always := corev1.ContainerRestartPolicyAlways
	return corev1.Container{Name: name, Image: name + ":1", RestartPolicy: &always}
}

func podCond(t corev1.PodConditionType, s corev1.ConditionStatus, reason string) corev1.PodCondition {
	return corev1.PodCondition{Type: t, Status: s, Reason: reason}
}

type podCase struct {
	name     string
	pod      corev1.Pod
	ready    string
	status   string
	restarts string
	health   Health
}

func newPod(phase corev1.PodPhase, spec corev1.PodSpec, status corev1.PodStatus) corev1.Pod {
	status.Phase = phase
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", CreationTimestamp: mt("2026-12-06T11:00:00Z")},
		Spec:       spec,
		Status:     status,
	}
}

func deleted(p corev1.Pod) corev1.Pod {
	t := mt("2026-12-06T11:59:00Z")
	p.DeletionTimestamp = &t
	return p
}

// podCases mirrors the cases of kubectl's TestPrintPod*, plus the health of
// each status.
func podCases() []podCase {
	two := corev1.PodSpec{Containers: containers("a", "b")}
	one := corev1.PodSpec{Containers: containers("a")}
	init2 := corev1.PodSpec{InitContainers: containers("i1", "i2"), Containers: containers("a")}
	init3 := corev1.PodSpec{InitContainers: containers("i1", "i2", "i3"), Containers: containers("a")}
	init1 := corev1.PodSpec{InitContainers: containers("i1"), Containers: containers("a")}
	side := corev1.PodSpec{InitContainers: []corev1.Container{sidecar("proxy")}, Containers: containers("a")}
	sideAndInit := corev1.PodSpec{InitContainers: []corev1.Container{containers("i1")[0], sidecar("proxy")}, Containers: containers("a")}
	readyTrue := podCond(corev1.PodReady, corev1.ConditionTrue, "")
	initialized := podCond(corev1.PodInitialized, corev1.ConditionTrue, "")

	return []podCase{
		{
			name: "custom phase, 1/2 ready, restarts summed",
			pod: newPod("podPhase", two, corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
				cs("a", true, 3, running()), cs("b", false, 3, corev1.ContainerState{}),
			}}),
			ready: "1/2", status: "podPhase", restarts: "6", health: HealthWarn,
		},
		{
			name: "container waiting reason",
			pod: newPod(corev1.PodRunning, two, corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
				cs("a", true, 3, running()), cs("b", false, 3, waiting("ContainerWaitingReason")),
			}}),
			ready: "1/2", status: "ContainerWaitingReason", restarts: "6", health: HealthWarn,
		},
		{
			name: "container terminated reason",
			pod: newPod(corev1.PodRunning, two, corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
				cs("a", true, 3, running()), cs("b", false, 3, terminated("ContainerTerminatedReason", 2, 0)),
			}}),
			ready: "1/2", status: "ContainerTerminatedReason", restarts: "6", health: HealthWarn,
		},
		{
			name: "terminated without reason: signal",
			pod: newPod(corev1.PodRunning, one, corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
				cs("a", false, 0, terminated("", 137, 9)),
			}}),
			ready: "0/1", status: "Signal:9", restarts: "0", health: HealthBad,
		},
		{
			name: "terminated without reason: exit code",
			pod: newPod(corev1.PodRunning, one, corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
				cs("a", false, 0, terminated("", 3, 0)),
			}}),
			ready: "0/1", status: "ExitCode:3", restarts: "0", health: HealthBad,
		},
		{
			name: "running and ready",
			pod: newPod(corev1.PodRunning, two, corev1.PodStatus{
				Conditions: []corev1.PodCondition{readyTrue},
				ContainerStatuses: []corev1.ContainerStatus{
					cs("a", true, 0, running()), cs("b", true, 0, running()),
				},
			}),
			ready: "2/2", status: "Running", restarts: "0", health: HealthOK,
		},
		{
			name: "running but not all containers ready",
			pod: newPod(corev1.PodRunning, two, corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
				cs("a", true, 0, running()), cs("b", false, 0, running()),
			}}),
			ready: "1/2", status: "Running", restarts: "0", health: HealthWarn,
		},
		{
			name: "node lost while deleting gives Unknown",
			pod: deleted(newPod(corev1.PodRunning, one, corev1.PodStatus{
				Reason:            "NodeLost",
				ContainerStatuses: []corev1.ContainerStatus{cs("a", true, 0, running())},
			})),
			ready: "1/1", status: "Unknown", restarts: "0", health: HealthBad,
		},
		{
			name: "deletion timestamp gives Terminating",
			pod: deleted(newPod(corev1.PodRunning, one, corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{cs("a", true, 0, running())},
			})),
			ready: "1/1", status: "Terminating", restarts: "0", health: HealthWarn,
		},
		{
			name: "deleting a succeeded pod keeps its terminal status",
			pod: deleted(newPod(corev1.PodSucceeded, one, corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{cs("a", false, 0, terminated("Completed", 0, 0))},
			})),
			ready: "0/1", status: "Completed", restarts: "0", health: HealthDone,
		},
		{
			name: "deleting a failed pod keeps its terminal status",
			pod: deleted(newPod(corev1.PodFailed, one, corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{cs("a", false, 0, terminated("Error", 1, 0))},
			})),
			ready: "0/1", status: "Error", restarts: "0", health: HealthBad,
		},
		{
			name: "succeeded with Completed container",
			pod: newPod(corev1.PodSucceeded, one, corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
				cs("a", false, 0, terminated("Completed", 0, 0)),
			}}),
			ready: "0/1", status: "Completed", restarts: "0", health: HealthDone,
		},
		{
			name:  "succeeded without container statuses",
			pod:   newPod(corev1.PodSucceeded, one, corev1.PodStatus{}),
			ready: "0/1", status: "Succeeded", restarts: "0", health: HealthDone,
		},
		{
			name:  "pending without status",
			pod:   newPod(corev1.PodPending, one, corev1.PodStatus{}),
			ready: "0/1", status: "Pending", restarts: "0", health: HealthWarn,
		},
		{
			name: "ContainerCreating",
			pod: newPod(corev1.PodPending, one, corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
				cs("a", false, 0, waiting("ContainerCreating")),
			}}),
			ready: "0/1", status: "ContainerCreating", restarts: "0", health: HealthWarn,
		},
		{
			name: "CrashLoopBackOff with last restart age",
			pod: newPod(corev1.PodRunning, one, corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
				withLastTermination(cs("a", false, 5, waiting("CrashLoopBackOff")), "2026-12-06T11:57:00Z"),
			}}),
			ready: "0/1", status: "CrashLoopBackOff", restarts: "5 (3m ago)", health: HealthBad,
		},
		{
			name: "ImagePullBackOff",
			pod: newPod(corev1.PodPending, one, corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
				cs("a", false, 0, waiting("ImagePullBackOff")),
			}}),
			ready: "0/1", status: "ImagePullBackOff", restarts: "0", health: HealthBad,
		},
		{
			name: "ErrImagePull",
			pod: newPod(corev1.PodPending, one, corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
				cs("a", false, 0, waiting("ErrImagePull")),
			}}),
			ready: "0/1", status: "ErrImagePull", restarts: "0", health: HealthBad,
		},
		{
			name: "CreateContainerConfigError",
			pod: newPod(corev1.PodPending, one, corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
				cs("a", false, 0, waiting("CreateContainerConfigError")),
			}}),
			ready: "0/1", status: "CreateContainerConfigError", restarts: "0", health: HealthBad,
		},
		{
			name: "OOMKilled",
			pod: newPod(corev1.PodRunning, one, corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
				cs("a", false, 2, terminated("OOMKilled", 137, 0)),
			}}),
			ready: "0/1", status: "OOMKilled", restarts: "2", health: HealthBad,
		},
		{
			name:  "evicted pod",
			pod:   newPod(corev1.PodFailed, one, corev1.PodStatus{Reason: "Evicted"}),
			ready: "0/1", status: "Evicted", restarts: "0", health: HealthBad,
		},
		{
			name:  "failed pod without reason",
			pod:   newPod(corev1.PodFailed, one, corev1.PodStatus{}),
			ready: "0/1", status: "Failed", restarts: "0", health: HealthBad,
		},
		{
			name: "Completed container but another still running and pod ready",
			pod: newPod(corev1.PodRunning, two, corev1.PodStatus{
				Conditions: []corev1.PodCondition{readyTrue},
				ContainerStatuses: []corev1.ContainerStatus{
					cs("a", false, 0, terminated("Completed", 0, 0)), cs("b", true, 0, running()),
				},
			}),
			ready: "1/2", status: "Running", restarts: "0", health: HealthWarn,
		},
		{
			name: "Completed container but another still running and pod not ready",
			pod: newPod(corev1.PodRunning, two, corev1.PodStatus{
				Conditions: []corev1.PodCondition{podCond(corev1.PodReady, corev1.ConditionFalse, "")},
				ContainerStatuses: []corev1.ContainerStatus{
					cs("a", false, 0, terminated("Completed", 0, 0)), cs("b", true, 0, running()),
				},
			}),
			ready: "1/2", status: "NotReady", restarts: "0", health: HealthBad,
		},
		{
			name: "scheduling gated",
			pod: newPod(corev1.PodPending, one, corev1.PodStatus{Conditions: []corev1.PodCondition{
				podCond(corev1.PodScheduled, corev1.ConditionFalse, corev1.PodReasonSchedulingGated),
			}}),
			ready: "0/1", status: "SchedulingGated", restarts: "0", health: HealthWarn,
		},
		{
			name: "init container running: Init:0/2",
			pod: newPod(corev1.PodPending, init2, corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{
				cs("i1", false, 0, running()), cs("i2", false, 0, waiting("PodInitializing")),
			}}),
			ready: "0/1", status: "Init:0/2", restarts: "0", health: HealthWarn,
		},
		{
			name: "second init container running: Init:1/3",
			pod: newPod(corev1.PodPending, init3, corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{
				cs("i1", false, 0, terminated("Completed", 0, 0)), cs("i2", false, 0, running()), cs("i3", false, 0, corev1.ContainerState{}),
			}}),
			ready: "0/1", status: "Init:1/3", restarts: "0", health: HealthWarn,
		},
		{
			name: "init container waiting on PodInitializing counts as progress",
			pod: newPod(corev1.PodPending, init1, corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{
				cs("i1", false, 0, waiting("PodInitializing")),
			}}),
			ready: "0/1", status: "Init:0/1", restarts: "0", health: HealthWarn,
		},
		{
			name: "init container image pull failure",
			pod: newPod(corev1.PodPending, init2, corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{
				cs("i1", false, 0, waiting("ImagePullBackOff")),
			}}),
			ready: "0/1", status: "Init:ImagePullBackOff", restarts: "0", health: HealthBad,
		},
		{
			name: "init container crash looping, restarts counted",
			pod: newPod(corev1.PodPending, init1, corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{
				withLastTermination(cs("i1", false, 4, waiting("CrashLoopBackOff")), "2026-12-06T11:58:00Z"),
			}}),
			ready: "0/1", status: "Init:CrashLoopBackOff", restarts: "4 (2m ago)", health: HealthBad,
		},
		{
			name: "init container failed with reason",
			pod: newPod(corev1.PodPending, init1, corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{
				cs("i1", false, 0, terminated("Error", 1, 0)),
			}}),
			ready: "0/1", status: "Init:Error", restarts: "0", health: HealthBad,
		},
		{
			name: "init container failed with exit code",
			pod: newPod(corev1.PodPending, init1, corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{
				cs("i1", false, 0, terminated("", 2, 0)),
			}}),
			ready: "0/1", status: "Init:ExitCode:2", restarts: "0", health: HealthBad,
		},
		{
			name: "init container killed by signal",
			pod: newPod(corev1.PodPending, init1, corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{
				cs("i1", false, 0, terminated("", 137, 9)),
			}}),
			ready: "0/1", status: "Init:Signal:9", restarts: "0", health: HealthBad,
		},
		{
			name: "init done, main container creating",
			pod: newPod(corev1.PodPending, init1, corev1.PodStatus{
				InitContainerStatuses: []corev1.ContainerStatus{cs("i1", false, 0, terminated("Completed", 0, 0))},
				ContainerStatuses:     []corev1.ContainerStatus{cs("a", false, 0, waiting("ContainerCreating"))},
			}),
			ready: "0/1", status: "ContainerCreating", restarts: "0", health: HealthWarn,
		},
		{
			// kubectl keeps the init failure reason: the main loop only
			// overrides it for waiting/terminated containers.
			name: "failing init container after initialization keeps Init reason",
			pod: newPod(corev1.PodRunning, init1, corev1.PodStatus{
				Conditions:            []corev1.PodCondition{initialized, readyTrue},
				InitContainerStatuses: []corev1.ContainerStatus{cs("i1", false, 1, terminated("Error", 1, 0))},
				ContainerStatuses:     []corev1.ContainerStatus{cs("a", true, 0, running())},
			}),
			ready: "1/1", status: "Init:Error", restarts: "0", health: HealthBad,
		},
		{
			name: "sidecar started and ready counts as a container",
			pod: newPod(corev1.PodRunning, side, corev1.PodStatus{
				Conditions:            []corev1.PodCondition{initialized, readyTrue},
				InitContainerStatuses: []corev1.ContainerStatus{started(cs("proxy", true, 0, running()))},
				ContainerStatuses:     []corev1.ContainerStatus{cs("a", true, 0, running())},
			}),
			ready: "2/2", status: "Running", restarts: "0", health: HealthOK,
		},
		{
			name: "sidecar started but not ready",
			pod: newPod(corev1.PodRunning, side, corev1.PodStatus{
				Conditions:            []corev1.PodCondition{initialized},
				InitContainerStatuses: []corev1.ContainerStatus{started(cs("proxy", false, 0, running()))},
				ContainerStatuses:     []corev1.ContainerStatus{cs("a", true, 0, running())},
			}),
			ready: "1/2", status: "Running", restarts: "0", health: HealthWarn,
		},
		{
			name: "sidecar not started yet blocks initialization",
			pod: newPod(corev1.PodPending, sideAndInit, corev1.PodStatus{
				InitContainerStatuses: []corev1.ContainerStatus{
					cs("i1", false, 0, terminated("Completed", 0, 0)), cs("proxy", false, 0, running()),
				},
			}),
			ready: "0/2", status: "Init:1/2", restarts: "0", health: HealthWarn,
		},
		{
			name: "sidecar restarts are added to container restarts, latest restart wins",
			pod: newPod(corev1.PodRunning, side, corev1.PodStatus{
				Conditions: []corev1.PodCondition{initialized, readyTrue},
				InitContainerStatuses: []corev1.ContainerStatus{
					withLastTermination(started(cs("proxy", true, 2, running())), "2026-12-06T11:50:00Z"),
				},
				ContainerStatuses: []corev1.ContainerStatus{
					withLastTermination(cs("a", true, 3, running()), "2026-12-06T11:40:00Z"),
				},
			}),
			ready: "2/2", status: "Running", restarts: "5 (10m ago)", health: HealthOK,
		},
		{
			name: "restarts of regular init containers are dropped once initialized",
			pod: newPod(corev1.PodRunning, init1, corev1.PodStatus{
				Conditions:            []corev1.PodCondition{initialized, readyTrue},
				InitContainerStatuses: []corev1.ContainerStatus{cs("i1", false, 7, terminated("Completed", 0, 0))},
				ContainerStatuses:     []corev1.ContainerStatus{cs("a", true, 1, running())},
			}),
			ready: "1/1", status: "Running", restarts: "1", health: HealthOK,
		},
		{
			name: "restarts without a last termination time have no age",
			pod: newPod(corev1.PodRunning, one, corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
				cs("a", true, 2, running()),
			}}),
			ready: "1/1", status: "Running", restarts: "2", health: HealthOK,
		},
	}
}

func TestPodRow(t *testing.T) {
	r := podRenderer{}
	cols := r.Columns()
	for _, tc := range podCases() {
		t.Run(tc.name, func(t *testing.T) {
			row := r.Row(&tc.pod, testNow)
			if len(row.Cells) != len(cols) {
				t.Fatalf("got %d cells for %d columns", len(row.Cells), len(cols))
			}
			c := cellsByID(cols, row)
			if got := c["ready"].Text; got != tc.ready {
				t.Errorf("READY = %q, want %q", got, tc.ready)
			}
			if got := c["status"].Text; got != tc.status {
				t.Errorf("STATUS = %q, want %q", got, tc.status)
			}
			if got := c["restarts"].Text; got != tc.restarts {
				t.Errorf("RESTARTS = %q, want %q", got, tc.restarts)
			}
			if row.Health != tc.health {
				t.Errorf("health = %v, want %v", row.Health, tc.health)
			}
			if c["status"].Health != tc.health {
				t.Errorf("status cell health = %v, want %v", c["status"].Health, tc.health)
			}
			if got := c["age"].Text; got != "60m" {
				t.Errorf("AGE = %q, want 60m", got)
			}
		})
	}
}

func TestPodRowWideColumns(t *testing.T) {
	r := podRenderer{}
	cols := r.Columns()
	pod := newPod(corev1.PodRunning, corev1.PodSpec{
		Containers:     containers("a"),
		NodeName:       "worker-1",
		ReadinessGates: []corev1.PodReadinessGate{{ConditionType: "lb/ready"}, {ConditionType: "mesh/ready"}},
	}, corev1.PodStatus{
		PodIPs:            []corev1.PodIP{{IP: "10.0.0.1"}, {IP: "fd00::1"}},
		NominatedNodeName: "worker-2",
		Conditions: []corev1.PodCondition{
			{Type: "lb/ready", Status: corev1.ConditionTrue},
			{Type: "mesh/ready", Status: corev1.ConditionFalse},
		},
	})
	c := cellsByID(cols, r.Row(&pod, testNow))
	want := map[string]string{"ip": "10.0.0.1", "node": "worker-1", "nominated-node": "worker-2", "readiness-gates": "1/2"}
	for id, w := range want {
		if c[id].Text != w {
			t.Errorf("%s = %q, want %q", id, c[id].Text, w)
		}
	}
	if !c["ip"].Attr.Has(AttrCode) {
		t.Errorf("IP should be a code cell")
	}

	empty := newPod(corev1.PodPending, corev1.PodSpec{Containers: containers("a")}, corev1.PodStatus{})
	c = cellsByID(cols, r.Row(&empty, testNow))
	for _, id := range []string{"ip", "node", "nominated-node", "readiness-gates"} {
		if c[id].Text != none || !c[id].Attr.Has(AttrMuted) {
			t.Errorf("%s = %+v, want muted <none>", id, c[id])
		}
	}
	for _, col := range cols {
		wide := col.ID == "ip" || col.ID == "node" || col.ID == "nominated-node" || col.ID == "readiness-gates"
		if col.Wide != wide {
			t.Errorf("column %s Wide = %v, want %v", col.ID, col.Wide, wide)
		}
	}
}

func TestPodRowIdentity(t *testing.T) {
	fx := loadFixtures(t, "pods.yaml")
	f := findFixture(t, fx, "pods", "api-7f9c-x2")
	r := podRenderer{}
	row := r.Row(f.Obj, testNow)
	if row.UID != "11111111-0000-0000-0000-000000000001" || row.Namespace != "payments" || row.Name != "api-7f9c-x2" ||
		row.ResourceVersion != "4242" || !row.Created.Equal(mt("2026-12-03T12:00:00Z").Time) || row.Labels["app"] != "api" {
		t.Fatalf("bad identity: %+v", row)
	}
	c := cellsByID(r.Columns(), row)
	if c["ready"].Text != "2/2" || c["status"].Text != "Running" || c["restarts"].Text != "5 (3m ago)" || c["age"].Text != "3d" {
		t.Fatalf("unexpected cells: %+v", row.Cells)
	}
	if row.Health != HealthOK {
		t.Fatalf("health = %v", row.Health)
	}
	crash := r.Row(findFixture(t, fx, "pods", "worker-crash").Obj, testNow)
	if crash.Health != HealthBad || crash.Cells[2].Text != "CrashLoopBackOff" || crash.Cells[3].Text != "17 (5m ago)" {
		t.Fatalf("crash row: %+v", crash.Cells)
	}
	pending := r.Row(findFixture(t, fx, "pods", "pending").Obj, testNow)
	if pending.Health != HealthWarn || pending.Cells[2].Text != "Pending" || pending.Cells[4].Text != "60s" {
		t.Fatalf("pending row: %+v", pending.Cells)
	}
}

func TestPodRowUnstructured(t *testing.T) {
	var pod corev1.Pod
	for _, c := range podCases() {
		if c.status == "CrashLoopBackOff" {
			pod = c.pod
		}
	}
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&pod)
	if err != nil {
		t.Fatal(err)
	}
	u := &unstructured.Unstructured{Object: m}
	row := podRenderer{}.Row(u, testNow)
	if row.Cells[2].Text != "CrashLoopBackOff" || row.Cells[3].Text != "5 (3m ago)" || row.Health != HealthBad {
		t.Fatalf("unstructured pod row: %+v", row)
	}
}

func TestPodHealthReasons(t *testing.T) {
	cases := map[string]Health{
		"Init:3/5":                   HealthWarn,
		"Init:ErrImagePull":          HealthBad,
		"Init:ContainerCreating":     HealthWarn,
		"Init:OOMKilled":             HealthBad,
		"RunContainerError":          HealthBad,
		"ContainerStatusUnknown":     HealthBad,
		"OutOfpods":                  HealthBad,
		"PodInitializing":            HealthWarn,
		"SomethingNew":               HealthWarn,
		"Init:SomethingNew":          HealthBad,
		"Init:":                      HealthBad,
		"Init:1/":                    HealthBad,
		"CreateContainerConfigError": HealthBad,
	}
	for reason, want := range cases {
		st := podStatus{Reason: reason, Total: 1}
		if got := podHealth(&st, corev1.PodPending); got != want {
			t.Errorf("podHealth(%q) = %v, want %v", reason, got, want)
		}
	}
}
