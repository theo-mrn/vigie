package views

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/core/logs"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
)

func TestLogPaneV2JSONColoringAndStructuredFilter(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	env := testEnv(t, f, 0)
	p := newLogPane(env, false)
	p.req = logs.Request{Targets: []resource.Ref{{Kind: resource.Pods.ID(), Namespace: "payments", Name: "worker"}}}
	defer p.stop()
	p.appendLines([]logs.Line{
		{Time: enginetest.Epoch.Add(-2 * time.Minute), Text: `{"level":"error","status":502,"msg":"upstream fail"}`},
		{Time: enginetest.Epoch.Add(-1 * time.Minute), Text: `{"level":"info","status":200,"msg":"ok"}`},
	})
	raw := p.view(100, 10)
	stripped := ansi.Strip(raw)
	if !strings.Contains(stripped, `"upstream fail"`) {
		t.Fatalf("missing JSON log text:\n%s", stripped)
	}
	// Structured filter keeps only matching error line.
	p.setFilter("level=error status>=500")
	if p.filterErr != "" || p.visLen() != 1 {
		t.Fatalf("filterErr=%q visLen=%d, want 1", p.filterErr, p.visLen())
	}
	// Invalid regex inside level=(warn|error reports error cleanly.
	p.setFilter("level=(warn|error")
	if !strings.Contains(p.filterErr, "missing closing )") {
		t.Fatalf("expected missing closing ) error, got %q", p.filterErr)
	}
}

func TestLogPaneV2EventsCorrelationAndCleanup(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	env := testEnv(t, f, 0)
	podRef := resource.Ref{Kind: resource.Pods.ID(), Namespace: "payments", Name: "api-cd4dcnnpd-qjvl2"}
	p := newLogPane(env, false)
	p.req = logs.Request{Targets: []resource.Ref{podRef}}
	p.appendLines([]logs.Line{
		{Time: enginetest.Epoch.Add(-10 * time.Minute), Text: "started"},
		{Time: enginetest.Epoch.Add(-1 * time.Second), Text: "latest"},
	})
	before := f.SubscriberCount(resource.Events.ID())
	p.toggleEvents()
	if !p.showEvents {
		t.Fatal("expected showEvents true")
	}
	if after := f.SubscriberCount(resource.Events.ID()); after != before+1 {
		t.Fatalf("expected events subscriber count %d, got %d", before+1, after)
	}
	if len(p.eventLines) == 0 {
		t.Fatal("expected correlated event lines for CrashLoop pod")
	}
	out := ansi.Strip(p.view(120, 12))
	if !strings.Contains(out, "EVENT ") {
		t.Fatalf("expected EVENT marker in view:\n%s", out)
	}
	// Stopping must unsubscribe cleanly.
	p.stop()
	if after := f.SubscriberCount(resource.Events.ID()); after != before {
		t.Fatalf("event subscriber leaked: got %d, want %d", after, before)
	}
}

func TestLogPaneV2ExportFile(t *testing.T) {
	f := enginetest.New(enginetest.Deterministic(enginetest.Epoch)...)
	env := testEnv(t, f, 0)
	p := newLogPane(env, false)
	p.req = logs.Request{Targets: []resource.Ref{{Kind: resource.Pods.ID(), Namespace: "payments", Name: "api"}}}
	defer p.stop()
	p.appendLines([]logs.Line{
		{Time: enginetest.Epoch.Add(-10 * time.Second), Text: "line one"},
		{Time: enginetest.Epoch.Add(-5 * time.Second), Text: "line two"},
	})
	// Trigger export input via E.
	ok, _ := p.handleKey(tea.KeyPressMsg{Code: 'E', Text: "E"})
	if !ok || p.inputMode != logInputExport {
		t.Fatalf("expected export input mode, ok=%v mode=%d", ok, p.inputMode)
	}
	dst := filepath.Join(t.TempDir(), "sub", "out.log")
	p.input.SetValue(dst)
	cmd := p.inputKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("expected async export cmd")
	}
	msg := cmd()
	toastMsg, ok := msg.(msgs.Toast)
	if !ok || toastMsg.Level != 1 {
		t.Fatalf("expected success toast, got %#v", msg)
	}
	data, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "line one\nline two\n" {
		t.Fatalf("exported content = %q", string(data))
	}
}

// Keys, strings and numbers of one line must not share a color.
func TestJSONLineColorsEachToken(t *testing.T) {
	env := testEnv(t, enginetest.New(enginetest.Deterministic(enginetest.Epoch)...), 0)
	p := newLogPane(env, false)
	p.req = logs.Request{Targets: []resource.Ref{{Kind: resource.Pods.ID(), Namespace: "payments", Name: "worker"}}}
	defer p.stop()
	p.appendLines([]logs.Line{{Time: enginetest.Epoch, Text: `{"status":502,"msg":"fail"}`}})
	out := p.view(100, 5)
	s := &env.Theme.S
	for _, want := range []string{s.YAMLKey.Render(`"status"`), s.YAMLNumber.Render("502"), s.YAMLString.Render(`"fail"`)} {
		if !strings.Contains(out, want) {
			t.Errorf("token not styled on its own: %q\nin %q", want, out)
		}
	}
}
