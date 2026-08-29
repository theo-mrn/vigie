package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/theo-mrn/vigie/internal/core/logs"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// followReader yields its content then blocks like a followed log until
// ctx is done.
type followReader struct {
	ctx context.Context
	r   io.Reader
}

func (f *followReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if errors.Is(err, io.EOF) {
		<-f.ctx.Done()
		return n, f.ctx.Err()
	}
	return n, err
}

func (f *followReader) Close() error { return nil }

// logRecorder is a scripted LogOpener: every container prints one line.
type logRecorder struct {
	mu    sync.Mutex
	calls []string
}

func (l *logRecorder) opener(kubernetes.Interface) logs.LogOpener {
	return logs.LogOpenerFunc(func(ctx context.Context, ns, pod string, o *corev1.PodLogOptions) (io.ReadCloser, error) {
		l.mu.Lock()
		l.calls = append(l.calls, ns+"/"+pod+"/"+o.Container)
		l.mu.Unlock()
		line := fmt.Sprintf("2026-01-02T00:00:01Z hello from %s/%s\n", pod, o.Container)
		return &followReader{ctx: ctx, r: strings.NewReader(line)}, nil
	})
}

func newLogEnv(t *testing.T) (*testEnv, *logRecorder) {
	t.Helper()
	rec := &logRecorder{}
	env := newEnv(t, func(o *Options) { o.LogOpener = rec.opener; o.LogBufferLines = 123 }, nil)
	waitList(t, env.e, Query{Kind: resource.Pods, Namespace: "payments"}, synced)
	return env, rec
}

func waitLogs(t *testing.T, s logs.Stream, what string, cond func([]logs.Line, []logs.Source) bool) []logs.Line {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var lines []logs.Line
	for time.Now().Before(deadline) {
		lines, _, _ = s.Since(0)
		if cond(lines, s.Sources()) {
			return lines
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s; lines=%v sources=%+v", what, lineTexts(lines), s.Sources())
	return nil
}

func lineTexts(lines []logs.Line) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = l.Text
	}
	return out
}

func hasLine(text string) func([]logs.Line, []logs.Source) bool {
	return func(lines []logs.Line, _ []logs.Source) bool {
		for _, l := range lines {
			if strings.Contains(l.Text, text) {
				return true
			}
		}
		return false
	}
}

func sourceCount(n int, state logs.SourceState) func([]logs.Line, []logs.Source) bool {
	return func(_ []logs.Line, srcs []logs.Source) bool {
		c := 0
		for _, s := range srcs {
			if s.State == state {
				c++
			}
		}
		return c == n
	}
}

func TestLogsPodAndContainer(t *testing.T) {
	env, _ := newLogEnv(t)
	s, err := env.e.Logs(context.Background(), logs.Request{Targets: []resource.Ref{{Kind: resource.Pods.ID(), Namespace: "payments", Name: "api-1"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	waitLogs(t, s, "pod line", hasLine("hello from api-1/app"))
	if st, ok := s.(*logs.Streamer); !ok || st.BufferLines() != 123 {
		t.Fatalf("buffer lines from engine options: %T", s)
	}

	pod := resource.Ref{Kind: resource.Pods.ID(), Namespace: "payments", Name: "api-2", UID: "uid-api-2"}
	c, err := env.e.Logs(context.Background(), logs.Request{Targets: []resource.Ref{resource.ContainerRef(pod, "app")}, BufferLines: 7})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	waitLogs(t, c, "container line", hasLine("hello from api-2/app"))
	if srcs := c.Sources(); len(srcs) != 1 || srcs[0].Pod != "api-2" || srcs[0].Container != "app" {
		t.Fatalf("sources = %+v", srcs)
	}
	if c.(*logs.Streamer).BufferLines() != 7 {
		t.Fatal("request buffer size ignored")
	}
}

func TestLogsDeploymentFollowsPods(t *testing.T) {
	env, _ := newLogEnv(t)
	ref := resource.Ref{Kind: resource.Deployments.ID(), Namespace: "payments", Name: "api"}
	s, err := env.e.Logs(context.Background(), logs.Request{Targets: []resource.Ref{ref}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	waitLogs(t, s, "3 api sources", sourceCount(3, logs.SourceStreaming))
	for _, src := range s.Sources() {
		if !strings.HasPrefix(src.Pod, "api-") {
			t.Fatalf("unexpected source %+v", src)
		}
	}

	kube := env.clusters["alpha"].Kube
	p := podOn("payments", "api-4", "n1", map[string]string{"app": "api"}, "uid-rs")
	p.CreationTimestamp = metav1.NewTime(time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC))
	if _, err := kube.CoreV1().Pods("payments").Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitLogs(t, s, "new pod followed", hasLine("hello from api-4/app"))

	if err := kube.CoreV1().Pods("payments").Delete(context.Background(), "api-1", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	waitLogs(t, s, "deleted pod ended", func(lines []logs.Line, srcs []logs.Source) bool {
		for _, src := range srcs {
			if src.Pod == "api-1" && src.State == logs.SourceEnded {
				return hasLine("api-1: pod deleted")(lines, srcs)
			}
		}
		return false
	})
}

func TestLogsWorkloadKinds(t *testing.T) {
	env, _ := newLogEnv(t)
	tests := []struct {
		ref  resource.Ref
		pods int
	}{
		{resource.Ref{Kind: resource.Services.ID(), Namespace: "payments", Name: "api"}, 3},
		{resource.Ref{Kind: resource.StatefulSets.ID(), Namespace: "payments", Name: "db"}, 1},
		{resource.Ref{Kind: resource.ReplicaSets.ID(), Namespace: "payments", Name: "api-rs"}, 3},
	}
	for _, tt := range tests {
		s, err := env.e.Logs(context.Background(), logs.Request{Targets: []resource.Ref{tt.ref}})
		if err != nil {
			t.Fatalf("%s: %v", tt.ref, err)
		}
		waitLogs(t, s, tt.ref.String(), sourceCount(tt.pods, logs.SourceStreaming))
		s.Close()
	}

	bad := []resource.Ref{
		{Kind: resource.ConfigMaps.ID(), Namespace: "payments", Name: "x"},
		{Kind: resource.Services.ID(), Namespace: "payments", Name: "manual"}, // no selector
		{Kind: resource.Deployments.ID(), Namespace: "payments", Name: "missing"},
		{Kind: resource.Containers.ID(), Namespace: "payments", Name: "nocontainer"},
		{Kind: resource.Pods.ID(), Name: "api-1"},
	}
	for _, ref := range bad {
		if s, err := env.e.Logs(context.Background(), logs.Request{Targets: []resource.Ref{ref}}); err == nil {
			s.Close()
			t.Errorf("Logs(%s) succeeded", ref)
		}
	}
	if _, err := env.e.Logs(context.Background(), logs.Request{Targets: []resource.Ref{{Kind: resource.ConfigMaps.ID(), Namespace: "payments", Name: "x"}}}); !errors.Is(err, ErrNoLogTarget) {
		t.Errorf("configmap err = %v", err)
	}
	if _, err := env.e.Logs(context.Background(), logs.Request{}); err == nil {
		t.Error("empty request accepted")
	}
}

func TestLogsContextAndEngineClose(t *testing.T) {
	env, _ := newLogEnv(t)
	ref := resource.Ref{Kind: resource.Pods.ID(), Namespace: "payments", Name: "api-1"}
	ctx, cancel := context.WithCancel(context.Background())
	s, err := env.e.Logs(ctx, logs.Request{Targets: []resource.Ref{ref}})
	if err != nil {
		t.Fatal(err)
	}
	waitLogs(t, s, "line", hasLine("hello"))
	cancel()
	waitClosed(t, s)

	s2, err := env.e.Logs(context.Background(), logs.Request{Targets: []resource.Ref{ref}})
	if err != nil {
		t.Fatal(err)
	}
	env.e.Close()
	waitClosed(t, s2)
	s2.Close()
	if _, err := env.e.Logs(context.Background(), logs.Request{Targets: []resource.Ref{ref}}); !errors.Is(err, ErrNoSession) {
		t.Fatalf("after close err = %v", err)
	}
}

func waitClosed(t *testing.T, s logs.Stream) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-s.Notify():
			if !ok {
				return
			}
		case <-timeout:
			t.Fatal("stream not closed")
		}
	}
}
