package views

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/types"

	tea "charm.land/bubbletea/v2"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
)

// ViewProblems is the ID of the problems view: what is failing in the
// namespace, across kinds. It is a root view, like a kind list.
const ViewProblems = "problems"

// NewProblemsView returns the problems view of the current namespace: a
// list whose rows are of different kinds (pods, workloads, nodes…), with
// the detail panel of the selected object (logs, events, YAML), refreshed
// every second from the engine cache.
func NewProblemsView(env *Env) *ListView {
	return newList(env, &problemsSource{env: env}, "Problems")
}

// IsProblemsView reports whether v is the problems view.
func IsProblemsView(v View) bool {
	lv, ok := v.(*ListView)
	if !ok {
		return false
	}
	_, ok = lv.src.(*problemsSource)
	return ok
}

// problemsSource feeds the problems view. It follows the current
// namespace (env.Namespace) at each load.
type problemsSource struct {
	env   *Env
	kinds map[types.UID]resource.Kind
	last  engine.ProblemReport
}

func (s *problemsSource) polled() {}

func (s *problemsSource) subscribe(engine.Engine) (<-chan engine.Change, func()) {
	return nil, func() {}
}

func (s *problemsSource) crumb() string       { return "Problems" }
func (s *problemsSource) kind() resource.Kind { return resource.Kind{} }
func (s *problemsSource) allNamespaces() bool { return s.env.Namespace == engine.AllNamespaces }

func (s *problemsSource) rowKind(_ engine.Engine, r render.Row) (resource.Kind, bool) {
	k, ok := s.kinds[r.UID]
	return k, ok
}

// problemColumns: the severity is the row glyph (✗ critical, ◐ warning)
// and the status color, so the reason, the most useful text, keeps room.
// SEVERITY is a wide column (and a field of the Summary of objects
// without details).
var problemColumns = []render.Column{
	{ID: "kind", Title: "KIND", MinWidth: 5},
	{ID: "name", Title: "NAME", MinWidth: 14, Flex: 3},
	{ID: "status", Title: "STATUS", MinWidth: 12, Flex: 2},
	{ID: "reason", Title: "REASON", MinWidth: 16, Flex: 5},
	{ID: "since", Title: "SINCE", MinWidth: 5, Align: render.AlignRight, Type: render.ColumnAge},
	{ID: "owner", Title: "OWNER", MinWidth: 10, Flex: 2, Wide: true},
	{ID: "severity", Title: "SEVERITY", MinWidth: 8, Wide: true},
}

func (s *problemsSource) load(e engine.Engine) engine.Snapshot {
	rep := e.Problems(s.env.Namespace)
	s.last = rep
	s.kinds = make(map[types.UID]resource.Kind, len(rep.Problems))
	rows := make([]render.Row, 0, len(rep.Problems))
	for i := range rep.Problems {
		p := &rep.Problems[i]
		k, ok := e.LookupKind(p.Ref.Kind)
		if !ok {
			continue // a kind this session does not serve
		}
		uid := p.Ref.UID
		if uid == "" {
			uid = types.UID(p.Ref.String())
		}
		s.kinds[uid] = k
		h := render.HealthWarn
		if p.Severity == problems.Critical {
			h = render.HealthBad
		}
		owner := ""
		if p.Owner != nil {
			owner = kindShort(p.Owner.Kind) + "/" + p.Owner.Name
		}
		since := render.Cell{}
		if p.Since.IsZero() {
			since.Text = "-" // a plugin may not know
		}
		rows = append(rows, render.Row{
			UID: uid, Namespace: p.Ref.Namespace, Name: p.Ref.Name,
			// The detail panel reloads when the object or its problem changes.
			ResourceVersion: p.ResourceVersion + "|" + p.Status + "|" + p.Message,
			Created:         p.Since,
			Health:          h,
			Cells: []render.Cell{
				{Text: kindLabel(k), Attr: render.AttrMuted},
				{Text: p.Ref.Name, Attr: render.AttrEmphasis},
				{Text: textutil.Clean(p.Status), Health: h},
				problemReason(s.env, p),
				since,
				{Text: owner, Attr: render.AttrMuted},
				severityLabel(p.Severity),
			},
		})
	}
	// Synced stays true so the rows found so far show while some lists
	// load; the title and the empty text say it is still checking.
	return engine.Snapshot{
		SessionID: rep.SessionID, Namespace: s.env.Namespace,
		Columns: problemColumns, Rows: rows, Synced: true,
	}
}

// problemReason is the message, with the origin of a problem reported by a
// plugin.
func problemReason(env *Env, p *problems.Problem) render.Cell {
	if p.Source.IsBuiltin() {
		return render.Text(p.Message)
	}
	origin := env.Theme.Origin(p.Source)
	if p.Message == "" {
		return render.Cell{Text: origin, Attr: render.AttrMuted}
	}
	return render.Text(textutil.Clean(p.Message) + " " + origin)
}

func severityLabel(sev problems.Severity) render.Cell {
	if sev == problems.Critical {
		return render.Cell{Text: "CRITICAL", Health: render.HealthBad, Attr: render.AttrEmphasis}
	}
	return render.Cell{Text: "WARNING", Health: render.HealthWarn}
}

// kindLabel is the short kind of a row: "po", "deploy", "node", or the
// lower-case Kind of a custom resource ("application").
func kindLabel(k resource.Kind) string {
	id := k.ID()
	if short := kindShort(id); short != strings.SplitN(id, ".", 2)[0] {
		return short // a well-known short name
	}
	if k.Singular != "" {
		return k.Singular
	}
	if k.GVK.Kind != "" {
		return strings.ToLower(k.GVK.Kind)
	}
	return id
}

// badge is the title summary: "2 critical · 5 warnings · checking…".
func (s *problemsSource) badge(env *Env) string {
	th := env.Theme
	st := &th.S
	var parts []string
	sum := s.last.Summary
	if sum.Critical > 0 {
		parts = append(parts, th.HealthStyle(render.HealthBad).Bold(true).Render(fmt.Sprintf("%d critical", sum.Critical)))
	}
	if sum.Warning > 0 {
		parts = append(parts, th.HealthStyle(render.HealthWarn).Render(plural(sum.Warning, "warning")))
	}
	if !s.last.Synced {
		parts = append(parts, st.Muted.Render(env.SpinnerFrame()+" checking"))
	}
	if len(s.last.Unreadable) > 0 {
		parts = append(parts, st.Faint.Render("cannot read "+strings.Join(s.last.Unreadable, ", ")))
	}
	return strings.Join(parts, st.Faint.Render(" "+th.Icons.Dot+" "))
}

func (s *problemsSource) emptyText(env *Env) string {
	if !s.last.Synced {
		return "Checking the cluster…"
	}
	scope := "namespace " + env.Namespace
	if env.Namespace == engine.AllNamespaces {
		scope = "the cluster"
	}
	return env.Theme.Icons.Check + " Nothing failing in " + scope
}

// openInList opens the object in the list of its kind, selected, on the
// current detail tab: from there, its children and actions are at hand.
func (v *ListView) openInList(_ resource.Kind, ref resource.Ref) tea.Cmd {
	return openObject(v.env, ref, v.panel.Active())
}

// ProblemsSummary returns the problem counts of the current namespace,
// for the status bar.
func ProblemsSummary(env *Env) (problems.Summary, bool) {
	rep := env.Engine.Problems(env.Namespace)
	return rep.Summary, rep.Synced
}
