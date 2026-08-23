// Package builtin holds the plugins shipped inside Vigie. They are real
// plugins: built with the public SDK, they speak the plugin protocol to the
// host through in-process pipes (host.InProcessLauncher) and their
// contributions carry the Source "plugin:<name>" (dogfooding,
// ARCHITECTURE.md §9.1). They are granted their manifest's permissions.
package builtin

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/theo-mrn/vigie/internal/core/plugin"
	"github.com/theo-mrn/vigie/pkg/sdk"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
)

// PodsName is the name of the built-in pods plugin.
const PodsName = "vigie-pods"

// Contribution IDs of the pods plugin.
const (
	LastRestartColumn = "pods.last-restart"
	RestartsRule      = "pods.restarts"
	// RestartThreshold: more restarts than this raise a finding.
	RestartThreshold = 5
	// recentRestart marks a restart as recent (warn health).
	recentRestart = time.Hour
)

//go:embed vigie-pods.yaml
var podsManifest []byte

// Plugins returns the built-in plugins.
func Plugins() ([]plugin.Builtin, error) {
	m, err := manifest.Parse(podsManifest)
	if err != nil {
		return nil, fmt.Errorf("built-in plugin %s: %w", PodsName, err)
	}
	return []plugin.Builtin{{Manifest: m, Serve: servePods}}, nil
}

// servePods serves one launch of the pods plugin: a fresh sdk.Plugin per
// launch (a Plugin serves one connection at a time), logging to the stderr
// pipe the host captures like a real process's.
func servePods(ctx context.Context, rwc io.ReadWriteCloser, stderr io.Writer) error {
	log := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	return NewPodsPlugin(log).ServeConn(ctx, rwc)
}

// NewPodsPlugin builds the pods plugin.
func NewPodsPlugin(log *slog.Logger) *sdk.Plugin {
	p := sdk.New(PodsName, sdk.WithVersion("1.0.0"), sdk.WithLogger(log))
	// Health depends on the age of the restart: recompute now and then.
	p.Column(LastRestartColumn, lastRestartColumn, sdk.MaxAge(5*time.Minute))
	p.Rule(RestartsRule, restartsRule)
	return p
}

type podStatus struct {
	Status struct {
		ContainerStatuses     []containerStatus `json:"containerStatuses"`
		InitContainerStatuses []containerStatus `json:"initContainerStatuses"`
	} `json:"status"`
}

type containerStatus struct {
	Name         string `json:"name"`
	RestartCount int    `json:"restartCount"`
	LastState    struct {
		Terminated *struct {
			FinishedAt time.Time `json:"finishedAt"`
			Reason     string    `json:"reason"`
		} `json:"terminated"`
	} `json:"lastState"`
}

func statuses(o sdk.Object) ([]containerStatus, error) {
	var p podStatus
	if err := o.Decode(&p); err != nil {
		return nil, err
	}
	return append(p.Status.InitContainerStatuses, p.Status.ContainerStatuses...), nil
}

// lastRestartColumn shows when a container of the pod last terminated
// (time-relative: Vigie re-renders the age), "-" when none ever restarted.
func lastRestartColumn(ctx sdk.Context, objs []sdk.Object) (map[string]sdk.Cell, error) {
	out := make(map[string]sdk.Cell, len(objs))
	now := time.Now()
	for _, o := range objs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cs, err := statuses(o)
		if err != nil {
			out[o.UID] = sdk.Cell{Text: "?", Attrs: []sdk.Attr{sdk.Muted}}
			continue
		}
		var last time.Time
		reason := ""
		for _, c := range cs {
			if t := c.LastState.Terminated; t != nil && t.FinishedAt.After(last) {
				last, reason = t.FinishedAt, t.Reason
			}
		}
		if last.IsZero() {
			out[o.UID] = sdk.Cell{Text: "-", Attrs: []sdk.Attr{sdk.Muted}}
			continue
		}
		c := sdk.Cell{Text: last.UTC().Format(time.RFC3339), Time: last, Template: "{age} ago"}
		if reason != "" {
			c.Template = "{age} ago (" + reason + ")"
		}
		if now.Sub(last) < recentRestart {
			c.Health = sdk.HealthWarn
		}
		out[o.UID] = c
	}
	return out, nil
}

// restartsRule flags containers that restarted more than RestartThreshold
// times.
func restartsRule(ctx sdk.Context, objs []sdk.Object) ([]sdk.Finding, error) {
	var out []sdk.Finding
	for _, o := range objs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cs, err := statuses(o)
		if err != nil {
			continue
		}
		for _, c := range cs {
			if c.RestartCount <= RestartThreshold {
				continue
			}
			out = append(out, sdk.Finding{
				Severity: sdk.SeverityLow,
				Target:   o.Ref(),
				Title:    fmt.Sprintf("container %s restarted %d times", c.Name, c.RestartCount),
				Detail:   "A container that keeps restarting is often crash-looping, OOM-killed or failing its probes. Check its logs (previous instance) and events.",
			})
		}
	}
	return out, nil
}
