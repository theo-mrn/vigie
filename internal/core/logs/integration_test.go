//go:build integration

package logs

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// Integration tests against kind-vigie-dev (testdata/e2e/seed.yaml), with
// the real pods/log API and a lister that reads pods directly.

type apiPods struct{ kube kubernetes.Interface }

func (a apiPods) Pods(ns string) ([]*corev1.Pod, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	list, err := a.kube.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, false, err
	}
	out := make([]*corev1.Pod, len(list.Items))
	for i := range list.Items {
		out[i] = &list.Items[i]
	}
	return out, true, nil
}

func (apiPods) Watch(string) (<-chan struct{}, func()) { return nil, func() {} }

func kindClient(t *testing.T) kubernetes.Interface {
	t.Helper()
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{CurrentContext: "kind-vigie-dev"}).ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return kube
}

func appTarget(app string) Target {
	return Target{Namespace: "payments", Name: "deploy/" + app, Match: func(p *corev1.Pod) bool { return p.Labels["app"] == app }}
}

func waitIntegration(t *testing.T, s *Streamer, what string, cond func([]Line, []Source) bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		lines, _, _ := s.Since(0)
		if cond(lines, s.Sources()) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	lines, _, _ := s.Since(0)
	t.Fatalf("timed out waiting for %s; sources=%+v lines=%q", what, s.Sources(), texts(lines))
}

func TestIntegrationClientsetRisky(t *testing.T) {
	kube := kindClient(t)
	s, err := Start(context.Background(), Options{Targets: []Target{appTarget("risky")}, Pods: apiPods{kube}, Opener: ClientsetOpener(kube), TailLines: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	waitIntegration(t, s, "3 dated lines", func(lines []Line, _ []Source) bool {
		n := 0
		for _, l := range lines {
			if !l.System && !l.Time.IsZero() {
				n++
			}
		}
		return n >= 3 // 2 tail lines + at least one live line
	})
}

func TestIntegrationClientsetCrasherPrevious(t *testing.T) {
	kube := kindClient(t)
	s, err := Start(context.Background(), Options{Targets: []Target{appTarget("crasher")}, Pods: apiPods{kube}, Opener: ClientsetOpener(kube), Previous: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	waitIntegration(t, s, "boom then ended", func(lines []Line, srcs []Source) bool {
		boom := false
		for _, l := range lines {
			boom = boom || l.Text == "boom"
		}
		return boom && len(srcs) == 1 && srcs[0].State == SourceEnded
	})
}

func TestIntegrationClientsetUnknownContainer(t *testing.T) {
	kube := kindClient(t)
	pods, _, err := apiPods{kube}.Pods("payments")
	if err != nil || len(pods) == 0 {
		t.Fatalf("pods: %v", err)
	}
	var db string
	for _, p := range pods {
		if p.Labels["app"] == "db" {
			db = p.Name
		}
	}
	// Only meaningful while db-0 never restarted (a Docker or node restart
	// gives every container a previous instance).
	if pod, err := kube.CoreV1().Pods("payments").Get(t.Context(), db, metav1.GetOptions{}); err == nil {
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.RestartCount > 0 {
				t.Skipf("%s restarted %d time(s): it has a previous instance", db, cs.RestartCount)
			}
		}
	}
	s, err := Start(context.Background(), Options{
		Targets: []Target{{Namespace: "payments", Pod: db, Name: "pod/" + db}},
		Pods:    apiPods{kube}, Opener: ClientsetOpener(kube), Previous: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	waitIntegration(t, s, "previous not found error", func(_ []Line, srcs []Source) bool {
		return len(srcs) == 1 && srcs[0].State == SourceError && srcs[0].Err != ""
	})
	t.Logf("error: %s", s.Sources()[0].Err)
}
