package builtin

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/config"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// helperEnv makes the test binary act as a T1 command (see TestMain).
func helperEnv(mode string, exit string) func() []string {
	return func() []string {
		return append(os.Environ(),
			"VIGIE_TEST_HELPER="+mode, "VIGIE_TEST_EXIT="+exit,
			"KUBECONFIG=/home/user/.kube/secret-config",
			"KUBERNETES_SERVICE_HOST=10.0.0.1")
	}
}

func cmdFixture(t *testing.T, mode, exit string, cmds ...config.CommandPlugin) *fixture {
	pod := runningPod("payments", "api-1", map[string]string{"app": "api", "tier": "web"})
	return newFixture(t, []runtime.Object{pod, deployment("payments", "api", 1)}, func(d *Deps) {
		d.Commands = cmds
		d.Environ = helperEnv(mode, exit)
	})
}

func printCmd(mode string) config.CommandPlugin {
	return config.CommandPlugin{
		ID: "printer", Title: "Print", AppliesTo: []string{"po", "deployments"}, Key: "P",
		Command: os.Args[0],
		Args: []string{
			"-n", "{{.Namespace}}", "{{.Name}}", "--context", "{{.Context}}", "{{.Kind}}",
			"{{.Labels.app}}", "{{range .Selection}}{{.Name}},{{end}}",
		},
		Mode: mode,
	}
}

func TestCommandDescriptorAndApplies(t *testing.T) {
	read := newCommandAction(nil, config.CommandPlugin{ID: "stern", AppliesTo: []string{"pods", "deploy"}})
	d := read.Descriptor()
	if d.ID != "cmd.stern" || d.Title != "stern" || d.Writes || d.Destructive || d.Audit || !d.Multi || d.Source != contrib.Plugin("stern") {
		t.Fatalf("descriptor = %+v", d)
	}
	if !read.Applies(resource.Pods) || !read.Applies(resource.Deployments) || read.Applies(resource.Services) {
		t.Fatal("Applies mismatch")
	}
	destr := newCommandAction(nil, config.CommandPlugin{ID: "nuke", AppliesTo: []string{"*"}, Destructive: true}).Descriptor()
	if !destr.Writes || !destr.Destructive || !destr.Audit {
		t.Fatalf("destructive descriptor = %+v", destr)
	}
	confirm := newCommandAction(nil, config.CommandPlugin{ID: "c", AppliesTo: []string{"*"}, Confirm: true})
	if d := confirm.Descriptor(); !d.Writes || d.Destructive || !d.Audit {
		t.Fatalf("confirm descriptor = %+v", d)
	}
	if !confirm.Applies(resource.Containers) || !confirm.Applies(resource.CRDs) {
		t.Fatal(`"*" applies to every kind`)
	}
}

func TestCommandOutputMode(t *testing.T) {
	f := cmdFixture(t, "print", "0", printCmd(config.ModeOutput))
	pods := f.kind(resource.Pods)
	hostile := "api-1; rm -rf / $(id)"
	tg := target(pods, nil, ref("payments", "api-1"), ref("payments", hostile))
	p := f.plan("cmd.printer", tg)
	if p.Confirm != action.ConfirmNone {
		t.Fatalf("confirm = %v", p.Confirm)
	}
	wantContains(t, p.Preview.Summary, "Run (output mode):", `"api-1,api-1; rm -rf / $(id),"`, "KUBECONFIG is not passed")
	res, err := f.exec.Execute(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, res.Output,
		"arg=-n\narg=payments\narg=api-1\narg=--context\narg=test\narg=pod\narg=api\n",
		"arg=api-1,"+hostile+",\n",
		"KUBECONFIG=\n", "to-stderr")
	if len(f.audit.all()) != 0 {
		t.Fatal("non-confirmed command must not be audited")
	}
}

func TestCommandOutputFailures(t *testing.T) {
	f := cmdFixture(t, "print", "3", printCmd(config.ModeOutput))
	res, err := f.run("cmd.printer", target(f.kind(resource.Pods), nil, ref("payments", "api-1")))
	wantErrContains(t, err, "exited with status 3")
	wantContains(t, res.Output, "arg=api-1", "[exit status 3]")

	f = cmdFixture(t, "flood", "0", printCmd(config.ModeOutput))
	res, err = f.run("cmd.printer", target(f.kind(resource.Pods), nil, ref("payments", "api-1")))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Output) > OutputLimit+100 || !strings.Contains(res.Output, "[output truncated") {
		t.Fatalf("output len %d", len(res.Output))
	}

	missing := printCmd(config.ModeOutput)
	missing.Command = "vigie-no-such-command-xyz"
	f = cmdFixture(t, "print", "0", missing)
	_, err = f.run("cmd.printer", target(f.kind(resource.Pods), nil, ref("payments", "api-1")))
	wantErrContains(t, err, "not found")
}

func TestCommandOutputTimeout(t *testing.T) {
	f := cmdFixture(t, "sleep", "0", printCmd(config.ModeOutput))
	a, _ := f.reg.Get("cmd.printer")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := a.(*commandAction).runOutput(ctx, []string{os.Args[0]}, helperEnv("sleep", "0")(), "sleeper")
	if err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("timeout: %v after %s", err, time.Since(start))
	}
}

func TestCommandForegroundMode(t *testing.T) {
	c := printCmd(config.ModeForeground)
	c.Confirm = true
	f := cmdFixture(t, "print", "0", c)
	p := f.plan("cmd.printer", target(f.kind(resource.Deployments), nil, ref("payments", "api")))
	if p.Confirm != action.ConfirmYesNo {
		t.Fatalf("confirm: true must ask for confirmation: %v", p.Confirm)
	}
	res, err := f.exec.Execute(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	res.Terminal.SetStdin(strings.NewReader(""))
	res.Terminal.SetStdout(&out)
	res.Terminal.SetStderr(&out)
	termErr := res.Terminal.Run()
	then, err := res.Then(context.Background(), termErr)
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, then.Message, "finished")
	wantContains(t, out.String(), "arg=deployment", "KUBECONFIG=\n")
	if e := f.audit.all(); len(e) != 2 || e[0].Source != contrib.Plugin("printer") {
		t.Fatalf("audit = %+v", e)
	}
	_, err = res.Then(context.Background(), os.ErrClosed)
	wantErrContains(t, err, "failed")
}

func TestCommandBackgroundMode(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	c := config.CommandPlugin{ID: "bg", AppliesTo: []string{"*"}, Command: os.Args[0], Args: []string{marker}, Mode: config.ModeBackground}
	f := cmdFixture(t, "touch", "0", c)
	res, err := f.run("cmd.bg", target(f.kind(resource.Pods), nil, ref("payments", "api-1")))
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, res.Message, "in the background (pid ")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background command did not run")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestCommandEnvFiltered(t *testing.T) {
	got := commandEnv([]string{"PATH=/bin", "KUBECONFIG=/x", "kubeconfig=/y", "KUBERNETES_SERVICE_HOST=1", "HOME=/h"})
	if strings.Join(got, " ") != "PATH=/bin HOME=/h" {
		t.Fatalf("env = %v", got)
	}
}

func TestCommandBadTemplate(t *testing.T) {
	c := printCmd(config.ModeOutput)
	c.Args = []string{"{{.Secret}}"}
	f := cmdFixture(t, "print", "0", c)
	_, err := f.exec.Plan(context.Background(), "cmd.printer", target(f.kind(resource.Pods), nil, ref("payments", "api-1")))
	wantErrContains(t, err, "unknown variable")
}

func TestQuoteArgv(t *testing.T) {
	if got := quoteArgv([]string{"stern", "-n", "a b", ""}); got != `stern -n "a b" ""` {
		t.Fatalf("quoteArgv = %s", got)
	}
}
