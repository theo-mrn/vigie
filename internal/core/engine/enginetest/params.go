package enginetest

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/render"
)

// ParamsFunc replaces the default parameter resolver.
type ParamsFunc func(ctx context.Context, d action.Descriptor, t action.Target) ([]action.Param, error)

// SetParamsFunc replaces how ActionParams resolves parameters.
func (f *Fake) SetParamsFunc(fn ParamsFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paramsFn = fn
}

// SetParamsDelay makes ActionParams wait, like a resolver reading the API
// server (the UI shows a spinner meanwhile).
func (f *Fake) SetParamsDelay(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paramsDelay = d
}

// ActionParams implements engine.Engine like the built-in ParamResolvers:
// scale defaults to the current replica count, the Secret copy picks among
// the keys, the shell among the containers and the port-forward among the
// container ports. Unknown actions return their static parameters.
func (f *Fake) ActionParams(ctx context.Context, actionID string, t action.Target) ([]action.Param, error) {
	f.mu.Lock()
	d, ok := f.descriptorLocked(t.Kind, actionID)
	fn, delay := f.paramsFn, f.paramsDelay
	f.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("enginetest: unknown action %q", actionID)
	}
	params := slices.Clone(d.Params)
	if delay > 0 {
		select {
		case <-ctx.Done():
			return params, fmt.Errorf("resolve %s parameters: %w", actionID, ctx.Err())
		case <-time.After(delay):
		}
	}
	if fn != nil {
		return fn(ctx, d, t)
	}
	if len(t.Refs) == 0 || len(params) == 0 {
		return params, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ref := t.Refs[0]
	o := f.findLocked(ref)
	if o == nil {
		return params, fmt.Errorf("resolve %s parameters: %s not found", actionID, refName(ref))
	}
	switch actionID {
	case ActionScale:
		if n := desiredReplicas(o.Row); n != "" {
			params[0].Default = n
			params[0].Prompt = "Replicas (number, +N, -N; currently " + n + ")"
		}
	case ActionCopySecret:
		var keys []string
		for _, sec := range o.Details.Sections {
			for _, fl := range sec.Fields {
				if fl.SecretKey {
					keys = append(keys, fl.Key)
				}
			}
		}
		if len(keys) > 0 {
			params[0].Prompt, params[0].Choices, params[0].Default = "Key", keys, keys[0]
			if k := t.Params["key"]; slices.Contains(keys, k) {
				params[0].Default = k
			}
		}
	case ActionShell:
		names := appContainers(o)
		if len(names) > 0 {
			params[0].Prompt, params[0].Choices, params[0].Default = "Container", names, names[0]
		}
	case ActionPortForward:
		var ports []string
		for _, c := range o.Containers {
			if len(c.Cells) > 6 {
				for _, p := range strings.Split(c.Cells[6].Text, ",") {
					if p, _, _ = strings.Cut(strings.TrimSpace(p), "/"); p != "" && !slices.Contains(ports, p) {
						ports = append(ports, p)
					}
				}
			}
		}
		if len(ports) > 0 {
			params[0].Prompt, params[0].Choices, params[0].Default = "Remote port", ports, ports[0]
		}
	}
	return params, nil
}

// desiredReplicas reads the desired count of a workload row ("2/3" → "3").
func desiredReplicas(r render.Row) string {
	for _, c := range r.Cells {
		if _, total, ok := strings.Cut(c.Text, "/"); ok && total != "" && strings.Trim(total, "0123456789") == "" {
			return total
		}
	}
	return ""
}

// appContainers lists the regular containers of a pod (no init containers).
func appContainers(o *Object) []string {
	var out []string
	for _, c := range o.Containers {
		if len(c.Cells) > 1 && c.Cells[1].Text == "init" {
			continue
		}
		out = append(out, c.Name)
	}
	return out
}
