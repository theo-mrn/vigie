// Package graph computes reverse references ("Used by") across Kubernetes
// resources using only in-memory snapshots provided by the caller.
package graph

import (
	"fmt"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Reference describes a consumer referencing a target resource.
type Reference struct {
	Ref      resource.Ref
	Relation string
	Detail   string
}

// Snapshot holds the objects inspected by UsedBy. Fields not needed for a
// given target kind may be left nil.
type Snapshot struct {
	Pods                []*corev1.Pod
	Deployments         []*appsv1.Deployment
	StatefulSets        []*appsv1.StatefulSet
	DaemonSets          []*appsv1.DaemonSet
	Jobs                []*batchv1.Job
	CronJobs            []*batchv1.CronJob
	Services            []*corev1.Service
	Ingresses           []*networkingv1.Ingress
	RoleBindings        []*rbacv1.RoleBinding
	ClusterRoleBindings []*rbacv1.ClusterRoleBinding
}

// UsedBy returns every resource in snap that references target, deduplicated
// by (Ref, Relation) and sorted in deterministic order.
func UsedBy(target resource.Ref, snap Snapshot) []Reference {
	var out []Reference
	add := func(r resource.Ref, rel, detail string) {
		out = append(out, Reference{Ref: r, Relation: rel, Detail: detail})
	}
	switch target.Kind {
	case resource.Secrets.ID():
		for _, w := range workloadSpecs(snap) {
			if w.ref.Namespace != target.Namespace {
				continue
			}
			for _, ref := range podSpecSecretRefs(w.spec, target.Name) {
				add(w.ref, ref.rel, ref.detail)
			}
		}
		for _, ing := range snap.Ingresses {
			if ing == nil || ing.Namespace != target.Namespace {
				continue
			}
			for _, tls := range ing.Spec.TLS {
				if tls.SecretName == target.Name {
					detail := strings.Join(tls.Hosts, ", ")
					if detail == "" {
						detail = "tls"
					}
					add(objRef(resource.Ingresses, ing), "tls", detail)
				}
			}
		}
	case resource.ConfigMaps.ID():
		for _, w := range workloadSpecs(snap) {
			if w.ref.Namespace != target.Namespace {
				continue
			}
			for _, ref := range podSpecConfigMapRefs(w.spec, target.Name) {
				add(w.ref, ref.rel, ref.detail)
			}
		}
	case resource.ServiceAccounts.ID():
		for _, w := range workloadSpecs(snap) {
			if w.ref.Namespace != target.Namespace {
				continue
			}
			sa := w.spec.ServiceAccountName
			if sa == "" {
				sa = w.spec.DeprecatedServiceAccount
			}
			if sa == "" {
				sa = "default"
			}
			if sa == target.Name {
				add(w.ref, "serviceAccount", sa)
			}
		}
		for _, rb := range snap.RoleBindings {
			if rb == nil {
				continue
			}
			for _, s := range rb.Subjects {
				sns := s.Namespace
				if sns == "" {
					sns = rb.Namespace
				}
				if s.Kind == rbacv1.ServiceAccountKind && s.Name == target.Name && sns == target.Namespace {
					add(objRef(resource.RoleBindings, rb), "subject", rb.RoleRef.Kind+"/"+rb.RoleRef.Name)
				}
			}
		}
		for _, crb := range snap.ClusterRoleBindings {
			if crb == nil {
				continue
			}
			for _, s := range crb.Subjects {
				if s.Kind == rbacv1.ServiceAccountKind && s.Name == target.Name && s.Namespace == target.Namespace {
					add(objRef(resource.ClusterRoleBindings, crb), "subject", crb.RoleRef.Kind+"/"+crb.RoleRef.Name)
				}
			}
		}
	case resource.PersistentVolumeClaims.ID():
		for _, w := range workloadSpecs(snap) {
			if w.ref.Namespace != target.Namespace {
				continue
			}
			for _, vol := range w.spec.Volumes {
				if vol.PersistentVolumeClaim != nil && vol.PersistentVolumeClaim.ClaimName == target.Name {
					add(w.ref, "volume", vol.Name)
				}
			}
		}
	case resource.Services.ID():
		for _, ing := range snap.Ingresses {
			if ing == nil || ing.Namespace != target.Namespace {
				continue
			}
			if b := ing.Spec.DefaultBackend; b != nil && b.Service != nil && b.Service.Name == target.Name {
				add(objRef(resource.Ingresses, ing), "defaultBackend", portLabel(b.Service.Port))
			}
			for _, rule := range ing.Spec.Rules {
				if rule.HTTP == nil {
					continue
				}
				for _, path := range rule.HTTP.Paths {
					if path.Backend.Service != nil && path.Backend.Service.Name == target.Name {
						detail := rule.Host + path.Path
						if detail == "" {
							detail = portLabel(path.Backend.Service.Port)
						}
						add(objRef(resource.Ingresses, ing), "backend", detail)
					}
				}
			}
		}
		for _, svc := range snap.Services {
			if svc == nil || svc.Namespace != target.Namespace || svc.Name != target.Name || len(svc.Spec.Selector) == 0 {
				continue
			}
			sel := labels.SelectorFromSet(svc.Spec.Selector)
			for _, pod := range snap.Pods {
				if pod == nil || pod.Namespace != target.Namespace {
					continue
				}
				if sel.Matches(labels.Set(pod.Labels)) {
					add(objRef(resource.Pods, pod), "selector", sel.String())
				}
			}
			break
		}
	case resource.Roles.ID():
		for _, rb := range snap.RoleBindings {
			if rb == nil || rb.Namespace != target.Namespace {
				continue
			}
			if rb.RoleRef.Kind == "Role" && rb.RoleRef.Name == target.Name {
				add(objRef(resource.RoleBindings, rb), "roleRef", fmt.Sprintf("%d subject(s)", len(rb.Subjects)))
			}
		}
	case resource.ClusterRoles.ID():
		for _, rb := range snap.RoleBindings {
			if rb == nil {
				continue
			}
			if rb.RoleRef.Kind == "ClusterRole" && rb.RoleRef.Name == target.Name {
				add(objRef(resource.RoleBindings, rb), "roleRef", fmt.Sprintf("%d subject(s)", len(rb.Subjects)))
			}
		}
		for _, crb := range snap.ClusterRoleBindings {
			if crb == nil {
				continue
			}
			if crb.RoleRef.Kind == "ClusterRole" && crb.RoleRef.Name == target.Name {
				add(objRef(resource.ClusterRoleBindings, crb), "roleRef", fmt.Sprintf("%d subject(s)", len(crb.Subjects)))
			}
		}
	}
	return dedupAndSort(out)
}

// SummarizeImpact formats a concise one-line human summary of refs for
// delete confirmations (for example: "referenced by 2 Deployments (api, worker), 3 Pods").
func SummarizeImpact(refs []Reference) string {
	if len(refs) == 0 {
		return ""
	}
	type group struct {
		kind  string
		names []string
		seen  map[string]bool
	}
	order := []string{}
	byKind := map[string]*group{}
	for _, r := range refs {
		g, ok := byKind[r.Ref.Kind]
		if !ok {
			g = &group{kind: r.Ref.Kind, seen: map[string]bool{}}
			byKind[r.Ref.Kind] = g
			order = append(order, r.Ref.Kind)
		}
		label := r.Ref.Name
		if r.Ref.Namespace != "" && (r.Ref.Kind == resource.RoleBindings.ID() || r.Ref.Kind == resource.Pods.ID()) {
			label = r.Ref.Name
		}
		if !g.seen[r.Ref.Namespace+"/"+r.Ref.Name] {
			g.seen[r.Ref.Namespace+"/"+r.Ref.Name] = true
			g.names = append(g.names, label)
		}
	}
	sort.Slice(order, func(i, j int) bool { return kindPriority(order[i]) < kindPriority(order[j]) })
	parts := make([]string, 0, len(order))
	for _, k := range order {
		g := byKind[k]
		n := len(g.names)
		lbl := kindLabel(k, n)
		if n <= 3 {
			parts = append(parts, fmt.Sprintf("%d %s (%s)", n, lbl, strings.Join(g.names, ", ")))
		} else {
			parts = append(parts, fmt.Sprintf("%d %s (%s, +%d)", n, lbl, strings.Join(g.names[:2], ", "), n-2))
		}
	}
	return "referenced by " + strings.Join(parts, ", ")
}

type workloadSpec struct {
	ref  resource.Ref
	spec *corev1.PodSpec
}

func workloadSpecs(snap Snapshot) []workloadSpec {
	out := make([]workloadSpec, 0, len(snap.Deployments)+len(snap.StatefulSets)+len(snap.DaemonSets)+len(snap.CronJobs)+len(snap.Jobs)+len(snap.Pods))
	for _, d := range snap.Deployments {
		if d != nil {
			out = append(out, workloadSpec{ref: objRef(resource.Deployments, d), spec: &d.Spec.Template.Spec})
		}
	}
	for _, s := range snap.StatefulSets {
		if s != nil {
			out = append(out, workloadSpec{ref: objRef(resource.StatefulSets, s), spec: &s.Spec.Template.Spec})
		}
	}
	for _, ds := range snap.DaemonSets {
		if ds != nil {
			out = append(out, workloadSpec{ref: objRef(resource.DaemonSets, ds), spec: &ds.Spec.Template.Spec})
		}
	}
	for _, cj := range snap.CronJobs {
		if cj != nil {
			out = append(out, workloadSpec{ref: objRef(resource.CronJobs, cj), spec: &cj.Spec.JobTemplate.Spec.Template.Spec})
		}
	}
	for _, j := range snap.Jobs {
		if j != nil {
			out = append(out, workloadSpec{ref: objRef(resource.Jobs, j), spec: &j.Spec.Template.Spec})
		}
	}
	for _, p := range snap.Pods {
		if p != nil {
			out = append(out, workloadSpec{ref: objRef(resource.Pods, p), spec: &p.Spec})
		}
	}
	return out
}

type specRef struct{ rel, detail string }

func podSpecSecretRefs(spec *corev1.PodSpec, name string) []specRef {
	var out []specRef
	for _, vol := range spec.Volumes {
		if vol.Secret != nil && vol.Secret.SecretName == name {
			out = append(out, specRef{rel: "volume", detail: vol.Name})
		}
		if vol.Projected != nil {
			for _, src := range vol.Projected.Sources {
				if src.Secret != nil && src.Secret.Name == name {
					out = append(out, specRef{rel: "volume", detail: vol.Name + " (projected)"})
				}
			}
		}
	}
	for _, ips := range spec.ImagePullSecrets {
		if ips.Name == name {
			out = append(out, specRef{rel: "imagePullSecret", detail: ips.Name})
		}
	}
	for _, c := range allContainers(spec) {
		for _, ef := range c.EnvFrom {
			if ef.SecretRef != nil && ef.SecretRef.Name == name {
				out = append(out, specRef{rel: "envFrom", detail: c.Name})
			}
		}
		for _, env := range c.Env {
			if env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil && env.ValueFrom.SecretKeyRef.Name == name {
				detail := c.Name + ": " + env.Name
				if env.ValueFrom.SecretKeyRef.Key != "" {
					detail += " (" + env.ValueFrom.SecretKeyRef.Key + ")"
				}
				out = append(out, specRef{rel: "env", detail: detail})
			}
		}
	}
	return out
}

func podSpecConfigMapRefs(spec *corev1.PodSpec, name string) []specRef {
	var out []specRef
	for _, vol := range spec.Volumes {
		if vol.ConfigMap != nil && vol.ConfigMap.Name == name {
			out = append(out, specRef{rel: "volume", detail: vol.Name})
		}
		if vol.Projected != nil {
			for _, src := range vol.Projected.Sources {
				if src.ConfigMap != nil && src.ConfigMap.Name == name {
					out = append(out, specRef{rel: "volume", detail: vol.Name + " (projected)"})
				}
			}
		}
	}
	for _, c := range allContainers(spec) {
		for _, ef := range c.EnvFrom {
			if ef.ConfigMapRef != nil && ef.ConfigMapRef.Name == name {
				out = append(out, specRef{rel: "envFrom", detail: c.Name})
			}
		}
		for _, env := range c.Env {
			if env.ValueFrom != nil && env.ValueFrom.ConfigMapKeyRef != nil && env.ValueFrom.ConfigMapKeyRef.Name == name {
				detail := c.Name + ": " + env.Name
				if env.ValueFrom.ConfigMapKeyRef.Key != "" {
					detail += " (" + env.ValueFrom.ConfigMapKeyRef.Key + ")"
				}
				out = append(out, specRef{rel: "env", detail: detail})
			}
		}
	}
	return out
}

func allContainers(spec *corev1.PodSpec) []corev1.Container {
	out := make([]corev1.Container, 0, len(spec.InitContainers)+len(spec.Containers)+len(spec.EphemeralContainers))
	out = append(out, spec.InitContainers...)
	out = append(out, spec.Containers...)
	for i := range spec.EphemeralContainers {
		out = append(out, corev1.Container(spec.EphemeralContainers[i].EphemeralContainerCommon))
	}
	return out
}

func objRef(k resource.Kind, obj metav1.Object) resource.Ref {
	return resource.Ref{
		Kind:      k.ID(),
		Namespace: obj.GetNamespace(),
		Name:      obj.GetName(),
		UID:       obj.GetUID(),
	}
}

func portLabel(p networkingv1.ServiceBackendPort) string {
	if p.Name != "" {
		return p.Name
	}
	if p.Number != 0 {
		return fmt.Sprintf(":%d", p.Number)
	}
	return ""
}

func kindPriority(id string) int {
	switch id {
	case resource.Deployments.ID():
		return 0
	case resource.StatefulSets.ID():
		return 1
	case resource.DaemonSets.ID():
		return 2
	case resource.CronJobs.ID():
		return 3
	case resource.Jobs.ID():
		return 4
	case resource.Pods.ID():
		return 5
	case resource.Ingresses.ID():
		return 6
	case resource.RoleBindings.ID():
		return 7
	case resource.ClusterRoleBindings.ID():
		return 8
	default:
		return 9
	}
}

func kindLabel(id string, n int) string {
	var singular, plural string
	switch id {
	case resource.Deployments.ID():
		singular, plural = "Deployment", "Deployments"
	case resource.StatefulSets.ID():
		singular, plural = "StatefulSet", "StatefulSets"
	case resource.DaemonSets.ID():
		singular, plural = "DaemonSet", "DaemonSets"
	case resource.CronJobs.ID():
		singular, plural = "CronJob", "CronJobs"
	case resource.Jobs.ID():
		singular, plural = "Job", "Jobs"
	case resource.Pods.ID():
		singular, plural = "Pod", "Pods"
	case resource.Ingresses.ID():
		singular, plural = "Ingress", "Ingresses"
	case resource.RoleBindings.ID():
		singular, plural = "RoleBinding", "RoleBindings"
	case resource.ClusterRoleBindings.ID():
		singular, plural = "ClusterRoleBinding", "ClusterRoleBindings"
	default:
		return id
	}
	if n == 1 {
		return singular
	}
	return plural
}

func dedupAndSort(in []Reference) []Reference {
	if len(in) == 0 {
		return nil
	}
	type key struct {
		kind, ns, name, rel string
	}
	seen := make(map[key]int, len(in))
	out := make([]Reference, 0, len(in))
	for _, r := range in {
		k := key{r.Ref.Kind, r.Ref.Namespace, r.Ref.Name, r.Relation}
		if idx, ok := seen[k]; ok {
			if out[idx].Detail == "" {
				out[idx].Detail = r.Detail
			}
			continue
		}
		seen[k] = len(out)
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		pi, pj := kindPriority(out[i].Ref.Kind), kindPriority(out[j].Ref.Kind)
		if pi != pj {
			return pi < pj
		}
		if out[i].Ref.Namespace != out[j].Ref.Namespace {
			return out[i].Ref.Namespace < out[j].Ref.Namespace
		}
		if out[i].Ref.Name != out[j].Ref.Name {
			return out[i].Ref.Name < out[j].Ref.Name
		}
		return out[i].Relation < out[j].Relation
	})
	return out
}
