package views

import (
	"fmt"
	"strings"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/tui/components/sparkline"
	"github.com/theo-mrn/vigie/internal/tui/components/textutil"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// Usage (metrics-server) in the Details tab of pods and nodes: current
// CPU and memory against requests and limits (allocatable for nodes) and
// a sparkline of the recent history. eng.Metrics is a cache read; the tab
// re-reads it on the 1s tick only while it is on screen.

// usage is the metrics state of the details tab.
type usage struct {
	m       engine.Metrics
	ok      bool
	applies bool // the target is a pod, a node or a container
	// container is the container of a pseudo container row (its pod's
	// per-container usage, no history).
	container string
}

// metricsRef returns what to ask eng.Metrics for a target: the object, or
// the pod of a container row.
func metricsRef(tg Target) (resource.Ref, string, bool) {
	switch {
	case !tg.Valid:
	case tg.Pseudo && tg.Ref.Kind == "containers":
		return tg.Owner, tg.Ref.Name, true
	case tg.Ref.Kind == resource.Pods.ID(), tg.Ref.Kind == resource.Nodes.ID():
		return tg.Ref, "", true
	}
	return resource.Ref{}, "", false
}

func (u *usage) load(env *Env, tg Target) {
	ref, ctr, ok := metricsRef(tg)
	u.applies, u.container = ok, ctr
	u.m, u.ok = engine.Metrics{}, false
	if ok {
		u.m, u.ok = env.Engine.Metrics(ref)
	}
}

// Usage formatting, like kubectl top.
func formatCPU(milli int64) string { return fmt.Sprintf("%dm", milli) }

func formatMemory(b int64) string {
	const mi, gi = 1 << 20, 1 << 30
	switch {
	case b >= gi:
		return fmt.Sprintf("%.1fGi", float64(b)/gi)
	case b >= mi:
		return fmt.Sprintf("%dMi", b/mi)
	default:
		return fmt.Sprintf("%dKi", b>>10)
	}
}

// usageHealth is the health of a usage against its limit: from 95% bad,
// from 80% warn (the same thresholds as the %/L columns).
func usageHealth(v, limit int64) render.Health {
	if limit <= 0 {
		return render.HealthUnknown
	}
	switch p := v * 100 / limit; {
	case p >= 95:
		return render.HealthBad
	case p >= 80:
		return render.HealthWarn
	}
	return render.HealthOK
}

// usageKeyWidth is the key width the usage lines need.
func (u *usage) keyWidth() int {
	if !u.applies {
		return 0
	}
	return len("Memory")
}

// lines renders the Usage section: a title, then per resource a value
// line and a sparkline (two rows with Unicode, one in ASCII mode).
func (u *usage) lines(th *theme.Theme, keyW, w int) []string {
	if !u.applies {
		return nil
	}
	s := &th.S
	out := []string{s.Accent.Bold(true).Render("Usage")}
	pad := strings.Repeat(" ", keyW+2)
	keyCol := func(k string) string {
		return s.Muted.Render(textutil.Pad(k, keyW, false, th.Icons.Ellipsis)) + "  "
	}
	if !u.ok {
		out = append(out, keyCol("Metrics")+s.Faint.Render(textutil.Truncate(
			"metrics-server unavailable", max(4, w-keyW-2), th.Icons.Ellipsis)))
		return append(out, "")
	}
	node := u.m.Ref.Kind == resource.Nodes.ID()
	if u.container != "" {
		cu, ok := u.m.Containers[u.container]
		if !ok {
			out = append(out, keyCol("Metrics")+s.Faint.Render("no sample for this container"))
			return append(out, "")
		}
		out = append(out,
			keyCol("CPU")+s.Emphasis.Render(formatCPU(cu.CPUMilli)),
			keyCol("Memory")+s.Emphasis.Render(formatMemory(cu.MemoryBytes)), "")
		return out
	}
	chartW := min(len(u.m.History), w-keyW-2)
	rows := 2
	if th.Icons.Mode == theme.IconsASCII {
		rows = 1
	}
	cpu := make([]float64, len(u.m.History))
	mem := make([]float64, len(u.m.History))
	for i, h := range u.m.History {
		cpu[i], mem[i] = float64(h.CPUMilli), float64(h.MemoryBytes)
	}
	type res struct {
		key           string
		cur, req, lim int64
		format        func(int64) string
		series        []float64
		floor         float64
	}
	cur := u.m.Current
	for _, r := range []res{
		{"CPU", cur.CPUMilli, u.m.CPURequestMilli, u.m.CPULimitMilli, formatCPU, cpu, 10},
		{"Memory", cur.MemoryBytes, u.m.MemRequestBytes, u.m.MemLimitBytes, formatMemory, mem, 16 << 20},
	} {
		h := usageHealth(r.cur, r.lim)
		line := keyCol(r.key) + s.Emphasis.Render(r.format(r.cur))
		// Parts in order of importance, each with a short form; what does
		// not fit is left out whole rather than cut.
		type part struct{ full, short string }
		var parts []part
		if r.lim > 0 {
			pct := th.HealthStyle(h).Render(fmt.Sprintf("%d%%", r.cur*100/r.lim))
			of := " of limit " + r.format(r.lim)
			if node {
				of = " of " + r.format(r.lim) + " allocatable"
			}
			if h == render.HealthBad {
				// Near the limit: say so before anything else.
				near := pct + " " + th.HealthBadge(h) + s.Danger.Render(" near limit")
				parts = append(parts, part{near, near}, part{s.Muted.Render(strings.TrimPrefix(of, " of ")), ""})
			} else {
				parts = append(parts, part{pct + s.Muted.Render(of), pct})
			}
		} else if !node {
			parts = append(parts, part{s.Faint.Render("no limit"), ""})
		}
		if r.req > 0 && !node {
			parts = append(parts, part{s.Muted.Render("request " + r.format(r.req)), ""})
		}
		sep := "  "
		for _, p := range parts {
			used := textutil.StyledWidth(line) + textutil.StyledWidth(sep)
			switch {
			case used+textutil.StyledWidth(p.full) <= w:
				line += sep + p.full
			case p.short != "" && used+textutil.StyledWidth(p.short) <= w:
				line += sep + p.short
			default:
				p.full = ""
			}
			if p.full == "" {
				break
			}
			sep = s.Faint.Render(" " + th.Icons.Dot + " ")
		}
		out = append(out, textutil.TruncateStyled(line, w, th.Icons.Ellipsis))
		if chartW >= 8 {
			st := s.Spark
			if h == render.HealthWarn || h == render.HealthBad {
				st = th.HealthStyle(h)
			}
			for _, row := range sparkline.Render(r.series, chartW, rows, sparkline.Scale(r.series, r.floor), th.Icons.Spark) {
				out = append(out, pad+st.Render(row))
			}
		}
	}
	if chartW >= 16 && len(u.m.History) > 1 {
		span := u.m.History[len(u.m.History)-1].Time.Sub(u.m.History[len(u.m.History)-chartW].Time)
		left := render.FormatAge(u.m.History[len(u.m.History)-1].Time.Add(-span), u.m.History[len(u.m.History)-1].Time) + " ago"
		axis := left + strings.Repeat(" ", max(1, chartW-textutil.Width(left)-3)) + "now"
		out = append(out, pad+s.Faint.Render(axis))
	}
	return append(out, "")
}
