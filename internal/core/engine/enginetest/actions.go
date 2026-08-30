package enginetest

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Action IDs of the default seed.
const (
	ActionDelete      = "resource.delete"
	ActionEdit        = "resource.edit"
	ActionCopyYAML    = "resource.copy-yaml"
	ActionCopyName    = "resource.copy-name"
	ActionShell       = "pod.shell"
	ActionPortForward = "pod.port-forward"
	ActionScale       = "workload.scale"
	ActionRestart     = "workload.restart"
	ActionCordon      = "node.cordon"
	ActionUncordon    = "node.uncordon"
	ActionDrain       = "node.drain"
	ActionTrigger     = "cronjob.trigger"
	ActionArgoOpen    = "argo.open"
	ActionCopySecret  = "secret.copy-value"
	ActionEditApply   = "internal.resource.edit-apply"
)

// DefaultActions returns the action descriptors of the default seed, by kind
// ID ("*" applies to every kind).
func DefaultActions() map[string][]action.Descriptor {
	b := contrib.Builtin
	scale := action.Descriptor{ID: ActionScale, Title: "Scale", Key: "S", Writes: true, Source: b,
		Params: []action.Param{{Name: "replicas", Prompt: "Replicas (N, +N, -N)", Default: "current"}}}
	restart := action.Descriptor{ID: ActionRestart, Title: "Rollout restart", Key: "r", Writes: true, Multi: true, Source: b}
	return map[string][]action.Descriptor{
		"*": {
			{ID: ActionDelete, Title: "Delete", Key: "d", Destructive: true, Writes: true, Multi: true, Source: b},
			{ID: ActionEdit, Title: "Edit", Key: "e", Writes: true, Source: b},
			{ID: ActionCopyYAML, Title: "Copy YAML", Key: "Y", Source: b},
			{ID: ActionCopyName, Title: "Copy name", Source: b},
			// Internal follow-up of Edit (arrives only as Result.Next): no
			// key, never listed in menus.
			{ID: ActionEditApply, Title: "Apply edit", Writes: true, Source: b},
		},
		resource.Pods.ID(): {
			{ID: ActionShell, Title: "Shell", Key: "s", Audit: true, Source: b,
				Params: []action.Param{{Name: "container", Prompt: "Container (auto = default container)", Default: "auto"}}},
			{ID: ActionPortForward, Title: "Port-forward", Key: "p", Audit: true, Source: b,
				Params: []action.Param{
					{Name: "remotePort", Prompt: "Remote port (auto = first container port)", Default: "auto"},
					{Name: "localPort", Prompt: "Local port (auto = same as remote, or free)", Default: "auto"},
				}},
		},
		resource.Deployments.ID(): {
			scale, restart,
			{ID: ActionArgoOpen, Title: "Argo: open in browser", Source: contrib.Plugin("argo-helper")},
		},
		resource.StatefulSets.ID(): {scale, restart},
		resource.DaemonSets.ID():   {restart},
		resource.Nodes.ID(): {
			{ID: ActionCordon, Title: "Cordon", Key: "C", Writes: true, Multi: true, Source: b},
			{ID: ActionUncordon, Title: "Uncordon", Key: "U", Writes: true, Multi: true, Source: b},
			{ID: ActionDrain, Title: "Drain", Key: "D", Destructive: true, Writes: true, Source: b},
		},
		resource.CronJobs.ID(): {
			{ID: ActionTrigger, Title: "Trigger now", Key: "t", Writes: true, Source: b},
		},
		resource.Secrets.ID(): {
			{ID: ActionCopySecret, Title: "Copy secret value", Audit: true, Source: b,
				Params: []action.Param{{Name: "key", Prompt: "Key (auto = the only key)", Default: "auto"}}},
		},
	}
}

func (f *Fake) defaultPlan(d action.Descriptor, t action.Target, s engine.SessionInfo) action.Plan {
	p := action.Plan{Action: d, Target: t, Confirm: action.ConfirmYesNo}
	switch {
	case !d.Writes && !d.Destructive:
		p.Confirm = action.ConfirmNone
	case s.Protected:
		p.Confirm = action.ConfirmTypeName
		p.ConfirmText = t.Refs[0].Name
		if len(t.Refs) > 1 {
			p.ConfirmText = fmt.Sprintf("%d %s", len(t.Refs), t.Kind.GVR.Resource)
		}
	}
	switch {
	case s.ReadOnly && d.Writes:
		p.Blocked = "read-only mode: write actions are disabled"
	case s.Protected && d.Destructive && len(t.Refs) > 1:
		p.Blocked = "bulk destructive actions are disabled on protected context " + s.Context
	}
	p.Preview = previewFor(d, t, s)
	return p
}

func previewFor(d action.Descriptor, t action.Target, s engine.SessionInfo) action.Preview {
	kind := strings.ToLower(t.Kind.GVK.Kind)
	var b strings.Builder
	if len(t.Refs) == 1 {
		fmt.Fprintf(&b, "%s %s %s on context %s.", d.Title, kind, refName(t.Refs[0]), s.Context)
	} else {
		fmt.Fprintf(&b, "%s %d %s on context %s:", d.Title, len(t.Refs), t.Kind.GVR.Resource, s.Context)
		for _, r := range t.Refs {
			fmt.Fprintf(&b, "\n  • %s", refName(r))
		}
	}
	pv := action.Preview{Summary: b.String()}
	switch d.ID {
	case ActionDelete:
		pv.Summary += "\nThis cannot be undone."
	case ActionScale:
		r := t.Refs[0]
		pv.Diff = fmt.Sprintf("--- %s (live)\n+++ %s (scaled)\n@@ spec @@\n-  replicas: 3\n+  replicas: %s\n", r, r, t.Params["replicas"])
	case ActionEdit, ActionEditApply:
		if t.Params["phase"] == "apply" {
			pv.Summary = fmt.Sprintf("Apply your changes to %s %s (server-side apply).", kind, refName(t.Refs[0]))
			pv.Diff = editDiff(t.Refs[0])
		}
	case ActionDrain:
		pv.Summary += "\nEvicts every pod scheduled on the node (PodDisruptionBudgets are honored)."
	}
	return pv
}

func editDiff(r resource.Ref) string {
	var b strings.Builder
	fmt.Fprintf(&b, "--- %s (live)\n+++ %s (edited)\n@@ metadata.labels @@\n", r, r)
	b.WriteString("   app: " + r.Name + "\n")
	b.WriteString("-  tier: backend\n+  tier: critical\n")
	b.WriteString("@@ spec.template.spec.containers[0].resources @@\n")
	for i := 0; i < 14; i++ {
		fmt.Fprintf(&b, "   # unchanged line %d\n", i+1)
	}
	b.WriteString("-  limits: { cpu: 500m, memory: 256Mi }\n+  limits: { cpu: \"1\", memory: 512Mi }\n")
	return b.String()
}

func refName(r resource.Ref) string {
	if r.Namespace == "" {
		return r.Name
	}
	return r.Namespace + "/" + r.Name
}

func (f *Fake) defaultExecute(p action.Plan) (action.Result, error) {
	t := p.Target
	kindID := t.Kind.ID()
	first := t.Refs[0]
	switch p.Action.ID {
	case ActionDelete:
		f.mu.Lock()
		for _, r := range t.Refs {
			if o := f.findLocked(r); o != nil {
				f.removeLocked(kindID, o.Row.UID)
			}
		}
		f.mu.Unlock()
		if len(t.Refs) == 1 {
			return action.Result{Message: fmt.Sprintf("Deleted %s %s", strings.ToLower(t.Kind.GVK.Kind), refName(first))}, nil
		}
		return action.Result{Message: fmt.Sprintf("Deleted %d %s", len(t.Refs), t.Kind.GVR.Resource)}, nil
	case ActionScale:
		arg := strings.TrimSpace(t.Params["replicas"])
		n, err := 3, error(nil)
		switch {
		case arg == "current" || arg == "":
		case strings.HasPrefix(arg, "+") || strings.HasPrefix(arg, "-"):
			var d int
			d, err = strconv.Atoi(arg)
			n += d
		default:
			n, err = strconv.Atoi(arg)
		}
		if err != nil || n < 0 {
			return action.Result{}, fmt.Errorf("scale %s: invalid replica count %q", refName(first), t.Params["replicas"])
		}
		f.mu.Lock()
		if o := f.findLocked(first); o != nil {
			f.setCellLocked(kindID, o.Row.UID, "ready", render.Cell{Text: fmt.Sprintf("%d/%d", min(n, 3), n), Health: healthForReady(min(n, 3), n)})
		}
		f.mu.Unlock()
		return action.Result{Message: fmt.Sprintf("Scaled %s to %d replicas", refName(first), n)}, nil
	case ActionRestart:
		return action.Result{Message: fmt.Sprintf("Restarted %d %s", len(t.Refs), t.Kind.GVR.Resource)}, nil
	case ActionCopyYAML:
		y, err := f.YAML(first)
		if err != nil {
			return action.Result{}, err
		}
		return action.Result{Message: "YAML of " + refName(first) + " copied to the clipboard", Copy: y}, nil
	case ActionCopyName:
		return action.Result{Message: "Copied " + first.Name, Copy: first.Name}, nil
	case ActionShell:
		cmd := &FuncCommand{Fn: demoPause(fmt.Sprintf("vigie demo — this would open a shell in pod %s.", refName(first)))}
		return action.Result{Terminal: cmd, Then: func(_ context.Context, termErr error) (action.Result, error) {
			if termErr != nil {
				return action.Result{}, fmt.Errorf("shell in %s: %w", refName(first), termErr)
			}
			where := first.Name
			if c := t.Params["container"]; c != "" && c != "auto" {
				where += "/" + c
			}
			return action.Result{Message: "Shell session in " + where + " closed"}, nil
		}}, nil
	case ActionPortForward:
		pf, err := f.startPortForward(first, t.Params["localPort"], t.Params["remotePort"])
		if err != nil {
			return action.Result{}, err
		}
		return action.Result{Message: fmt.Sprintf("Forwarding %s:%d → %s:%d", pf.Address, pf.LocalPort, refName(first), pf.RemotePort)}, nil
	case ActionCopySecret:
		k := t.Params["key"]
		if k == "" || k == "auto" {
			f.mu.Lock()
			var keys []string
			if ds := f.dataLocked(); ds != nil {
				for name := range ds.Secrets[RefKey(resource.Secrets.ID(), first.Namespace, first.Name)] {
					keys = append(keys, name)
				}
			}
			f.mu.Unlock()
			if len(keys) != 1 {
				return action.Result{}, fmt.Errorf("copy secret %s: %d keys, choose one", refName(first), len(keys))
			}
			k = keys[0]
		}
		t.Params["key"] = k
		v, err := f.SecretValue(context.Background(), first, k)
		if err != nil {
			return action.Result{}, err
		}
		return action.Result{Message: "Copied " + t.Params["key"] + " of " + refName(first), Copy: v}, nil
	case ActionEditApply:
		return action.Result{Message: "Applied changes to " + refName(first)}, nil
	case ActionEdit:
		if t.Params["phase"] == "apply" {
			return action.Result{Message: "Applied changes to " + refName(first)}, nil
		}
		cmd := &FuncCommand{Fn: demoPause(fmt.Sprintf("vigie demo — this would open $EDITOR on %s.", refName(first)))}
		return action.Result{Terminal: cmd, Then: func(ctx context.Context, termErr error) (action.Result, error) {
			if termErr != nil {
				return action.Result{}, fmt.Errorf("edit %s: %w", refName(first), termErr)
			}
			nt := t
			nt.Params = map[string]string{"phase": "apply"}
			s, _ := f.Session()
			apply := p.Action
			if d, ok := f.descriptor(t.Kind, ActionEditApply); ok {
				apply = d
			}
			next := f.defaultPlan(apply, nt, s)
			if next.Confirm == action.ConfirmNone {
				next.Confirm = action.ConfirmYesNo
			}
			return action.Result{Next: &next}, nil
		}}, nil
	case ActionCordon:
		f.mu.Lock()
		for _, r := range t.Refs {
			if o := f.findLocked(r); o != nil {
				f.setCellLocked(kindID, o.Row.UID, "status", render.Cell{Text: "Ready,SchedulingDisabled", Health: render.HealthWarn})
			}
		}
		f.mu.Unlock()
		return action.Result{Message: fmt.Sprintf("Cordoned %d node(s)", len(t.Refs))}, nil
	case ActionUncordon:
		f.mu.Lock()
		for _, r := range t.Refs {
			if o := f.findLocked(r); o != nil {
				f.setCellLocked(kindID, o.Row.UID, "status", render.Cell{Text: "Ready", Health: render.HealthOK})
			}
		}
		f.mu.Unlock()
		return action.Result{Message: fmt.Sprintf("Uncordoned %d node(s)", len(t.Refs))}, nil
	case ActionDrain:
		return action.Result{Message: "Drained " + first.Name, Output: drainReport(first.Name)}, nil
	case ActionTrigger:
		f.mu.Lock()
		job := fmt.Sprintf("%s-manual-%s", first.Name, suffix(first.Name, len(f.executed), 5))
		row := render.Row{
			UID: types.UID("job-" + job), Namespace: first.Namespace, Name: job, ResourceVersion: "1",
			Created: f.now, Labels: map[string]string{"cronjob": first.Name},
			Cells: []render.Cell{render.Text(job), {Text: "0/1", Health: render.HealthWarn}, {Text: "Running", Health: render.HealthWarn}, render.Text("0s"), render.Text("")},
		}
		var owner types.UID
		if o := f.findLocked(first); o != nil {
			owner = o.Row.UID
		}
		l := f.listLocked(resource.Jobs.ID())
		l.Objects = append(l.Objects, &Object{Row: row, Owner: owner})
		f.notifyLocked(resource.Jobs.ID())
		f.mu.Unlock()
		return action.Result{Message: "Created job " + job}, nil
	case ActionArgoOpen:
		return action.Result{Message: "Opened " + first.Name + " in Argo CD (plugin demo)"}, nil
	}
	return action.Result{Message: p.Action.Title + " done"}, nil
}

// FuncCommand is an action.TerminalCommand running a Go function with the
// terminal handed over. Tests use it to simulate shells and editors.
type FuncCommand struct {
	Fn     func(stdin io.Reader, stdout io.Writer) error
	stdin  io.Reader
	stdout io.Writer
}

var _ action.TerminalCommand = (*FuncCommand)(nil)

// Run implements action.TerminalCommand.
func (c *FuncCommand) Run() error {
	if c.Fn == nil {
		return nil
	}
	return c.Fn(c.stdin, c.stdout)
}

// SetStdin implements action.TerminalCommand.
func (c *FuncCommand) SetStdin(r io.Reader) { c.stdin = r }

// SetStdout implements action.TerminalCommand.
func (c *FuncCommand) SetStdout(w io.Writer) { c.stdout = w }

// SetStderr implements action.TerminalCommand.
func (c *FuncCommand) SetStderr(io.Writer) {}

func demoPause(msg string) func(io.Reader, io.Writer) error {
	return func(in io.Reader, out io.Writer) error {
		if out != nil {
			_, _ = fmt.Fprintf(out, "\r\n%s\r\nPress Enter to return to vigie… ", msg)
		}
		if in != nil {
			_, _ = bufio.NewReader(in).ReadString('\n')
		}
		return nil
	}
}

func (f *Fake) descriptor(k resource.Kind, id string) (action.Descriptor, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.descriptorLocked(k, id)
}

// drainReport is the output of the demo drain (Result.Output).
func drainReport(node string) string {
	return "node/" + node + " cordoned\n" +
		"evicting pod payments/api-cd4dcnnpd-2wxh7\n" +
		"evicting pod payments/worker-ttkck2rkg-kghgf\n" +
		"evicting pod monitoring/grafana-6d4f8b7c9-x2lqp\n" +
		"skipping DaemonSet-managed pod kube-system/kube-proxy-7xk2p\n" +
		"pod/api-cd4dcnnpd-2wxh7 evicted (12s)\n" +
		"pod/worker-ttkck2rkg-kghgf evicted (3s)\n" +
		"pod/grafana-6d4f8b7c9-x2lqp evicted (5s)\n" +
		"node/" + node + " drained: 3 pods evicted, 1 skipped\n"
}
