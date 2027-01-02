package apps

import (
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/theo-mrn/vigie/internal/core/problems"
)

const (
	// historyFor is how long the past is kept.
	historyFor = 24 * time.Hour
	// observedGap is the longest pause between two observations that still
	// counts as watching without interruption.
	observedGap = 2 * time.Minute
	// maxSpans bounds the spans kept per application (one that flaps all day).
	maxSpans = 500
)

// History records when applications had a problem, from successive problem
// reports. Kubernetes keeps no such history: it covers what Vigie saw since
// it started, plus the known start of the problems it found. In memory
// only. The zero value is ready to use.
type History struct {
	mu       sync.Mutex
	spans    map[string][]Span   // by Key of the workload
	observed map[string][]Period // by namespace ("" = all)
}

// Observe records the problems of a namespace ("" = all) at now.
func (h *History) Observe(now time.Time, namespace string, ps []problems.Problem) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.spans == nil {
		h.spans, h.observed = map[string][]Span{}, map[string][]Period{}
	}
	obs := h.observed[namespace]
	if n := len(obs); n > 0 && now.Sub(obs[n-1].To) <= observedGap {
		obs[n-1].To = now
	} else {
		obs = append(obs, Period{From: now, To: now})
	}
	h.observed[namespace] = slices.DeleteFunc(obs, func(p Period) bool { return now.Sub(p.To) > historyFor })

	worst := map[string]*problems.Problem{}
	for i := range ps {
		p := &ps[i]
		r := p.Ref
		if p.Owner != nil {
			r = *p.Owner
		}
		if cur := worst[Key(r)]; cur == nil || p.Severity > cur.Severity {
			worst[Key(r)] = p
		}
	}
	for k, list := range h.spans {
		if namespace != "" && namespaceOf(k) != namespace {
			continue
		}
		last := &list[len(list)-1]
		if p := worst[k]; last.To.IsZero() && (p == nil || p.Severity != last.Severity) {
			last.To = now
		}
		list = slices.DeleteFunc(list, func(s Span) bool { return !s.To.IsZero() && now.Sub(s.To) > historyFor })
		if len(list) == 0 {
			delete(h.spans, k)
			continue
		}
		h.spans[k] = list[max(0, len(list)-maxSpans):]
	}
	for k, p := range worst {
		list := h.spans[k]
		s := Span{From: now, Severity: p.Severity, Status: p.Status}
		if !p.Since.IsZero() && p.Since.Before(now) {
			s.From = p.Since
		}
		if n := len(list); n > 0 {
			if list[n-1].To.IsZero() {
				list[n-1].Status = p.Status // same severity: it goes on
				continue
			}
			if s.From.Before(list[n-1].To) {
				s.From = list[n-1].To
			}
		}
		h.spans[k] = append(list, s)
	}
}

func namespaceOf(key string) string {
	_, rest, _ := strings.Cut(key, "/")
	ns, _, _ := strings.Cut(rest, "/")
	return ns
}

// Fill adds the recorded spans to the applications of a namespace.
func (h *History) Fill(rep *Report, namespace string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := range rep.Apps {
		rep.Apps[i].Spans = slices.Clone(h.spans[Key(rep.Apps[i].Ref)])
	}
	rep.Observed = slices.Clone(h.observed[namespace])
	if namespace != "" { // watching every namespace covers this one too
		rep.Observed = append(rep.Observed, h.observed[""]...)
	}
}
