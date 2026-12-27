package engine

import (
	"context"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/bundle"
	"github.com/theo-mrn/vigie/internal/core/logs"
	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// IncidentBundler collects a secret-free diagnostic bundle for one object.
type IncidentBundler interface {
	ExportIncidentBundle(ctx context.Context, ref resource.Ref) (bundle.Result, error)
}

// ExportIncidentBundle builds a secret-free Markdown (and structured archive
// input) diagnostic bundle for ref: sanitized YAML, active problems, security
// findings, recent events, and bounded current/previous container logs.
func (e *engine) ExportIncidentBundle(ctx context.Context, ref resource.Ref) (bundle.Result, error) {
	st, _ := e.current()
	if st == nil {
		return bundle.Result{}, ErrNoSession
	}
	k, obj, err := e.object(st, ref)
	if err != nil {
		return bundle.Result{}, fmt.Errorf("incident bundle: %w", err)
	}
	sanitizedYAML, err := bundle.SanitizeObjectYAML(obj, k.GVK)
	if err != nil {
		return bundle.Result{}, err
	}

	// Matching active problems.
	var matchedProblems []problems.Problem
	rep := e.Problems(ref.Namespace)
	for _, p := range rep.Problems {
		if sameRef(p.Ref, ref) || (p.Owner != nil && sameRef(*p.Owner, ref)) {
			matchedProblems = append(matchedProblems, p)
		}
	}

	// Security findings.
	findings := e.Findings(ref)

	// Related pods for log & event collection.
	pods := relatedPodsForBundle(st, ref, obj)

	// Collect events for ref and related pods (deduplicated).
	evRefs := make([]resource.Ref, 0, 1+len(pods))
	evRefs = append(evRefs, ref)
	for _, p := range pods {
		if ref.Kind == resource.Pods.ID() && p.Namespace == ref.Namespace && p.Name == ref.Name {
			continue
		}
		evRefs = append(evRefs, resource.Ref{Kind: resource.Pods.ID(), Namespace: p.Namespace, Name: p.Name, UID: p.UID})
	}
	events := collectBundleEvents(e, evRefs)

	// Bounded one-shot logs (current + previous).
	var opener logs.LogOpener
	if e.opts.LogOpener != nil {
		opener = e.opts.LogOpener(st.sess.Clientset())
	} else {
		opener = logs.ClientsetOpener(st.sess.Clientset())
	}
	logSnaps := bundle.FetchLogs(ctx, opener, pods, bundle.DefaultTailLines)

	in := bundle.Input{
		Context:     st.sess.Context,
		Cluster:     st.sess.Cluster,
		GeneratedAt: e.opts.Now(),
		Ref:         ref,
		YAML:        sanitizedYAML,
		Problems:    matchedProblems,
		Findings:    findings,
		Events:      events,
		Logs:        logSnaps,
	}
	return bundle.Result{Input: in, Markdown: bundle.RenderMarkdown(in)}, nil
}

func sameRef(a, b resource.Ref) bool {
	return a.Kind == b.Kind && a.Namespace == b.Namespace && a.Name == b.Name
}

func relatedPodsForBundle(st *state, ref resource.Ref, obj runtime.Object) []*corev1.Pod {
	if ref.Kind == resource.Pods.ID() {
		if p, err := asTypedObj[corev1.Pod](obj); err == nil && p != nil {
			return []*corev1.Pod{p}
		}
		return nil
	}
	q, ok := drillQuery(ref, obj, st.kind(resource.Pods), st.kind(resource.Jobs))
	if !ok || q.Kind.ID() != resource.Pods.ID() {
		return nil
	}
	raw, ok := st.sess.Cache().PeekList(st.kind(resource.Pods), q.Namespace)
	if !ok {
		// Fallback to bounded API list if pods aren't cached for this namespace.
		l, err := st.sess.Clientset().CoreV1().Pods(q.Namespace).List(context.Background(), metav1.ListOptions{
			LabelSelector: q.LabelSelector,
			Limit:         int64(bundle.MaxBundlePodLogs),
		})
		if err != nil {
			return nil
		}
		out := make([]*corev1.Pod, 0, len(l.Items))
		for i := range l.Items {
			out = append(out, &l.Items[i])
		}
		return out
	}
	sel, err := labels.Parse(q.LabelSelector)
	if err != nil {
		sel = labels.Everything()
	}
	var out []*corev1.Pod
	for _, item := range raw {
		p, err := asTypedObj[corev1.Pod](item)
		if err != nil || p == nil {
			continue
		}
		if q.LabelSelector != "" && !sel.Matches(labels.Set(p.Labels)) {
			continue
		}
		if q.OwnerUID != "" {
			owned := false
			for _, ow := range p.OwnerReferences {
				if ow.UID == q.OwnerUID {
					owned = true
					break
				}
			}
			if !owned {
				continue
			}
		}
		out = append(out, p)
		if len(out) >= bundle.MaxBundlePodLogs {
			break
		}
	}
	return out
}

func drillQuery(ref resource.Ref, obj runtime.Object, podsKind, _ resource.Kind) (Query, bool) {
	var sel *metav1.LabelSelector
	var set map[string]string
	switch ref.Kind {
	case resource.Deployments.ID():
		if d, err := asTypedObj[appsv1.Deployment](obj); err == nil && d != nil {
			sel = d.Spec.Selector
		}
	case resource.StatefulSets.ID():
		if s, err := asTypedObj[appsv1.StatefulSet](obj); err == nil && s != nil {
			sel = s.Spec.Selector
		}
	case resource.DaemonSets.ID():
		if ds, err := asTypedObj[appsv1.DaemonSet](obj); err == nil && ds != nil {
			sel = ds.Spec.Selector
		}
	case resource.ReplicaSets.ID():
		if rs, err := asTypedObj[appsv1.ReplicaSet](obj); err == nil && rs != nil {
			sel = rs.Spec.Selector
		}
	case resource.Jobs.ID():
		if j, err := asTypedObj[batchv1.Job](obj); err == nil && j != nil {
			return Query{Kind: podsKind, Namespace: ref.Namespace, OwnerUID: j.UID}, true
		}
	case resource.Services.ID():
		if svc, err := asTypedObj[corev1.Service](obj); err == nil && svc != nil {
			set = svc.Spec.Selector
		}
	default:
		return Query{}, false
	}
	if sel != nil {
		if ls, err := metav1.LabelSelectorAsSelector(sel); err == nil {
			return Query{Kind: podsKind, Namespace: ref.Namespace, LabelSelector: ls.String()}, true
		}
	}
	if len(set) > 0 {
		return Query{Kind: podsKind, Namespace: ref.Namespace, LabelSelector: labels.SelectorFromSet(set).String()}, true
	}
	return Query{}, false
}

func collectBundleEvents(e *engine, refs []resource.Ref) []bundle.EventEntry {
	seen := map[string]bool{}
	var out []bundle.EventEntry
	for _, ref := range refs {
		snap := e.Events(ref)
		colIdx := map[string]int{}
		for i, c := range snap.Columns {
			colIdx[strings.ToLower(c.ID)] = i
		}
		cellText := func(row render.Row, ids ...string) string {
			for _, id := range ids {
				if idx, ok := colIdx[strings.ToLower(id)]; ok && idx < len(row.Cells) {
					return row.Cells[idx].Text
				}
			}
			return ""
		}
		for _, row := range snap.Rows {
			key := ref.Namespace + "/" + row.Name + "/" + string(row.UID)
			if seen[key] {
				continue
			}
			seen[key] = true
			evTime := row.Created
			for _, id := range []string{"last-seen", "lastSeen"} {
				if idx, ok := colIdx[strings.ToLower(id)]; ok && idx < len(row.Cells) && !row.Cells[idx].Time.IsZero() {
					evTime = row.Cells[idx].Time
					break
				}
			}
			evType := cellText(row, "type")
			if evType == "" {
				evType = "Normal"
			}
			out = append(out, bundle.EventEntry{
				Time:    evTime,
				Type:    evType,
				Reason:  cellText(row, "reason"),
				Count:   cellText(row, "count"),
				Message: bundle.RedactText(cellText(row, "message")),
			})
		}
	}
	return out
}
