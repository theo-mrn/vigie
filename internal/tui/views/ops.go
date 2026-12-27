package views

import (
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/audit"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/msgs"
)

// ---- Port-forwards ------------------------------------------------------------

// NewPortForwards returns the port-forwards view: eng.PortForwards() on
// the one-second tick, d/x stops the selected one.
func NewPortForwards(env *Env) *TableView {
	return newTableView(env, tableSpec{
		title:  "Port-forwards",
		empty:  "No port-forward · start one with p on a pod or service",
		onTick: true,
		load:   loadPortForwards,
		keys: func(v *TableView, msg tea.KeyPressMsg) (bool, tea.Cmd) {
			if !key.Matches(msg, v.env.Keys.Stop) {
				return false, nil
			}
			r, ok := v.table.Selected()
			if !ok {
				return true, nil
			}
			id := string(r.UID)
			if err := v.env.Engine.StopPortForward(id); err != nil {
				return true, msgs.Cmd(msgs.Toast{Level: 3, Text: err.Error()})
			}
			v.reload()
			return true, msgs.Cmd(msgs.Toast{Level: 1, Text: "Stopped port-forward to " + r.Name})
		},
		help: func(v *TableView) []key.Binding {
			if _, ok := v.table.Selected(); !ok {
				return nil
			}
			return []key.Binding{withDesc(v.env.Keys.Stop, "stop")}
		},
		selection: func(v *TableView, r render.Row) Selection {
			for _, pf := range v.env.Engine.PortForwards() {
				if pf.ID == string(r.UID) {
					return refSelection(pf.Target)
				}
			}
			return Selection{}
		},
	})
}

func loadPortForwards(v *TableView) tableData {
	now := v.env.Now()
	cols := []render.Column{
		col("local", "LOCAL", 15, 0), col("target", "TARGET", 20, 2), col("remote", "REMOTE", 6, 0),
		col("context", "CONTEXT", 8, 1), col("status", "STATUS", 8, 3), col("age", "AGE", 5, 0),
	}
	cols[2].Align, cols[5].Align = render.AlignRight, render.AlignRight
	pfs := v.env.Engine.PortForwards()
	rows := make([]render.Row, 0, len(pfs))
	active := 0
	for _, pf := range pfs {
		status, h := "active", render.HealthOK
		switch {
		case pf.Reconnecting:
			status, h = fmt.Sprintf("reconnecting (#%d)", pf.Reconnects+1), render.HealthWarn
			if pf.Err != "" {
				status += ": " + pf.Err
			}
		case pf.Err != "":
			status, h = "error: "+pf.Err, render.HealthBad
		case !pf.Active:
			status, h = "stopped", render.HealthUnknown
		default:
			active++
		}
		addr := pf.Address
		if addr == "" {
			addr = "127.0.0.1"
		}
		target := kindShort(pf.Target.Kind) + "/" + pf.Target.Name
		if pf.Target.Namespace != "" {
			target = pf.Target.Namespace + "/" + target
		}
		if pf.Profile != "" {
			target += " [" + pf.Profile + "]"
		}
		age := render.Cell{Text: render.FormatAge(pf.Started, now), Time: pf.Started}
		rows = append(rows, rowOf(pf.ID, "", target, h,
			render.Cell{Text: fmt.Sprintf("%s:%d", addr, pf.LocalPort), Attr: render.AttrCode},
			render.Text(target),
			render.Cell{Text: fmt.Sprint(pf.RemotePort)},
			render.Cell{Text: pf.Context, Attr: render.AttrMuted},
			render.Cell{Text: status, Health: h},
			age,
		))
	}
	right := ""
	if len(pfs) > 0 {
		right = v.env.Theme.S.Muted.Render(fmt.Sprintf("%d active", active))
	}
	return tableData{cols: cols, rows: rows, right: right}
}

// kindShort is "po", "svc"… for a kind ID ("pods", "services").
func kindShort(id string) string {
	switch id {
	case resource.Pods.ID():
		return "po"
	case resource.Services.ID():
		return "svc"
	case resource.Deployments.ID():
		return "deploy"
	case resource.StatefulSets.ID():
		return "sts"
	case resource.DaemonSets.ID():
		return "ds"
	case resource.ServiceAccounts.ID():
		return "sa"
	case resource.Secrets.ID():
		return "secret"
	case resource.Namespaces.ID():
		return "ns"
	case resource.RoleBindings.ID():
		return "rb"
	case resource.ClusterRoleBindings.ID():
		return "crb"
	case resource.Roles.ID():
		return "role"
	case resource.ClusterRoles.ID():
		return "clusterrole"
	case resource.Nodes.ID():
		return "node"
	case resource.Jobs.ID():
		return "job"
	case resource.CronJobs.ID():
		return "cj"
	case resource.HorizontalPodAutoscalers.ID():
		return "hpa"
	case resource.PodDisruptionBudgets.ID():
		return "pdb"
	case resource.ReplicaSets.ID():
		return "rs"
	case resource.PersistentVolumeClaims.ID():
		return "pvc"
	case resource.Ingresses.ID():
		return "ing"
	case resource.ValidatingWebhookConfigurations.ID():
		return "vwc"
	case resource.MutatingWebhookConfigurations.ID():
		return "mwc"
	case resource.ValidatingAdmissionPolicies.ID():
		return "vap"
	case resource.ValidatingAdmissionPolicyBindings.ID():
		return "vapb"
	case resource.EndpointSlices.ID():
		return "eps"
	case resource.GatewayKindID:
		return "gw"
	case resource.HTTPRouteKindID:
		return "httproute"
	case resource.GRPCRouteKindID:
		return "grpcroute"
	}
	if i := strings.IndexByte(id, '.'); i > 0 {
		id = id[:i]
	}
	return id
}

// ---- Audit log ------------------------------------------------------------------

const auditRecent = 500

// NewAuditView returns the audit view: the last 500 entries of the audit
// log, most recent first. rd may be nil (no audit log configured).
func NewAuditView(env *Env, rd audit.Reader) *TableView {
	return newTableView(env, tableSpec{
		title: "Audit log",
		empty: "No audited action yet",
		load: func(v *TableView) tableData {
			return loadAudit(v, rd)
		},
		keys: func(v *TableView, msg tea.KeyPressMsg) (bool, tea.Cmd) {
			if msg.String() == "r" {
				v.reload()
				return true, nil
			}
			return false, nil
		},
		help: func(*TableView) []key.Binding {
			return []key.Binding{key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "reload"))}
		},
	})
}

func loadAudit(v *TableView, rd audit.Reader) tableData {
	cols := []render.Column{
		col("time", "TIME", 8, 0), col("context", "CONTEXT", 8, 1), col("action", "ACTION", 14, 2),
		col("targets", "TARGETS", 16, 3), col("result", "RESULT", 7, 2),
	}
	if rd == nil {
		return tableData{cols: cols, empty: "No audit log in this session · write actions are not recorded"}
	}
	entries, err := rd.Recent(auditRecent)
	if err != nil {
		return tableData{cols: cols, err: fmt.Errorf("cannot read the audit log: %w", err)}
	}
	now := v.env.Now()
	rows := make([]render.Row, 0, len(entries))
	// Recent returns the newest first.
	for i, e := range entries {
		h := render.HealthOK
		result := string(e.Result)
		switch e.Result {
		case audit.ResultError:
			h = render.HealthBad
			if e.Error != "" {
				result += ": " + e.Error
			}
		case audit.ResultBlocked:
			h = render.HealthWarn
			if e.Error != "" {
				result += ": " + e.Error
			}
		case audit.ResultCancelled:
			h = render.HealthUnknown
		}
		targets := make([]string, 0, len(e.Targets))
		for _, t := range e.Targets {
			n := kindShort(t.Kind) + "/" + t.Name
			if t.Namespace != "" {
				n = t.Namespace + "/" + n
			}
			targets = append(targets, n)
		}
		act := e.Title
		if act == "" {
			act = e.ActionID
		}
		ts := render.Cell{Text: e.Time.In(now.Location()).Format("15:04:05"), Attr: render.AttrMuted}
		if now.Sub(e.Time) > 20*time.Hour {
			ts.Text = e.Time.In(now.Location()).Format("Jan 02")
		}
		rows = append(rows, rowOf(fmt.Sprintf("%d", i), "", act, h,
			ts,
			render.Text(e.Context),
			render.Text(act),
			render.Text(strings.Join(targets, ", ")),
			render.Cell{Text: result, Health: h},
		))
	}
	right := ""
	if len(entries) > 0 {
		right = v.env.Theme.S.Muted.Render(fmt.Sprintf("last %d", len(entries)))
	}
	return tableData{cols: cols, rows: rows, right: right}
}
