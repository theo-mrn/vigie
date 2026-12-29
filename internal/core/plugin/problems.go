package plugin

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

const (
	// problemsTTL is how long detected problems are served before a refresh.
	problemsTTL = 30 * time.Second
	// onDemandTTL is the same for the plugins that start on demand, for
	// their findings and status segments too: each refresh starts them.
	onDemandTTL = 2 * time.Minute
	// problemsIdle is how long an unused entry (another namespace, another
	// context) is kept.
	problemsIdle = 10 * time.Minute
	// maxProblems bounds what one detector may add to the Problems view.
	maxProblems = 500
)

// DetectorInfo is an accepted plugin problem detector.
type DetectorInfo struct {
	ID, Plugin, Title string
}

type problemsKey struct{ context, namespace, plugin, detector string }

type problemsEntry struct {
	problems []problems.Problem
	fetched  time.Time
	failed   time.Time
	used     time.Time
	inflight bool
}

// problemsCache holds what plugin detectors found. The Problems view reads
// it on every refresh and never waits: stale entries are refreshed in the
// background, and the previous problems are served meanwhile (also when a
// refresh fails: a plugin error does not make a problem disappear).
type problemsCache struct {
	m       *Manager
	mu      sync.Mutex
	entries map[problemsKey]*problemsEntry
}

func newProblemsCache(m *Manager) *problemsCache {
	return &problemsCache{m: m, entries: map[problemsKey]*problemsEntry{}}
}

// Problems returns the problems plugins found in a namespace ("" for the
// whole cluster) of a context, from cache. Dormant plugins are not asked.
func (m *Manager) Problems(contextName, namespace string) []problems.Problem {
	var out []problems.Problem
	for _, d := range m.current().detectors {
		if m.Dormant(d.Plugin, contextName) {
			continue
		}
		out = append(out, m.problems.get(problemsKey{
			context: contextName, namespace: namespace, plugin: d.Plugin, detector: d.ID,
		})...)
	}
	return out
}

func (c *problemsCache) get(key problemsKey) []problems.Problem {
	now, ttl := time.Now(), c.m.current().ttl(key.plugin, problemsTTL)
	c.mu.Lock()
	e := c.entries[key]
	if e == nil {
		for k, old := range c.entries {
			if now.Sub(old.used) > problemsIdle && !old.inflight {
				delete(c.entries, k)
			}
		}
		e = &problemsEntry{}
		c.entries[key] = e
	}
	e.used = now
	out := e.problems
	refresh := !e.inflight && now.Sub(e.fetched) > ttl && now.Sub(e.failed) > checkRetry
	if refresh {
		e.inflight = true
	}
	c.mu.Unlock()
	if refresh && !c.m.goBackground(func(ctx context.Context) { c.refresh(ctx, key) }) {
		c.mu.Lock()
		e.inflight = false
		c.mu.Unlock()
	}
	return out
}

func (c *problemsCache) refresh(ctx context.Context, key problemsKey) {
	var res protocol.ProblemsDetectResult
	err := c.m.callInTurn(ctx, key.plugin, protocol.MethodProblemsDetect, key.detector, protocol.ProblemsDetectParams{
		Detector: key.detector, Context: key.context, Namespace: key.namespace,
	}, &res)
	var found []problems.Problem
	if err == nil {
		for _, p := range res.Problems {
			if len(found) == maxProblems {
				c.m.log.Warn("plugin reports too many problems: the rest is ignored",
					"plugin", key.plugin, "detector", key.detector, "reported", len(res.Problems), "max", maxProblems)
				break
			}
			if q, ok := toProblem(key, p); ok {
				found = append(found, q)
			}
		}
	} else if ctx.Err() == nil {
		c.m.log.Debug("plugin problem detector failed", "plugin", key.plugin, "detector", key.detector, "err", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[key]
	if e == nil {
		return
	}
	e.inflight = false
	if err != nil {
		e.failed = time.Now()
		return
	}
	e.problems, e.fetched = found, time.Now()
}

// toProblem converts a plugin problem (sanitized). Problems without a valid
// target, or outside the requested namespace, are dropped.
func toProblem(key problemsKey, p protocol.Problem) (problems.Problem, bool) {
	if !protocol.ValidKindID(p.Target.Kind) || p.Target.Name == "" ||
		(key.namespace != "" && p.Target.Namespace != "" && p.Target.Namespace != key.namespace) {
		return problems.Problem{}, false
	}
	out := problems.Problem{
		Ref: toRef(p.Target), Severity: problems.Warning,
		Status:  protocol.SanitizeLine(p.Status, protocol.MaxCellRunes),
		Message: protocol.SanitizeLine(p.Message, protocol.MaxFieldRunes),
		Since:   p.Since, Source: source(key.plugin),
	}
	if p.Severity == protocol.ProblemCritical {
		out.Severity = problems.Critical
	}
	if out.Status == "" {
		out.Status = "Problem"
	}
	return out, true
}

func (c *problemsCache) dropPlugin(plugin string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.entries {
		if k.plugin == plugin {
			delete(c.entries, k)
		}
	}
}

// Detectors returns the plugin problem detectors.
func (m *Manager) Detectors() []DetectorInfo { return slices.Clone(m.current().detectors) }
