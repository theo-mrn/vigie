package main

import (
	"time"

	"github.com/theo-mrn/vigie/pkg/sdk"
)

// newPlugin builds the plugin; main serves it, tests drive it with sdktest.
func newPlugin() *sdk.Plugin {
	p := sdk.New("argo-sync", sdk.WithVersion("0.1.0"))
	p.Column("argo.sync", syncColumn)
	return p
}

// syncColumn renders "Synced/Healthy (3m)": the sync status, the health
// when it is not Healthy, and the age of the last sync operation as a
// time-relative cell that Vigie keeps up to date without calling us again.
func syncColumn(ctx sdk.Context, apps []sdk.Object) (map[string]sdk.Cell, error) {
	out := make(map[string]sdk.Cell, len(apps))
	for _, app := range apps {
		if err := ctx.Err(); err != nil {
			return nil, err // Vigie gave up: stop early
		}
		out[app.UID] = cellFor(app)
	}
	return out, nil
}

func cellFor(app sdk.Object) sdk.Cell {
	sync := app.Field("status.sync.status")
	health := app.Field("status.health.status")
	if sync == "" {
		sync = "Unknown"
	}
	text := sync
	if health != "" && health != "Healthy" {
		text += "/" + health
	}
	c := sdk.Cell{Text: text, Health: healthOf(sync, health)}
	if sync == "OutOfSync" {
		c.Attrs = []sdk.Attr{sdk.Emphasis}
	}
	if finished, err := time.Parse(time.RFC3339, app.Field("status.operationState.finishedAt")); err == nil {
		c.Time = finished
		c.Template = text + " ({age})"
	}
	return c
}

func healthOf(sync, health string) sdk.Health {
	switch {
	case health == "Degraded" || health == "Missing":
		return sdk.HealthBad
	case health == "Suspended":
		return sdk.HealthDone
	case sync == "OutOfSync" || health == "Progressing":
		return sdk.HealthWarn
	case sync == "Synced" && health == "Healthy":
		return sdk.HealthOK
	default:
		return sdk.HealthUnknown
	}
}
