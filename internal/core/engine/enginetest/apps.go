package enginetest

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	"github.com/theo-mrn/vigie/internal/core/apps"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// SetApps replaces what Apps returns (nil: derived from the rows).
func (f *Fake) SetApps(rep *engine.AppsReport) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.appsReport = rep
}

// Apps implements engine.Engine: the workload rows of the dataset with
// their pods and problems, and made-up links and history for the payments
// namespace.
func (f *Fake) Apps(namespace string) engine.AppsReport {
	pr := f.Problems(namespace)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.appsReport != nil {
		return *f.appsReport
	}
	rep := engine.AppsReport{SessionID: f.sessionID, Namespace: namespace, Synced: true}
	ds := f.dataLocked()
	if ds == nil {
		return rep
	}
	inScope := func(ns string) bool { return namespace == engine.AllNamespaces || ns == namespace }
	for _, k := range []resource.Kind{resource.Deployments, resource.StatefulSets, resource.DaemonSets} {
		l := ds.Lists[k.ID()]
		if l == nil {
			continue
		}
		for _, o := range l.Objects {
			if !inScope(o.Row.Namespace) {
				continue
			}
			a := apps.App{Ref: o.Row.Ref(k), Created: o.Row.Created}
			for _, c := range o.Row.Cells {
				if _, err := fmt.Sscanf(c.Text, "%d/%d", &a.Ready, &a.Desired); err == nil {
					break
				}
			}
			f.appPodsLocked(ds, &a, o, pr.Problems)
			rep.Apps = append(rep.Apps, a)
		}
	}
	slices.SortStableFunc(rep.Apps, func(x, y apps.App) int {
		return cmp.Or(cmp.Compare(y.Severity(), x.Severity()), cmp.Compare(x.Ref.Namespace, y.Ref.Namespace), cmp.Compare(x.Ref.Name, y.Ref.Name))
	})
	if l := ds.Lists[resource.Services.ID()]; l != nil {
		for _, o := range l.Objects {
			if !inScope(o.Row.Namespace) {
				continue
			}
			s := apps.Service{Ref: o.Row.Ref(resource.Services), Type: "ClusterIP"}
			if i := slices.IndexFunc(rep.Apps, func(a apps.App) bool {
				return a.Ref.Name == o.Row.Name && a.Ref.Namespace == o.Row.Namespace
			}); i >= 0 {
				s.Apps = []int{i}
			}
			rep.Services = append(rep.Services, s)
		}
	}
	rep.Observed = []apps.Period{{From: f.now.Add(-50 * time.Minute), To: f.now}}
	f.paymentsStory(&rep)
	return rep
}

func (f *Fake) appPodsLocked(ds *Dataset, a *apps.App, o *Object, ps []problems.Problem) {
	for i := range ps {
		p := &ps[i]
		if (p.Owner != nil && p.Owner.UID == a.Ref.UID) || p.Ref.UID == a.Ref.UID {
			if a.Problem == nil || p.Severity > a.Problem.Severity {
				a.Problem = p
			}
			a.Spans = []apps.Span{{From: p.Since, Severity: p.Severity, Status: p.Status}}
		}
	}
	l := ds.Lists[resource.Pods.ID()]
	if l == nil {
		return
	}
	for _, po := range l.Objects {
		if po.Owner == "" || po.Owner != o.Row.UID {
			continue
		}
		p := apps.Pod{Ref: po.Row.Ref(resource.Pods), Ready: po.Row.Health == render.HealthOK}
		for i := range ps {
			if ps[i].Ref.UID == po.Row.UID {
				p.Severity, p.Status = ps[i].Severity, ps[i].Status
			}
		}
		a.Pods = append(a.Pods, p)
	}
	slices.SortStableFunc(a.Pods, func(x, y apps.Pod) int { return cmp.Compare(y.Severity, x.Severity) })
}

// paymentsStory links the payments applications and gives them a past.
func (f *Fake) paymentsStory(rep *engine.AppsReport) {
	const ns = "payments"
	svc := func(name string) int {
		return slices.IndexFunc(rep.Services, func(s apps.Service) bool { return s.Ref.Namespace == ns && s.Ref.Name == name })
	}
	ago := func(d time.Duration) time.Time { return f.now.Add(-d) }
	if i := svc("api"); i >= 0 {
		rep.Entries = append(rep.Entries, apps.Entry{
			Ref:   resource.Ref{Kind: resource.Ingresses.ID(), Namespace: ns, Name: "api"},
			Hosts: []string{"api.example.com"}, Services: []int{i},
		})
	}
	use := func(k resource.Kind, name string) apps.Link {
		return apps.Link{Ref: resource.Ref{Kind: k.ID(), Namespace: ns, Name: name}, Via: "env"}
	}
	for i := range rep.Apps {
		a := &rep.Apps[i]
		if a.Ref.Namespace != ns {
			continue
		}
		call := func(name string) {
			if j := svc(name); j >= 0 {
				a.Uses = append(a.Uses, apps.Link{Ref: rep.Services[j].Ref, Guessed: true, Via: "DB_HOST"})
			}
		}
		switch a.Ref.Name {
		case "api":
			a.Uses = []apps.Link{use(resource.Secrets, "db-credentials"), use(resource.ConfigMaps, "api-config")}
			call("ledger")
			call("postgres")
			a.Marks = []apps.Mark{
				{At: ago(42 * time.Minute), Kind: apps.MarkRollout, Text: "Revision 8 rolled out", Detail: "image api:1.14.1 to api:1.14.2"},
				{At: ago(38 * time.Minute), Kind: apps.MarkWarning, Text: "BackOff", Detail: "Back-off restarting failed container api (×37)"},
				{At: ago(40 * time.Second), Kind: apps.MarkRestart, Text: deployPodName("api", 1) + " restarted", Detail: "api: Error (exit 2)"},
			}
			if a.Problem != nil {
				a.Spans = []apps.Span{{From: ago(39 * time.Minute), Severity: a.Problem.Severity, Status: a.Problem.Status}}
			}
		case "worker":
			call("api")
			a.Marks = []apps.Mark{{At: ago(55 * time.Minute), Kind: apps.MarkRollout, Text: "Revision 4 rolled out", Detail: "image worker:2.2.9 to worker:2.3.0"}}
			a.Spans = []apps.Span{{From: ago(30 * time.Minute), To: ago(26 * time.Minute), Severity: problems.Warning, Status: "NotReady"}}
		case "ledger":
			call("postgres")
			if a.Problem != nil {
				a.Spans = []apps.Span{{From: ago(9 * time.Minute), Severity: a.Problem.Severity, Status: a.Problem.Status}}
			}
		}
	}
}
