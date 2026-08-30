//go:build integration

package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/theo-mrn/vigie/internal/core/logs"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Log streaming against kind-vigie-dev (testdata/e2e/seed.yaml).

func waitStream(t *testing.T, s logs.Stream, timeout time.Duration, what string, cond func([]logs.Line, []logs.Source) bool) []logs.Line {
	t.Helper()
	deadline := time.After(timeout)
	for {
		lines, _, _ := s.Since(0)
		if cond(lines, s.Sources()) {
			return lines
		}
		select {
		case _, ok := <-s.Notify():
			if !ok {
				t.Fatalf("stream closed while waiting for %s", what)
			}
		case <-time.After(200 * time.Millisecond):
		case <-deadline:
			t.Fatalf("timed out waiting for %s; sources=%+v lines=%q", what, s.Sources(), lineTexts(lines))
		}
	}
}

func newIntegrationEngine(t *testing.T) Engine {
	t.Helper()
	eng, err := New(Options{Context: kindContext})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(eng.Close)
	waitSnap(t, eng, Query{Kind: resource.Pods, Namespace: "payments"}, func(s Snapshot) bool { return s.Synced && len(s.Rows) >= 5 })
	return eng
}

func TestIntegrationLogsRisky(t *testing.T) {
	eng := newIntegrationEngine(t)
	begin := time.Now()
	s, err := eng.Logs(context.Background(), logs.Request{
		Targets: []resource.Ref{{Kind: resource.Deployments.ID(), Namespace: "payments", Name: "risky"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// risky prints the date every 3s: past lines (tail) then live ones.
	var first uint64
	waitStream(t, s, 30*time.Second, "risky lines", func(lines []logs.Line, _ []logs.Source) bool {
		for _, l := range lines {
			if !l.System && l.Container == "risky" && !l.Time.IsZero() && l.Text != "" {
				first = l.Seq
				return true
			}
		}
		return false
	})
	waitStream(t, s, 15*time.Second, "a live line", func(lines []logs.Line, _ []logs.Source) bool {
		for _, l := range lines {
			if l.Seq > first && !l.System && l.Time.After(begin) {
				return true
			}
		}
		return false
	})
	if srcs := s.Sources(); len(srcs) != 1 || srcs[0].State != logs.SourceStreaming {
		t.Fatalf("sources = %+v", srcs)
	}
}

func TestIntegrationLogsCrasherPrevious(t *testing.T) {
	eng := newIntegrationEngine(t)
	s, err := eng.Logs(context.Background(), logs.Request{
		Targets:  []resource.Ref{{Kind: resource.Deployments.ID(), Namespace: "payments", Name: "crasher"}},
		Previous: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	waitStream(t, s, 30*time.Second, "boom", func(lines []logs.Line, _ []logs.Source) bool {
		var starting bool
		for _, l := range lines {
			starting = starting || l.Text == "starting"
			if l.Text == "boom" && starting {
				return true
			}
		}
		return false
	})
	waitStream(t, s, 10*time.Second, "previous log ended", func(_ []logs.Line, srcs []logs.Source) bool {
		return len(srcs) == 1 && srcs[0].State == logs.SourceEnded
	})
}

func TestIntegrationLogsDeploymentFollowsNewPod(t *testing.T) {
	eng := newIntegrationEngine(t)
	s, err := eng.Logs(context.Background(), logs.Request{
		Targets: []resource.Ref{{Kind: resource.Deployments.ID(), Namespace: "payments", Name: "api"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	streaming := func(srcs []logs.Source) map[string]bool {
		out := map[string]bool{}
		for _, src := range srcs {
			if src.State == logs.SourceStreaming {
				out[src.Pod] = true
			}
		}
		return out
	}
	waitStream(t, s, 30*time.Second, "3 api sources", func(_ []logs.Line, srcs []logs.Source) bool {
		return len(streaming(srcs)) == 3
	})
	before := streaming(s.Sources())

	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{CurrentContext: kindContext}).ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var victim string
	for p := range before {
		victim = p
		break
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := kube.CoreV1().Pods("payments").Delete(ctx, victim, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Logf("deleted %s", victim)

	// The ReplicaSet recreates a pod: it is followed; the victim ends.
	waitStream(t, s, 90*time.Second, "new api pod followed", func(lines []logs.Line, srcs []logs.Source) bool {
		now := streaming(srcs)
		newPod := false
		for p := range now {
			if !before[p] && strings.HasPrefix(p, "api-") {
				newPod = true
			}
		}
		ended := false
		for _, src := range srcs {
			if src.Pod == victim && src.State == logs.SourceEnded {
				ended = true
			}
		}
		return newPod && ended && !now[victim]
	})
	waitStream(t, s, 10*time.Second, "deletion system line", func(lines []logs.Line, _ []logs.Source) bool {
		for _, l := range lines {
			if l.System && strings.Contains(l.Text, victim) && strings.Contains(l.Text, "deleted") {
				return true
			}
		}
		return false
	})
}

func TestIntegrationLogsStatefulSetPod(t *testing.T) {
	eng := newIntegrationEngine(t)
	s, err := eng.Logs(context.Background(), logs.Request{
		Targets:   []resource.Ref{{Kind: resource.Pods.ID(), Namespace: "payments", Name: "db-0"}},
		TailLines: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	lines := waitStream(t, s, 30*time.Second, "db tick", func(lines []logs.Line, _ []logs.Source) bool {
		for _, l := range lines {
			if l.Text == "db tick" {
				return true
			}
		}
		return false
	})
	if n := len(lines); n > 4 {
		t.Fatalf("tail 3 returned %d lines", n)
	}
}
