package engine

import (
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/audit"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

const (
	defaultSearchLimit    = 200
	lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"
)

// Search scans only already-synced informers in the active session cache
// (zero API calls). Supports optional prefixes: img:, ip:, key:, l:, ann:.
func (e *engine) Search(query, namespace string, limit int) SearchResult {
	st, _ := e.current()
	if st == nil {
		return SearchResult{}
	}
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	kinds := st.sess.Cache().CachedKinds()
	res := SearchResult{CachedKinds: len(kinds)}
	scope, needle := parseSearchQuery(query)
	if needle == "" {
		return res
	}
	now := e.opts.Now()
	var hits []SearchHit
	for _, k := range kinds {
		objs, ok := st.sess.Cache().PeekList(k, namespace)
		if !ok {
			continue
		}
		rr := e.renderers.For(k)
		for _, obj := range objs {
			hit, ok := matchObject(k, obj, rr, now, scope, needle)
			if ok {
				hits = append(hits, hit)
			}
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		if hits[i].Kind.ID() != hits[j].Kind.ID() {
			return hits[i].Kind.ID() < hits[j].Kind.ID()
		}
		if hits[i].Ref.Namespace != hits[j].Ref.Namespace {
			return hits[i].Ref.Namespace < hits[j].Ref.Namespace
		}
		return hits[i].Ref.Name < hits[j].Ref.Name
	})
	if len(hits) > limit {
		res.Truncated = true
		hits = hits[:limit]
	}
	res.Hits = hits
	return res
}

func parseSearchQuery(q string) (scope, needle string) {
	q = strings.TrimSpace(q)
	if q == "" {
		return "", ""
	}
	lower := strings.ToLower(q)
	for _, prefix := range []struct{ p, s string }{
		{"img:", "image"},
		{"image:", "image"},
		{"ip:", "ip"},
		{"key:", "key"},
		{"l:", "label"},
		{"label:", "label"},
		{"ann:", "annotation"},
		{"annotation:", "annotation"},
	} {
		if strings.HasPrefix(lower, prefix.p) {
			return prefix.s, strings.ToLower(strings.TrimSpace(q[len(prefix.p):]))
		}
	}
	return "", lower
}

func scoreField(candidate, needle string) int {
	lc := strings.ToLower(candidate)
	switch {
	case lc == needle:
		return 100
	case strings.HasPrefix(lc, needle):
		return 70
	case strings.Contains(lc, needle):
		return 40
	default:
		return 0
	}
}

func matchObject(k resource.Kind, obj runtime.Object, rr render.Renderer, now time.Time, scope, needle string) (SearchHit, bool) {
	m, err := meta.Accessor(obj)
	if err != nil {
		return SearchHit{}, false
	}
	best := SearchHit{
		Kind: k,
		Ref:  resource.Ref{Kind: k.ID(), Namespace: m.GetNamespace(), Name: m.GetName(), UID: m.GetUID()},
	}
	consider := func(matchIn, snippet string, bonus int) {
		if s := scoreField(snippet, needle); s > 0 {
			score := s + bonus
			if score > best.Score {
				best.Score = score
				best.MatchIn = matchIn
				best.Snippet = snippet
			}
		}
	}
	if scope == "" || scope == "name" {
		consider("name", m.GetName(), 20)
		if m.GetNamespace() != "" {
			consider("name", m.GetNamespace()+"/"+m.GetName(), 10)
		}
	}
	if scope == "" || scope == "image" {
		for _, img := range objectImages(obj) {
			consider("image", img, 5)
		}
	}
	if scope == "" || scope == "ip" {
		for _, ip := range objectIPs(obj) {
			consider("ip", ip, 5)
		}
	}
	if scope == "" || scope == "key" {
		for _, key := range objectDataKeys(obj) {
			consider("key", key, 0)
		}
	}
	if scope == "" || scope == "label" {
		for lk, lv := range m.GetLabels() {
			consider("label", lk+"="+lv, 0)
		}
	}
	if scope == "" || scope == "annotation" {
		for ak, av := range m.GetAnnotations() {
			if ak == lastAppliedAnnotation {
				continue
			}
			// Never expose annotation values whose keys look sensitive.
			if audit.IsSecretParam(ak) {
				consider("annotation", ak+"=[REDACTED]", 0)
				continue
			}
			consider("annotation", ak+"="+av, 0)
		}
	}
	if best.Score == 0 {
		return SearchHit{}, false
	}
	if rr != nil {
		best.Health = rr.Row(obj, now).Health
	}
	return best, true
}

func objectImages(obj runtime.Object) []string {
	var spec *corev1.PodSpec
	switch o := obj.(type) {
	case *corev1.Pod:
		spec = &o.Spec
	case *appsv1.Deployment:
		spec = &o.Spec.Template.Spec
	case *appsv1.StatefulSet:
		spec = &o.Spec.Template.Spec
	case *appsv1.DaemonSet:
		spec = &o.Spec.Template.Spec
	case *appsv1.ReplicaSet:
		spec = &o.Spec.Template.Spec
	case *batchv1.Job:
		spec = &o.Spec.Template.Spec
	case *batchv1.CronJob:
		spec = &o.Spec.JobTemplate.Spec.Template.Spec
	default:
		return nil
	}
	var out []string
	for _, c := range spec.InitContainers {
		out = append(out, c.Image)
	}
	for _, c := range spec.Containers {
		out = append(out, c.Image)
	}
	for _, c := range spec.EphemeralContainers {
		out = append(out, c.Image)
	}
	return out
}

func objectIPs(obj runtime.Object) []string {
	var out []string
	switch o := obj.(type) {
	case *corev1.Pod:
		if o.Status.PodIP != "" {
			out = append(out, o.Status.PodIP)
		}
		if o.Status.HostIP != "" {
			out = append(out, o.Status.HostIP)
		}
		for _, ip := range o.Status.PodIPs {
			if ip.IP != "" && ip.IP != o.Status.PodIP {
				out = append(out, ip.IP)
			}
		}
	case *corev1.Service:
		if o.Spec.ClusterIP != "" && o.Spec.ClusterIP != "None" {
			out = append(out, o.Spec.ClusterIP)
		}
		out = append(out, o.Spec.ExternalIPs...)
		for _, ing := range o.Status.LoadBalancer.Ingress {
			if ing.IP != "" {
				out = append(out, ing.IP)
			}
			if ing.Hostname != "" {
				out = append(out, ing.Hostname)
			}
		}
	case *corev1.Node:
		for _, a := range o.Status.Addresses {
			if a.Address != "" {
				out = append(out, a.Address)
			}
		}
	}
	return out
}

// objectDataKeys returns ONLY key names of ConfigMaps and Secrets — never values.
func objectDataKeys(obj runtime.Object) []string {
	var out []string
	switch o := obj.(type) {
	case *corev1.ConfigMap:
		for k := range o.Data {
			out = append(out, k)
		}
		for k := range o.BinaryData {
			out = append(out, k)
		}
	case *corev1.Secret:
		for k := range o.Data {
			out = append(out, k)
		}
		for k := range o.StringData {
			out = append(out, k)
		}
	}
	return out
}
