package enginetest

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/logs"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// defaultBufferLines is the ring size of fake streams when the request
// does not set one.
const defaultBufferLines = 5000

// fakeTail is the number of past lines per source when the request asks
// for the default tail: enough to scroll, small enough to read in goldens.
const fakeTail = 24

// LogStream is the fake logs.Stream: a deterministic tail per source, then
// (with a log interval) live lines produced over time. Tests append lines
// with Fake.AppendLog.
type LogStream struct {
	f      *Fake
	mu     sync.Mutex
	buf    []logs.Line
	size   int
	seq    uint64
	srcs   []logs.Source
	notify chan struct{}
	done   chan struct{}
	once   sync.Once
	closed bool
}

var _ logs.Stream = (*LogStream)(nil)

// Notify implements logs.Stream.
func (s *LogStream) Notify() <-chan struct{} { return s.notify }

// Since implements logs.Stream.
func (s *LogStream) Since(seq uint64) (lines []logs.Line, last uint64, dropped bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	last = seq
	if len(s.buf) == 0 {
		return nil, last, false
	}
	first := s.buf[0].Seq
	dropped = first > seq+1 && s.seq > seq
	i := sort.Search(len(s.buf), func(i int) bool { return s.buf[i].Seq > seq })
	if i == len(s.buf) {
		return nil, last, dropped
	}
	lines = slices.Clone(s.buf[i:])
	return lines, lines[len(lines)-1].Seq, dropped
}

// Sources implements logs.Stream.
func (s *LogStream) Sources() []logs.Source {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.srcs)
}

// Close implements logs.Stream.
func (s *LogStream) Close() {
	s.once.Do(func() {
		close(s.done)
		s.mu.Lock()
		s.closed = true
		close(s.notify)
		s.mu.Unlock()
		s.f.mu.Lock()
		delete(s.f.streams, s)
		s.f.mu.Unlock()
	})
}

// append adds lines (Seq assigned here) and signals readers.
func (s *LogStream) append(lines ...logs.Line) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	for _, l := range lines {
		s.seq++
		l.Seq = s.seq
		s.buf = append(s.buf, l)
	}
	if over := len(s.buf) - s.size; over > 0 {
		s.buf = slices.Delete(s.buf, 0, over)
	}
	s.mu.Unlock()
	s.signal()
}

func (s *LogStream) signal() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	select {
	case s.notify <- struct{}{}:
	default: // coalesced
	}
}

// source is what the fake knows about one (pod, container) stream.
type logSource struct {
	ns, pod, container string
	status             string // pod status: "CrashLoopBackOff", "Running"…
	restarts           string
	module             string // Go module in stack traces
	endAtCrash         bool   // Dataset.LogsEndAtCrash
}

// Logs implements engine.Engine.
func (f *Fake) Logs(ctx context.Context, req logs.Request) (logs.Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("logs: %w", err)
	}
	if len(req.Targets) == 0 {
		return nil, errors.New("logs: no target")
	}
	f.mu.Lock()
	srcs, err := f.logSourcesLocked(req)
	now, interval := f.now, f.logInterval
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	size := req.BufferLines
	if size <= 0 {
		size = defaultBufferLines
	}
	s := &LogStream{f: f, size: size, notify: make(chan struct{}, 1), done: make(chan struct{})}
	for i, src := range srcs {
		st := logs.Source{Index: i, Namespace: src.ns, Pod: src.pod, Container: src.container, State: logs.SourceStreaming}
		switch {
		case req.Previous && (src.restarts == "0" || src.restarts == ""):
			st.State, st.Err = logs.SourceError, "previous terminated container "+src.container+" not found"
		case req.Previous:
			st.State = logs.SourceEnded
		case src.status == "CrashLoopBackOff" && i == firstOfPod(srcs, src.pod):
			st.State, st.Err = logs.SourceError, "container "+src.container+" is waiting to start: CrashLoopBackOff"
		case src.status == "Completed" || src.status == "Error" || src.status == "OOMKilled":
			st.State = logs.SourceEnded
		case src.status == "CrashLoopBackOff" && src.endAtCrash:
			// A sidecar of a crash-looping pod keeps running.
		case src.status != "Running" && src.status != "Terminating":
			st.State = logs.SourceConnecting
		}
		s.srcs = append(s.srcs, st)
	}
	s.append(tailLines(now, srcs, s.srcs, req)...)
	f.mu.Lock()
	f.streams[s] = struct{}{}
	f.mu.Unlock()
	if interval > 0 && !req.Previous {
		go s.produce(ctx, interval, now, srcs)
	}
	return s, nil
}

func firstOfPod(srcs []logSource, pod string) int {
	for i, s := range srcs {
		if s.pod == pod {
			return i
		}
	}
	return -1
}

// logSourcesLocked resolves the targets of a request into (pod, container)
// streams: pods, "pod/container" refs, and workloads (their pods).
func (f *Fake) logSourcesLocked(req logs.Request) ([]logSource, error) {
	ds := f.dataLocked()
	if ds == nil {
		return nil, fmt.Errorf("logs: %w", engine.ErrNoSession)
	}
	pods := ds.Lists[resource.Pods.ID()]
	var out []logSource
	seen := map[string]bool{}
	addPod := func(o *Object, only string) {
		for _, c := range o.Containers {
			if len(c.Cells) > 1 && c.Cells[1].Text == "init" {
				continue
			}
			if only != "" && c.Name != only {
				continue
			}
			key := o.Row.Namespace + "/" + o.Row.Name + "/" + c.Name
			if seen[key] {
				continue
			}
			seen[key] = true
			src := logSource{ns: o.Row.Namespace, pod: o.Row.Name, container: c.Name, module: ds.GoModule, endAtCrash: ds.LogsEndAtCrash}
			if len(o.Row.Cells) > 3 {
				src.status, src.restarts = o.Row.Cells[2].Text, strings.Fields(o.Row.Cells[3].Text + " 0")[0]
			}
			out = append(out, src)
		}
	}
	findPod := func(ns, name string) *Object {
		if pods == nil {
			return nil
		}
		for _, o := range pods.Objects {
			if o.Row.Name == name && o.Row.Namespace == ns {
				return o
			}
		}
		return nil
	}
	for _, t := range req.Targets {
		switch t.Kind {
		case resource.Pods.ID():
			if o := findPod(t.Namespace, t.Name); o != nil {
				addPod(o, req.Container)
			}
		case "containers":
			pod, ctr, ok := strings.Cut(t.Name, "/")
			if !ok {
				return nil, fmt.Errorf("logs: container target %q is not <pod>/<container>", t.Name)
			}
			if o := findPod(t.Namespace, pod); o != nil {
				addPod(o, ctr)
			}
		case resource.Services.ID():
			if pods != nil {
				for _, o := range pods.Objects {
					if o.Row.Namespace == t.Namespace && o.Row.Labels["app"] == t.Name {
						addPod(o, req.Container)
					}
				}
			}
		default:
			owner := f.findLocked(t)
			if owner == nil {
				return nil, fmt.Errorf("logs: %s %s not found", t.Kind, refName(t))
			}
			if pods != nil {
				for _, o := range pods.Objects {
					if o.Owner == owner.Row.UID {
						addPod(o, req.Container)
					}
				}
			}
		}
	}
	return out, nil
}

// produce emits live lines until the stream or the request context ends.
func (s *LogStream) produce(ctx context.Context, interval time.Duration, start time.Time, srcs []logSource) {
	t := time.NewTicker(interval)
	defer t.Stop()
	began := time.Now()
	n := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.done:
			return
		case <-t.C:
			n++
			states := s.Sources()
			var live []int
			for i, st := range states {
				if st.State == logs.SourceStreaming {
					live = append(live, i)
				}
			}
			if len(live) == 0 {
				continue
			}
			i := live[n%len(live)]
			at := start.Add(time.Since(began))
			s.append(lineFor(srcs[i], i, fakeTail+n, at))
			if n%7 == 0 && len(live) > 1 { // bursts: several lines at once
				j := live[(n+1)%len(live)]
				s.append(lineFor(srcs[j], j, fakeTail+n+1, at))
			}
		}
	}
}

// tailLines builds the deterministic past lines of every source, merged by
// time like the real engine does.
func tailLines(now time.Time, srcs []logSource, states []logs.Source, req logs.Request) []logs.Line {
	tail := fakeTail
	if req.TailLines > 0 {
		tail = min(int(req.TailLines), 200)
	}
	var out []logs.Line
	for i, src := range srcs {
		if states[i].State == logs.SourceError && req.Previous {
			continue
		}
		if states[i].State == logs.SourceConnecting {
			continue
		}
		if req.Previous {
			out = append(out, previousLines(now, src, i)...)
			continue
		}
		n := tail
		if src.status == "CrashLoopBackOff" {
			n = min(tail, 8)
		}
		end := now
		if src.endAtCrash && src.status == "CrashLoopBackOff" && i == firstOfPod(srcs, src.pod) {
			end = now.Add(-41 * time.Second) // the last lines before the crash
		}
		for k := 0; k < n; k++ {
			at := end.Add(-time.Duration(n-k)*7*time.Second - time.Duration(i)*time.Second)
			out = append(out, lineFor(src, i, k, at))
		}
		switch {
		case src.status == "CrashLoopBackOff" && i == firstOfPod(srcs, src.pod):
			out = append(out, crashLines(now.Add(-41*time.Second), src, i)...)
			out = append(out, logs.Line{Time: now.Add(-40 * time.Second), Pod: src.pod, Container: src.container, Source: i, System: true,
				Text: "container " + src.container + " terminated (exit code 2), back-off 5m0s restarting it…"})
		case src.status == "OOMKilled":
			out = append(out, logs.Line{Time: now.Add(-4 * time.Minute), Pod: src.pod, Container: src.container, Source: i, System: true,
				Text: "container " + src.container + " was OOMKilled (limit 256Mi)"})
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].Time.Before(out[b].Time) })
	return out
}

// previousLines is the output of the previous (crashed) instance.
func previousLines(now time.Time, src logSource, i int) []logs.Line {
	start := now.Add(-6 * time.Minute)
	var out []logs.Line
	for k := 0; k < 10; k++ {
		out = append(out, lineFor(src, i, k, start.Add(time.Duration(k)*3*time.Second)))
	}
	out = append(out, crashLines(start.Add(31*time.Second), src, i)...)
	out = append(out, logs.Line{Time: start.Add(32 * time.Second), Pod: src.pod, Container: src.container, Source: i, System: true,
		Text: "end of the previous instance of " + src.container + " (exit code 2)"})
	return out
}

func crashLines(at time.Time, src logSource, i int) []logs.Line {
	module := src.module
	if module == "" {
		module = "github.com/acme/api"
	}
	ts := at.UTC().Format(time.RFC3339)
	if src.endAtCrash {
		ts = at.UTC().Format("2006-01-02T15:04:05.000Z") // like the other lines
	}
	text := []string{
		`level=error ts=` + ts + ` msg="cannot load ledger client" err="dial tcp 10.96.40.8:5432: connect: connection refused"`,
		"panic: runtime error: invalid memory address or nil pointer dereference",
		"[signal SIGSEGV: segmentation violation code=0x1 addr=0x28 pc=0x9a3f12]",
		"",
		"goroutine 1 [running]:",
		module + "/internal/ledger.(*Client).Balance(0x0, {0xc1e3a0, 0xc000126000}, {0xc00012e1b0, 0x8})",
		"\t/src/internal/ledger/client.go:88 +0x32",
		"main.main()",
		"\t/src/cmd/api/main.go:61 +0x5d4",
	}
	out := make([]logs.Line, len(text))
	for k, t := range text {
		out[k] = logs.Line{Time: at, Pod: src.pod, Container: src.container, Source: i, Text: t}
	}
	return out
}

// lineFor returns the k-th line of a source: realistic output per
// container image, deterministic for (source, k).
func lineFor(src logSource, i, k int, at time.Time) logs.Line {
	h := fnv.New32a()
	_, _ = fmt.Fprintf(h, "%s/%s/%d", src.pod, src.container, k)
	v := int(h.Sum32())
	ts := at.UTC().Format("2006-01-02T15:04:05.000Z")
	paths := []string{"/v1/orders", "/v1/orders/8812", "/v1/payments", "/healthz", "/v1/refunds", "/metrics"}
	path := paths[v%len(paths)]
	status := []int{200, 200, 200, 201, 200, 204, 404, 200, 500}[v%9]
	ms := 3 + v%140
	var text string
	switch src.container {
	case "envoy":
		text = fmt.Sprintf(`[%s] "GET %s HTTP/1.1" %d - 0 %d %d %d "-" "Go-http-client/1.1" "%08x" "api.payments.svc"`,
			ts, path, status, 120+v%900, ms, ms-1, v)
	case "api":
		switch {
		case status >= 500:
			text = fmt.Sprintf(`level=error ts=%s msg="request failed" method=POST path=%s status=%d duration=%dms err="ledger: context deadline exceeded"`, ts, path, status, ms)
		case k%11 == 5:
			text = fmt.Sprintf(`level=warn ts=%s msg="slow query" table=orders rows=%d duration=%dms`, ts, 40+v%400, 300+v%700)
		default:
			text = fmt.Sprintf(`level=info ts=%s msg="request served" method=GET path=%s status=%d duration=%dms`, ts, path, status, ms)
		}
	case "worker", "etl", "loader":
		lvl := "info"
		if v%13 == 0 {
			lvl = "warn"
		}
		text = fmt.Sprintf(`{"level":%q,"ts":%q,"msg":"job processed","queue":"payments","job":"job-%04d","ms":%d}`, lvl, ts, 4000+k*7+v%7, ms)
	case "nginx", "web", "cart", "search":
		text = fmt.Sprintf(`10.244.%d.%d - - [%s] "GET %s HTTP/1.1" %d %d "-" "Mozilla/5.0"`, v%4, 2+v%250, at.UTC().Format("02/Jan/2006:15:04:05 -0700"), path, status, 200+v%4000)
	case "postgres":
		text = fmt.Sprintf(`%s UTC [%d] LOG:  checkpoint complete: wrote %d buffers (%d.%d%%); 0 WAL file(s) added`, at.UTC().Format("2006-01-02 15:04:05.000"), 60+v%40, v%300, v%3, v%10)
	case "coredns":
		text = fmt.Sprintf(`[INFO] 10.244.%d.%d:%d - %d "A IN api.payments.svc.cluster.local. udp 52 false 512" NOERROR qr,aa,rd 106 0.000%03ds`, v%4, 2+v%250, 30000+v%30000, v%65536, v%999)
	default:
		text = fmt.Sprintf("%s INFO  [%s] tick %d handled in %dms", ts, src.container, k, ms)
	}
	return logs.Line{Time: at, Pod: src.pod, Container: src.container, Source: i, Text: text}
}

// AppendLog appends a line to every open stream, from its first source
// (tests: drive follow mode and notifications deterministically).
func (f *Fake) AppendLog(text string) {
	f.mu.Lock()
	streams := make([]*LogStream, 0, len(f.streams))
	for s := range f.streams {
		streams = append(streams, s)
	}
	now := f.now
	f.mu.Unlock()
	for _, s := range streams {
		l := logs.Line{Time: now, Text: text, Source: logs.NoSource, System: true}
		if srcs := s.Sources(); len(srcs) > 0 {
			l.Pod, l.Container, l.Source, l.System = srcs[0].Pod, srcs[0].Container, srcs[0].Index, false
		}
		s.append(l)
	}
}

// OpenLogStreams returns the number of streams not closed yet (leak checks).
func (f *Fake) OpenLogStreams() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.streams)
}
