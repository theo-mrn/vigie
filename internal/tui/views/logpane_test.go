package views

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/core/logs"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func testPane(t *testing.T) *logPane {
	t.Helper()
	f := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	t.Cleanup(f.Close)
	p := newLogPane(testEnv(t, f, time.Millisecond), false)
	p.height = 10
	return p
}

func lines(n int, f func(i int) string) []logs.Line {
	out := make([]logs.Line, n)
	for i := range out {
		out[i] = logs.Line{Seq: uint64(i + 1), Text: f(i), Source: i % 2}
	}
	return out
}

func TestLogPaneBufferIsBounded(t *testing.T) {
	p := testPane(t)
	p.setFilter("even")
	for b := 0; b < 30; b++ {
		p.appendLines(lines(1000, func(i int) string {
			if i%2 == 0 {
				return fmt.Sprintf("batch %d line %d even", b, i)
			}
			return fmt.Sprintf("batch %d line %d odd", b, i)
		}))
	}
	if n := len(p.lines); n > maxLogLines+maxLogLines/4 {
		t.Fatalf("buffer holds %d lines, bound is %d", n, maxLogLines+maxLogLines/4)
	}
	if p.dropped == 0 {
		t.Fatal("dropped lines are not counted")
	}
	for _, li := range p.vis {
		if li < 0 || li >= len(p.lines) || !strings.Contains(p.lines[li].Text, "even") {
			t.Fatalf("filter index %d is stale after trimming", li)
		}
	}
	if last := p.lines[len(p.lines)-1].Text; last != "batch 29 line 999 odd" {
		t.Fatalf("newest line lost: %q", last)
	}
}

func TestLogPaneFilter(t *testing.T) {
	p := testPane(t)
	p.appendLines(lines(6, func(i int) string {
		return []string{"GET /health 200", "ERROR db timeout", "GET /api 500", "error: retry", "ok", "Error again"}[i]
	}))
	p.setFilter("error") // smart case: lower-case pattern is case-insensitive
	if p.visLen() != 3 {
		t.Fatalf("smart-case filter kept %d lines, want 3", p.visLen())
	}
	p.setFilter("Error") // an upper-case letter makes it case-sensitive
	if p.visLen() != 1 {
		t.Fatalf("case-sensitive filter kept %d lines, want 1", p.visLen())
	}
	p.setFilter("(unclosed")
	if p.filterErr == "" {
		t.Fatal("invalid regex shows no error")
	}
	if p.filterSrc != "Error" || p.visLen() != 1 {
		t.Fatal("an invalid regex must keep the previous filter")
	}
	p.setFilter(`\b5\d\d$`)
	p.appendLines([]logs.Line{{Text: "POST /pay 503"}, {Text: "POST /pay 201"}})
	if p.visLen() != 2 {
		t.Fatalf("incremental filter: %d lines, want 2", p.visLen())
	}
	p.setFilter("")
	if p.visLen() != 8 {
		t.Fatal("clearing the filter must show every line")
	}
}

func TestLogPaneSearch(t *testing.T) {
	p := testPane(t)
	p.appendLines(lines(40, func(i int) string {
		if i%10 == 3 {
			return fmt.Sprintf("line %d needle here", i)
		}
		return fmt.Sprintf("line %d", i)
	}))
	p.view(80, 10)
	p.setSearch("NEEDLE")
	if p.match != 33 {
		t.Fatalf("search from the end should find line 33, got %d", p.match)
	}
	p.nextMatch(-1)
	if p.match != 23 {
		t.Fatalf("N should go to line 23, got %d", p.match)
	}
	p.nextMatch(1)
	if p.match != 33 {
		t.Fatalf("n should go back to 33, got %d", p.match)
	}
	p.nextMatch(1)
	if p.match != 3 {
		t.Fatalf("n should wrap to 3, got %d", p.match)
	}
	out := ansi.Strip(p.view(80, 10))
	if !strings.Contains(out, "line 3 needle here") {
		t.Fatalf("current match not on screen:\n%s", out)
	}
	if p.follow {
		t.Fatal("jumping to a match must leave follow mode")
	}
}

func TestLogPaneFollowAndPause(t *testing.T) {
	p := testPane(t)
	p.appendLines(lines(50, func(i int) string { return fmt.Sprintf("l%d", i) }))
	out := ansi.Strip(p.view(40, 10))
	if !strings.Contains(out, "l49") {
		t.Fatalf("following must show the last line:\n%s", out)
	}
	p.scroll(-1)
	if p.follow {
		t.Fatal("scrolling up must pause follow")
	}
	p.appendLines(lines(3, func(i int) string { return fmt.Sprintf("new%d", i) }))
	if p.unseen != 3 {
		t.Fatalf("unseen = %d, want 3", p.unseen)
	}
	if out := ansi.Strip(p.view(40, 10)); strings.Contains(out, "new2") {
		t.Fatal("new lines must not move the view while not following")
	}
	p.handleKey(tea.KeyPressMsg{Code: 'G', Text: "G"})
	if !p.follow || p.unseen != 0 {
		t.Fatal("G must resume follow")
	}
	p.togglePause()
	if !p.paused {
		t.Fatal("space must pause")
	}
	before := len(p.lines)
	p.held = append(p.held, logs.Line{Text: "held"}) // what read() does while paused
	p.togglePause()
	if len(p.lines) != before+1 || len(p.held) != 0 {
		t.Fatal("resuming must append the buffered lines")
	}
}

func TestLogPaneSystemLinesAndTabs(t *testing.T) {
	p := testPane(t)
	p.sources = []logs.Source{{Index: 0, Pod: "api-1", Container: "api"}, {Index: 1, Pod: "api-2", Container: "api"}}
	p.appendLines([]logs.Line{
		{Text: "a\tb", Source: 0},
		{Text: "deploy/api: no pod matches yet", Source: logs.NoSource, System: true},
	})
	out := ansi.Strip(p.view(60, 4))
	if !strings.Contains(out, "a       b") {
		t.Fatalf("tabs are not expanded:\n%s", out)
	}
	if !strings.Contains(out, "api-1") || !strings.Contains(out, "no pod matches yet") {
		t.Fatalf("prefix or system line missing:\n%s", out)
	}
}

// TestLogsViewClosesStream checks that closing the view (or restarting
// with p) leaves no stream open on the engine.
func TestLogsViewClosesStream(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	t.Cleanup(f.Close)
	env := testEnv(t, f, time.Millisecond)
	pod := resource.Ref{Kind: resource.Pods.ID(), Namespace: "payments", Name: "api-cd4dcnnpd-qjvl2"}
	v := NewLogsView(env, []resource.Ref{pod}, "", "")
	started := runStart(t, v.pane, v.Init())
	if !started || f.OpenLogStreams() != 1 {
		t.Fatalf("stream not open (open=%d)", f.OpenLogStreams())
	}
	if len(v.pane.lines) == 0 || len(v.pane.sources) != 2 {
		t.Fatalf("lines=%d sources=%d", len(v.pane.lines), len(v.pane.sources))
	}
	// p restarts on the previous instance.
	_, cmd := v.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
	runStart(t, v.pane, cmd)
	if f.OpenLogStreams() != 1 || !v.pane.req.Previous {
		t.Fatalf("previous restart: open=%d previous=%v", f.OpenLogStreams(), v.pane.req.Previous)
	}
	v.Close()
	if n := f.OpenLogStreams(); n != 0 {
		t.Fatalf("%d streams left open after Close", n)
	}
}

// runStart runs the open command of a pane (not the blocking wait).
func runStart(t *testing.T, p *logPane, cmd tea.Cmd) bool {
	t.Helper()
	if cmd == nil {
		return false
	}
	msg := cmd()
	b, ok := msg.(tea.BatchMsg)
	if !ok {
		t.Fatalf("unexpected start message %T", msg)
	}
	for _, c := range b {
		if c == nil {
			continue
		}
		if m, ok := c().(logStartedMsg); ok {
			p.update(m)
			return true
		}
	}
	return false
}
