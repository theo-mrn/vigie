package enginetest

import (
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// problemKinds are the kinds whose unhealthy rows the fake reports as
// problems, with the column holding the status text.
var problemKinds = []struct {
	id, statusCol string
}{
	{resource.Nodes.ID(), "status"},
	{resource.Deployments.ID(), "ready"},
	{resource.StatefulSets.ID(), "ready"},
	{resource.DaemonSets.ID(), "ready"},
	{resource.Jobs.ID(), "status"},
	{resource.Pods.ID(), "status"},
	{resource.PersistentVolumeClaims.ID(), "status"},
	{problems.ArgoApplications, "health"},
}

// Problems implements engine.Engine: the unhealthy rows (Bad: critical,
// Warn: warning) of the dataset, with their latest warning event as the
// message. Like the real engine, a workload is left out when one of its
// pods is reported.
func (f *Fake) Problems(namespace string) engine.ProblemReport {
	f.mu.Lock()
	defer f.mu.Unlock()
	rep := engine.ProblemReport{SessionID: f.sessionID, Namespace: namespace, Synced: true}
	ds := f.dataLocked()
	if ds == nil {
		return rep
	}
	// owners maps object UIDs to their ref, to resolve pod → workload (a
	// pod's owner in the seed is its workload or its ReplicaSet).
	owners := map[types.UID]resource.Ref{}
	for id, l := range ds.Lists {
		for _, o := range l.Objects {
			owners[o.Row.UID] = resource.Ref{Kind: id, Namespace: o.Row.Namespace, Name: o.Row.Name, UID: o.Row.UID}
		}
	}
	top := func(uid types.UID) *resource.Ref {
		r, ok := owners[uid]
		for ok && r.Kind == resource.ReplicaSets.ID() {
			up, found := f.ownerOfLocked(ds, r)
			if !found {
				break
			}
			r = up
		}
		if !ok {
			return nil
		}
		return &r
	}
	if ds.Problems != nil {
		var out []problems.Problem
		for _, p := range ds.Problems {
			if p.Ref.Namespace == "" || namespace == engine.AllNamespaces || p.Ref.Namespace == namespace {
				out = append(out, p)
			}
		}
		slices.SortFunc(out, problems.Compare)
		rep.Problems, rep.Summary = out, problems.Summarize(out)
		return rep
	}
	withPods := map[types.UID]bool{}
	var out []problems.Problem
	for _, pk := range problemKinds {
		l := ds.Lists[pk.id]
		if l == nil {
			continue
		}
		if l.Forbidden {
			rep.Unreadable = append(rep.Unreadable, pk.id)
			continue
		}
		col := slices.IndexFunc(l.Columns, func(c render.Column) bool { return c.ID == pk.statusCol })
		for _, o := range l.Objects {
			r := o.Row
			if r.Health != render.HealthBad && r.Health != render.HealthWarn {
				continue
			}
			if pk.id != resource.Nodes.ID() && namespace != engine.AllNamespaces && r.Namespace != namespace {
				continue
			}
			p := problems.Problem{
				Ref:      resource.Ref{Kind: pk.id, Namespace: r.Namespace, Name: r.Name, UID: r.UID},
				Severity: problems.Warning, Since: r.Created,
			}
			if r.Health == render.HealthBad {
				p.Severity = problems.Critical
			}
			if col >= 0 && col < len(r.Cells) {
				p.Status = r.Cells[col].Text
			}
			p.Message = lastWarning(o.Events)
			if pk.id == resource.Pods.ID() && o.Owner != "" {
				p.Owner = top(o.Owner)
				if p.Owner != nil {
					withPods[p.Owner.UID] = true
				}
			}
			out = append(out, p)
		}
	}
	out = slices.DeleteFunc(out, func(p problems.Problem) bool { return withPods[p.Ref.UID] })
	slices.SortFunc(out, problems.Compare)
	rep.Problems = out
	rep.Summary = problems.Summarize(out)
	return rep
}

// ownerOfLocked returns the owner of an object of the dataset.
func (f *Fake) ownerOfLocked(ds *Dataset, r resource.Ref) (resource.Ref, bool) {
	l := ds.Lists[r.Kind]
	if l == nil {
		return resource.Ref{}, false
	}
	for _, o := range l.Objects {
		if o.Row.UID != r.UID || o.Owner == "" {
			continue
		}
		for id, ol := range ds.Lists {
			for _, oo := range ol.Objects {
				if oo.Row.UID == o.Owner {
					return resource.Ref{Kind: id, Namespace: oo.Row.Namespace, Name: oo.Row.Name, UID: oo.Row.UID}, true
				}
			}
		}
	}
	return resource.Ref{}, false
}

// lastWarning is "Reason: message" of the most recent warning event row.
func lastWarning(events []render.Row) string {
	var best *render.Row
	for i := range events {
		e := &events[i]
		if len(e.Cells) < 5 || e.Cells[1].Text != "Warning" {
			continue
		}
		if best == nil || e.Created.After(best.Created) {
			best = e
		}
	}
	if best == nil {
		return ""
	}
	return strings.TrimSpace(best.Cells[2].Text + ": " + best.Cells[4].Text)
}

// Count implements engine.Engine: the fake cache holds every kind it has
// data for (unsynced, forbidden or failing lists have no count).
func (f *Fake) Count(k resource.Kind, namespace string) (int, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ds := f.dataLocked()
	if ds == nil {
		return 0, false
	}
	l := ds.Lists[k.ID()]
	if l == nil || l.Forbidden || l.Err != nil || l.Unsynced {
		return 0, false
	}
	n := 0
	for _, o := range l.Objects {
		if k.Namespaced && namespace != engine.AllNamespaces && o.Row.Namespace != namespace {
			continue
		}
		n++
	}
	return n, true
}
