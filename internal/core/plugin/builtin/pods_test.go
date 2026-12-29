package builtin

import (
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/cluster/clustertest"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/plugin"
	"github.com/theo-mrn/vigie/internal/core/plugin/plugintest"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	goleak.VerifyTestMain(m)
}

func pod(name string, restarts int32, finished time.Time) *corev1.Pod {
	p := &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID("uid-" + name), ResourceVersion: "1"},
		Status:     corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "app", RestartCount: restarts}}},
	}
	if !finished.IsZero() {
		p.Status.ContainerStatuses[0].LastTerminationState.Terminated = &corev1.ContainerStateTerminated{
			FinishedAt: metav1.NewTime(finished), Reason: "OOMKilled",
		}
	}
	return p
}

// TestPodsPluginDogfood runs the built-in plugin through the manager and
// the real protocol (in-process pipes): its column and its rule carry the
// plugin source.
func TestPodsPluginDogfood(t *testing.T) {
	recent := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	pods := []runtime.Object{pod("stable", 0, time.Time{}), pod("flappy", 9, recent)}
	cl := clustertest.NewCluster(pods, nil)
	sess, err := cluster.NewSession(t.Context(), cluster.Endpoint{Context: "alpha"}, cl.Clients(), cluster.SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	b := plugintest.NewBackend()
	b.AddSession(sess)
	builtins, err := Plugins()
	if err != nil {
		t.Fatal(err)
	}
	m := plugin.New(plugin.Options{Builtins: builtins, Actions: action.NewRegistry(), VigieVersion: "0.6.0"})
	if err := m.Attach(b); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	infos := m.Plugins()
	if len(infos) != 1 || infos[0].Name != PodsName || !infos[0].Builtin || infos[0].State != plugin.StateStopped {
		t.Fatalf("plugins = %+v", infos)
	}
	cols := m.Columns("pods")
	if len(cols) != 1 || cols[0].ID != LastRestartColumn || cols[0].Column().Source != contrib.Plugin(PodsName) {
		t.Fatalf("columns = %+v", cols)
	}

	cells := func() []render.Cell {
		batch := m.ColumnCells("alpha", resource.Pods, cols)
		out := make([]render.Cell, len(pods))
		for i, o := range pods {
			p := o.(*corev1.Pod)
			var ref plugin.CellRef
			batch.Lock()
			batch.Cells(p.UID, p.ResourceVersion, p, &ref)
			batch.Unlock()
			out[i] = ref.Cells[0]
		}
		batch.Flush()
		return out
	}
	if c := cells(); !c[0].Pending || !c[1].Pending {
		t.Fatalf("first lookup = %+v, want pending", c)
	}
	var got []render.Cell
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if got = cells(); !got[0].Pending && !got[1].Pending {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got[0].Text != "-" || !got[0].Attr.Has(render.AttrMuted) {
		t.Fatalf("never restarted = %+v", got[0])
	}
	if !got[1].Time.Equal(recent) || got[1].Health != render.HealthWarn || !strings.Contains(got[1].Template, "OOMKilled") {
		t.Fatalf("recent restart = %+v", got[1])
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, notified, _ := b.Counts(); notified["alpha/pods"] > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("list subscribers not notified")
		}
	}

	rules, _ := m.SecurityFor("alpha")
	if len(rules) != 1 || rules[0].ID() != RestartsRule || rules[0].Source() != contrib.Plugin(PodsName) {
		t.Fatalf("rules = %+v", rules)
	}
	flappy := pods[1]
	if fs := rules[0].Check(resource.Pods, flappy); len(fs) != 0 {
		t.Fatalf("first check = %+v, want none until computed", fs)
	}
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if fs := rules[0].Check(resource.Pods, flappy); len(fs) == 1 {
			if fs[0].Source != "plugin:"+PodsName || !strings.Contains(fs[0].Title, "restarted 9 times") || fs[0].Target.Name != "flappy" {
				t.Fatalf("finding = %+v", fs[0])
			}
			if fs := rules[0].Check(resource.Pods, pods[0]); len(fs) != 0 {
				t.Fatalf("stable pod findings = %+v", fs)
			}
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				if _, _, findings := b.Counts(); findings["alpha"] > 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("FindingsChanged not called")
				}
			}
			if infos := m.Plugins(); infos[0].State != plugin.StateRunning {
				t.Fatalf("state = %v", infos[0].State)
			}
			// Disable for the session: contributions removed, process stopped.
			if err := m.Disable(PodsName); err != nil {
				t.Fatal(err)
			}
			if len(m.Columns("pods")) != 0 || m.Plugins()[0].State != plugin.StateDisabled {
				t.Fatal("disable did not remove the contributions")
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("rule never produced a finding")
}
