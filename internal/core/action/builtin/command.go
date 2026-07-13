package builtin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/config"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// filteredEnv lists the environment variables never passed to T1 commands
// (ARCHITECTURE.md §9.5: no KUBECONFIG nor token): KUBECONFIG, and the
// in-cluster variables that would let client libraries pick up the pod's
// service account when Vigie itself runs in a pod.
var filteredEnv = []string{"KUBECONFIG", "KUBERNETES_SERVICE_HOST", "KUBERNETES_SERVICE_PORT"}

// commandAction is a T1 command plugin (config.yaml plugins.commands,
// §9.8): an external program run on the selection. Its arguments are
// text/template strings rendered per argument and passed as an argv array,
// never through a shell, so a hostile object name cannot inject anything.
//
// Environment: the command inherits Vigie's environment minus filteredEnv.
// KUBECONFIG is NOT passed (§9.5): tools such as stern read the default
// ~/.kube/config and should be given "--context {{.Context}}". When Vigie
// runs on another kubeconfig, set it explicitly with command: env and
// args: ["KUBECONFIG=/path", "stern", …]. This is a trust boundary in name
// only: a T1 command runs with the user's rights and can read any file the
// user can (see the "honesty" section of §9.5).
type commandAction struct {
	env *env
	c   config.CommandPlugin
}

func newCommandAction(e *env, c config.CommandPlugin) *commandAction {
	return &commandAction{env: e, c: c}
}

func (a *commandAction) Descriptor() action.Descriptor {
	title := a.c.Title
	if title == "" {
		title = a.c.ID
	}
	return action.Descriptor{
		ID: CommandIDPrefix + a.c.ID, Title: title, Key: a.c.Key,
		Destructive: a.c.Destructive,
		// confirm: true asks for a confirmation; the executor only confirms
		// (and audits) writes, so a confirmed command counts as one.
		Writes: a.c.Confirm || a.c.Destructive,
		Multi:  true,
		Audit:  a.c.Audited(),
		Source: contrib.Plugin(a.c.ID),
	}
}

func (a *commandAction) Applies(k resource.Kind) bool {
	for _, s := range a.c.AppliesTo {
		s = strings.TrimSpace(s)
		if s == "*" || k.Matches(s) {
			return true
		}
	}
	return false
}

// templateData builds the T1 template variables from a target.
func (a *commandAction) templateData(ctx context.Context, t action.Target) config.TemplateData {
	first := t.Refs[0]
	d := config.TemplateData{
		Context: t.Context, Namespace: first.Namespace, Name: first.Name, Kind: kindLabel(t.Kind),
		Labels: map[string]string{},
	}
	for _, r := range t.Refs {
		d.Selection = append(d.Selection, config.TemplateRef{Kind: kindLabel(t.Kind), Namespace: r.Namespace, Name: r.Name})
	}
	d.Labels = a.labels(ctx, t)
	return d
}

// labels returns the labels of the first object (of the pod for a
// container row), best effort.
func (a *commandAction) labels(ctx context.Context, t action.Target) map[string]string {
	k, r := t.Kind, t.Refs[0]
	if pr, _, ok := resource.ParseContainerRef(r); ok {
		k, r = resource.Pods, pr
	}
	if !isAPIKind(k) {
		return map[string]string{}
	}
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return map[string]string{}
	}
	obj, err := cachedOrLive(ctx, sess, k, r)
	if err != nil {
		return map[string]string{}
	}
	type labeled interface{ GetLabels() map[string]string }
	if l, ok := obj.(labeled); ok && l.GetLabels() != nil {
		return l.GetLabels()
	}
	return map[string]string{}
}

func (a *commandAction) argv(ctx context.Context, t action.Target) ([]string, error) {
	args, err := a.c.RenderArgs(a.templateData(ctx, t))
	if err != nil {
		return nil, userErrorf("%v", err)
	}
	return append([]string{a.c.Command}, args...), nil
}

func (a *commandAction) Preview(ctx context.Context, t action.Target) (action.Preview, error) {
	argv, err := a.argv(ctx, t)
	if err != nil {
		return action.Preview{}, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Run (%s mode): %s\n", a.c.EffectiveMode(), quoteArgv(argv))
	b.WriteString("Runs with your user rights, without a shell; KUBECONFIG is not passed.")
	if a.c.Destructive {
		b.WriteString("\nThis command is declared destructive.")
	}
	return action.Preview{Summary: b.String()}, nil
}

func (a *commandAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	argv, err := a.argv(ctx, t)
	if err != nil {
		return action.Result{}, err
	}
	env := commandEnv(a.env.Environ())
	name := filepath.Base(a.c.Command)
	switch a.c.EffectiveMode() {
	case config.ModeBackground:
		return a.runBackground(argv, env, name)
	case config.ModeOutput:
		return a.runOutput(ctx, argv, env, name)
	default:
		p, err := newProcCommand(argv, env)
		if err != nil {
			return action.Result{}, err
		}
		then := func(_ context.Context, termErr error) (action.Result, error) {
			if termErr != nil {
				return action.Result{}, userErrorf("%s failed: %v", name, termErr)
			}
			return action.Result{Message: name + " finished"}, nil
		}
		return action.Result{Terminal: p, Then: then}, nil
	}
}

// runBackground starts the command detached from the terminal (no stdin,
// output discarded, own process group) and reaps it when it exits.
func (a *commandAction) runBackground(argv, env []string, name string) (action.Result, error) {
	path, err := exec.LookPath(expandHome(argv[0]))
	if err != nil {
		return action.Result{}, userErrorf("command %q not found: %v", argv[0], err)
	}
	cmd := exec.Command(path, argv[1:]...) //nolint:gosec // argv array, never a shell line
	cmd.Env = env
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return action.Result{}, userErrorf("start %s: %v", name, err)
	}
	pid := cmd.Process.Pid
	go func() { _ = cmd.Wait() }() // reap; the exit status is not reported
	return action.Result{Message: fmt.Sprintf("Started %s in the background (pid %d)", name, pid)}, nil
}

// runOutput runs the command with a timeout and captures its combined
// output (capped at OutputLimit) for the output panel. A non-zero exit
// returns the output together with the error.
func (a *commandAction) runOutput(ctx context.Context, argv, env []string, name string) (action.Result, error) {
	path, err := exec.LookPath(expandHome(argv[0]))
	if err != nil {
		return action.Result{}, userErrorf("command %q not found: %v", argv[0], err)
	}
	ctx, cancel := context.WithTimeout(ctx, OutputTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, argv[1:]...) //nolint:gosec // argv array, never a shell line
	cmd.Env = env
	cmd.WaitDelay = 2 * time.Second
	out := &cappedBuffer{limit: OutputLimit}
	cmd.Stdout, cmd.Stderr = out, out
	runErr := cmd.Run()
	text := out.String()
	if out.truncated {
		text += fmt.Sprintf("\n[output truncated at %d bytes]\n", OutputLimit)
	}
	var exitErr *exec.ExitError
	switch {
	case runErr == nil:
		return action.Result{Output: text, Message: name + " finished"}, nil
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return action.Result{Output: text}, userErrorf("%s timed out after %s", name, OutputTimeout)
	case errors.As(runErr, &exitErr):
		text += fmt.Sprintf("\n[exit status %d]\n", exitErr.ExitCode())
		return action.Result{Output: text}, userErrorf("%s exited with status %d", name, exitErr.ExitCode())
	}
	return action.Result{Output: text}, userErrorf("%s failed: %v", name, runErr)
}

// commandEnv removes filteredEnv from an environment.
func commandEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		drop := false
		for _, f := range filteredEnv {
			if strings.EqualFold(k, f) {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, kv)
		}
	}
	return out
}

// quoteArgv renders an argv for display, quoting arguments that need it.
func quoteArgv(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		if a == "" || strings.ContainsAny(a, " \t\n\"'\\$`;&|<>()*?[]{}#~") {
			parts[i] = strconv.Quote(a)
		} else {
			parts[i] = a
		}
	}
	return strings.Join(parts, " ")
}

// cappedBuffer keeps the first limit bytes written to it.
type cappedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	room := c.limit - c.buf.Len()
	if room <= 0 {
		c.truncated = c.truncated || len(p) > 0
		return len(p), nil
	}
	if len(p) > room {
		c.buf.Write(p[:room])
		c.truncated = true
		return len(p), nil
	}
	c.buf.Write(p)
	return len(p), nil
}

func (c *cappedBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}
