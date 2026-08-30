package enginetest

import (
	"k8s.io/apimachinery/pkg/types"

	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

var genStatuses = []struct {
	text string
	h    render.Health
}{
	{"Running", render.HealthOK}, {"Running", render.HealthOK}, {"Running", render.HealthOK},
	{"Running", render.HealthOK}, {"Running", render.HealthOK}, {"Running", render.HealthOK},
	{"Pending", render.HealthWarn}, {"ContainerCreating", render.HealthWarn},
	{"CrashLoopBackOff", render.HealthBad}, {"Completed", render.HealthDone}, {"Error", render.HealthBad},
}

// GeneratePods returns n deterministic pod rows spread over 20 namespaces,
// created before now. Used by performance tests and benchmarks.
func GeneratePods(n int, now time.Time) []render.Row {
	rows := make([]render.Row, n)
	apps := []string{"api", "worker", "web", "cart", "search", "ledger", "auth", "billing", "gateway", "notifier"}
	for i := range rows {
		ns := fmt.Sprintf("team-%02d", i%20)
		app := apps[(i/20)%len(apps)]
		name := fmt.Sprintf("%s-%s-%s", app, suffix(app+ns, 0, 9), suffix(ns, i, 5))
		st := genStatuses[i%len(genStatuses)]
		ready, total := 1, 1
		if st.h != render.HealthOK {
			ready = 0
		}
		restarts := fmt.Sprintf("%d", (i*7)%13)
		age := time.Duration(i%5000)*time.Minute + time.Duration(i%60)*time.Second
		rows[i] = render.Row{
			UID: uidFor("gen", ns, name), Namespace: ns, Name: name, ResourceVersion: "1",
			Created: now.Add(-age), Labels: map[string]string{"app": app, "team": ns}, Health: st.h,
			Cells: []render.Cell{
				render.Text(name),
				{Text: fmt.Sprintf("%d/%d", ready, total), Health: healthForReady(ready, total)},
				{Text: st.text, Health: st.h},
				render.Text(restarts),
				{Text: podIP(name), Attr: render.AttrCode},
				{Text: fmt.Sprintf("node-%03d", i%120), Attr: render.AttrMuted},
				{Pending: i%3 == 0, Text: "0"},
				render.Text(""),
			},
		}
	}
	return rows
}

// NewLarge returns a single-context fake holding n generated pods.
func NewLarge(n int, now time.Time) *Fake {
	f := New(WithoutSeed(), WithNow(now))
	ds := f.Data("test")
	ds.Namespaces = make([]string, 20)
	for i := range ds.Namespaces {
		ds.Namespaces[i] = fmt.Sprintf("team-%02d", i)
	}
	ds.Actions = DefaultActions()
	f.SetRows(resource.Pods.ID(), PodColumns(), GeneratePods(n, now))
	return f
}

// StartChurn mutates the active context every interval until ctx is done,
// so a demo looks alive: restart counters move, pods are replaced. It is
// deterministic for a given seed.
func (f *Fake) StartChurn(ctx context.Context, interval time.Duration, seed uint64) {
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)) //nolint:gosec // demo data, not security
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		tick := 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				tick++
				f.churn(r, tick)
			}
		}
	}()
}

func (f *Fake) churn(r *rand.Rand, tick int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ds := f.dataLocked()
	if ds == nil {
		return
	}
	l := ds.Lists[resource.Pods.ID()]
	if l == nil || len(l.Objects) == 0 {
		return
	}
	// Bump the restart counter of crash-looping pods.
	for _, o := range l.Objects {
		if len(o.Row.Cells) > 3 && o.Row.Cells[2].Text == "CrashLoopBackOff" {
			n := 0
			_, _ = fmt.Sscanf(o.Row.Cells[3].Text, "%d", &n)
			ago := time.Duration(r.IntN(50)+5) * time.Second
			f.setCellLocked(resource.Pods.ID(), o.Row.UID, "restarts", render.Cell{
				Text: fmt.Sprintf("%d (%ds ago)", n+1, int(ago.Seconds())), Health: render.HealthWarn,
				Time: f.now.Add(-ago), Template: fmt.Sprintf("%d (%s ago)", n+1, render.AgePlaceholder),
			})
		}
	}
	// Every few ticks, resolve a pending async cell.
	if tick%2 == 0 {
		vulns := slices.IndexFunc(l.Columns, func(c render.Column) bool { return c.ID == "trivy.vulns" })
		for _, o := range l.Objects {
			if vulns < 0 || len(o.Row.Cells) <= vulns || !o.Row.Cells[vulns].Pending {
				continue
			}
			f.setCellLocked(resource.Pods.ID(), o.Row.UID, "trivy.vulns", render.Cell{Text: fmt.Sprintf("H%d", r.IntN(4))})
			break
		}
	}
	f.advanceMetricsLocked(ds)
	f.notifyLocked(resource.Pods.ID())
	f.notifyLocked(resource.Deployments.ID())
}

// UID converts a string to an object UID, for tests of packages that must
// not import apimachinery (the TUI).
func UID(s string) types.UID { return types.UID(s) }
