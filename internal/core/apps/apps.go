// Package apps groups the objects of a namespace by application: a
// workload (Deployment, StatefulSet, DaemonSet, or any other top-level
// controller of pods) with its pods, what leads to it (Ingresses, routes,
// Services), what it uses (ConfigMaps, Secrets, claims, other Services),
// its worst problem and what happened to it recently.
//
// Build is a pure function of cached objects: no I/O. What an application
// calls is not known to Kubernetes: those links come from the host names in
// the environment of its containers, and are marked as guessed.
package apps

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// App is one application.
type App struct {
	Ref resource.Ref
	// Image is the image of the first container.
	Image          string
	Ready, Desired int
	Pods           []Pod
	// Problem is the worst problem of the workload or its pods (nil: none).
	Problem *problems.Problem
	Uses    []Link
	// Marks are the recent changes and warnings, oldest first.
	Marks []Mark
	// Spans are the periods with a problem, oldest first; a zero To means
	// it still lasts.
	Spans   []Span
	Created time.Time
}

// Severity is that of the worst problem (0: none).
func (a *App) Severity() problems.Severity {
	if a.Problem == nil {
		return 0
	}
	return a.Problem.Severity
}

// Pod is a pod of an application.
type Pod struct {
	Ref      resource.Ref
	Ready    bool
	Severity problems.Severity // of its problem (0: none)
	Status   string            // short problem label, "" when there is none
	Restarts int32
}

// Link goes from an application to something it uses.
type Link struct {
	Ref resource.Ref
	// Guessed links come from a host name in the environment (Via names the
	// variable), not from a reference Kubernetes knows.
	Guessed bool
	Via     string
}

// MarkKind is what a mark is about.
type MarkKind int

// Kinds of marks.
const (
	MarkRollout MarkKind = iota
	MarkRestart
	MarkWarning
)

// Mark is something that happened to an application.
type Mark struct {
	At     time.Time
	Kind   MarkKind
	Text   string
	Detail string
}

// Span is a period with a problem.
type Span struct {
	From, To time.Time
	Severity problems.Severity
	Status   string
}

// Service is a Service and the applications it selects.
type Service struct {
	Ref  resource.Ref
	Type string
	// Apps are indexes in Report.Apps.
	Apps []int
}

// Entry is a way in from outside: an Ingress, an HTTPRoute, or a
// LoadBalancer or NodePort Service.
type Entry struct {
	Ref   resource.Ref
	Hosts []string
	// Services are indexes in Report.Services.
	Services []int
}

// Period is a time range.
type Period struct{ From, To time.Time }

// Report is every application of a namespace, the ones in trouble first.
type Report struct {
	Apps     []App
	Services []Service
	Entries  []Entry
	// Loose counts the pods outside any application (jobs, bare pods).
	Loose int
	// Observed are the periods Vigie watched this namespace: outside them
	// the state of an application is unknown, not good.
	Observed []Period
}

// Input is the snapshot to group. Every list is optional.
type Input struct {
	Pods         []*corev1.Pod
	ReplicaSets  []*appsv1.ReplicaSet
	Deployments  []*appsv1.Deployment
	StatefulSets []*appsv1.StatefulSet
	DaemonSets   []*appsv1.DaemonSet
	Services     []*corev1.Service
	Ingresses    []*networkingv1.Ingress
	HTTPRoutes   []*unstructured.Unstructured
	Events       []*corev1.Event
	Problems     []problems.Problem
}

// Key identifies an object without its UID (events and owners may lack it).
func Key(r resource.Ref) string { return r.Kind + "/" + r.Namespace + "/" + r.Name }

type builder struct {
	apps  []App
	index map[string]int // Key → apps
	// tmpl and podLabels are the pod template of each application.
	tmpl      []*corev1.PodSpec
	podLabels []map[string]string
	podApp    map[string]int // namespace/name → apps
}

// Build groups the objects of in.
func Build(in Input) Report {
	b := &builder{index: map[string]int{}, podApp: map[string]int{}}
	for _, d := range in.Deployments {
		b.add(resource.Deployments, d, replicas(d.Spec.Replicas), int(d.Status.ReadyReplicas), &d.Spec.Template)
	}
	for _, s := range in.StatefulSets {
		b.add(resource.StatefulSets, s, replicas(s.Spec.Replicas), int(s.Status.ReadyReplicas), &s.Spec.Template)
	}
	for _, d := range in.DaemonSets {
		b.add(resource.DaemonSets, d, int(d.Status.DesiredNumberScheduled), int(d.Status.NumberReady), &d.Spec.Template)
	}
	rep := Report{Loose: b.pods(in)}
	b.rollouts(in.ReplicaSets)
	b.events(in.Events)

	order := make([]int, len(b.apps))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(i, j int) int { return compare(&b.apps[i], &b.apps[j]) })
	pos := make([]int, len(order))
	rep.Apps = make([]App, len(order))
	for to, from := range order {
		rep.Apps[to], pos[from] = b.apps[from], to
	}
	b.network(in, pos, &rep)
	return rep
}

// compare puts the worst first, then sorts by namespace and name.
func compare(a, b *App) int {
	return cmp.Or(cmp.Compare(b.Severity(), a.Severity()),
		cmp.Compare(a.Ref.Namespace, b.Ref.Namespace), cmp.Compare(a.Ref.Name, b.Ref.Name), cmp.Compare(a.Ref.Kind, b.Ref.Kind))
}

func (b *builder) add(k resource.Kind, o metav1.Object, desired, ready int, t *corev1.PodTemplateSpec) {
	r := resource.Ref{Kind: k.ID(), Namespace: o.GetNamespace(), Name: o.GetName(), UID: o.GetUID()}
	b.append(App{Ref: r, Desired: desired, Ready: ready, Created: o.GetCreationTimestamp().Time}, &t.Spec, t.Labels)
}

func (b *builder) append(a App, spec *corev1.PodSpec, lbls map[string]string) int {
	if len(spec.Containers) > 0 {
		a.Image = spec.Containers[0].Image
	}
	a.Uses = uses(a.Ref.Namespace, spec)
	i := len(b.apps)
	b.index[Key(a.Ref)] = i
	b.apps = append(b.apps, a)
	b.tmpl, b.podLabels = append(b.tmpl, spec), append(b.podLabels, lbls)
	return i
}

// pods attaches the pods and the problems, and returns how many pods belong
// to no application.
func (b *builder) pods(in Input) (loose int) {
	rsOwner := map[types.UID]resource.Ref{}
	for _, rs := range in.ReplicaSets {
		if o, ok := controller(rs); ok {
			rsOwner[rs.UID] = o
		}
	}
	byPod := map[string]*problems.Problem{}
	for i := range in.Problems {
		if p := &in.Problems[i]; p.Ref.Kind == resource.Pods.ID() {
			byPod[p.Ref.Namespace+"/"+p.Ref.Name] = p
		}
	}
	for _, p := range in.Pods {
		o, ok := controller(p)
		if up, found := rsOwner[o.UID]; ok && found {
			o = up
		}
		if !ok || o.Kind == resource.Jobs.ID() || o.Kind == resource.CronJobs.ID() || o.Kind == resource.Nodes.ID() {
			loose++
			continue
		}
		i, known := b.index[Key(o)]
		if !known { // an operator's resource: its pods are all we know of it
			i = b.append(App{Ref: o, Desired: -1, Created: p.CreationTimestamp.Time}, &p.Spec, p.Labels)
		}
		a := &b.apps[i]
		pod := Pod{Ref: resource.Ref{Kind: resource.Pods.ID(), Namespace: p.Namespace, Name: p.Name, UID: p.UID}, Ready: podReady(p)}
		for _, cs := range p.Status.ContainerStatuses {
			pod.Restarts += cs.RestartCount
			if t := cs.LastTerminationState.Terminated; t != nil && !t.FinishedAt.IsZero() {
				a.Marks = append(a.Marks, Mark{At: t.FinishedAt.Time, Kind: MarkRestart, Text: p.Name + " restarted",
					Detail: fmt.Sprintf("%s: %s (exit %d)", cs.Name, cmp.Or(t.Reason, "terminated"), t.ExitCode)})
			}
		}
		if pr := byPod[p.Namespace+"/"+p.Name]; pr != nil {
			pod.Severity, pod.Status = pr.Severity, pr.Status
		}
		if a.Desired < 0 {
			a.Desired--
			if pod.Ready {
				a.Ready++
			}
		}
		a.Pods = append(a.Pods, pod)
		b.podApp[p.Namespace+"/"+p.Name] = i
	}
	for i := range b.apps {
		a := &b.apps[i]
		if a.Desired < 0 { // counted down from -1, one per pod
			a.Desired = -a.Desired - 1
		}
		slices.SortFunc(a.Pods, func(x, y Pod) int {
			return cmp.Or(cmp.Compare(y.Severity, x.Severity), cmp.Compare(x.Ref.Name, y.Ref.Name))
		})
	}
	for i := range in.Problems {
		p := &in.Problems[i]
		j, ok := b.appOf(p)
		if !ok {
			continue
		}
		if cur := b.apps[j].Problem; cur == nil || p.Severity > cur.Severity {
			b.apps[j].Problem = p
		}
	}
	return loose
}

func (b *builder) appOf(p *problems.Problem) (int, bool) {
	if p.Owner != nil {
		i, ok := b.index[Key(*p.Owner)]
		return i, ok
	}
	if i, ok := b.index[Key(p.Ref)]; ok {
		return i, true
	}
	if p.Ref.Kind == resource.Pods.ID() {
		i, ok := b.podApp[p.Ref.Namespace+"/"+p.Ref.Name]
		return i, ok
	}
	return 0, false
}

// rollouts marks the creation of the ReplicaSets of each Deployment, with
// the image change when there is one.
func (b *builder) rollouts(all []*appsv1.ReplicaSet) {
	of := map[int][]*appsv1.ReplicaSet{}
	for _, rs := range all {
		if o, ok := controller(rs); ok {
			if i, ok := b.index[Key(o)]; ok {
				of[i] = append(of[i], rs)
			}
		}
	}
	for i, list := range of {
		slices.SortFunc(list, func(x, y *appsv1.ReplicaSet) int { return x.CreationTimestamp.Compare(y.CreationTimestamp.Time) })
		for j, rs := range list {
			m := Mark{At: rs.CreationTimestamp.Time, Kind: MarkRollout, Text: "New version rolled out"}
			if rev := rs.Annotations["deployment.kubernetes.io/revision"]; rev != "" {
				m.Text = "Revision " + rev + " rolled out"
			}
			if j > 0 {
				m.Detail = imageChange(&list[j-1].Spec.Template.Spec, &rs.Spec.Template.Spec)
			}
			b.apps[i].Marks = append(b.apps[i].Marks, m)
		}
	}
}

func imageChange(old, cur *corev1.PodSpec) string {
	for _, c := range cur.Containers {
		for _, o := range old.Containers {
			if o.Name == c.Name && o.Image != c.Image {
				return "image " + shortImage(o.Image) + " to " + shortImage(c.Image)
			}
		}
	}
	return "same images, other settings"
}

// shortImage is the image without its registry and path: "api:1.14.2".
func shortImage(s string) string {
	name, digest, pinned := strings.Cut(s[strings.LastIndexByte(s, '/')+1:], "@")
	if pinned && !strings.Contains(name, ":") {
		return name + "@" + digest[:min(len(digest), 15)]
	}
	return name
}

// events marks the warnings about the workloads and their pods.
func (b *builder) events(all []*corev1.Event) {
	byKind := map[string]int{} // "deployments/ns/name"
	for i := range b.apps {
		r := b.apps[i].Ref
		plural, _, _ := strings.Cut(r.Kind, ".")
		byKind[plural+"/"+r.Namespace+"/"+r.Name] = i
	}
	for _, e := range all {
		if e.Type != corev1.EventTypeWarning {
			continue
		}
		o := e.InvolvedObject
		i, ok := b.podApp[o.Namespace+"/"+o.Name]
		if o.Kind != "Pod" || !ok {
			if i, ok = byKind[strings.ToLower(o.Kind)+"s/"+o.Namespace+"/"+o.Name]; !ok {
				continue
			}
		}
		first, last, n := eventSpan(e)
		m := Mark{At: first, Kind: MarkWarning, Text: e.Reason, Detail: strings.Join(strings.Fields(e.Message), " ")}
		if n > 1 {
			m.Detail += fmt.Sprintf(" (×%d, last %s)", n, last.Local().Format("15:04"))
		}
		b.apps[i].Marks = append(b.apps[i].Marks, m)
	}
	for i := range b.apps {
		slices.SortStableFunc(b.apps[i].Marks, func(x, y Mark) int { return x.At.Compare(y.At) })
	}
}

func eventSpan(e *corev1.Event) (first, last time.Time, count int32) {
	first, last, count = e.FirstTimestamp.Time, e.LastTimestamp.Time, e.Count
	if first.IsZero() {
		first = e.EventTime.Time
	}
	if first.IsZero() {
		first = e.CreationTimestamp.Time
	}
	if e.Series != nil {
		last, count = e.Series.LastObservedTime.Time, e.Series.Count
	}
	if last.IsZero() {
		last = first
	}
	return first, last, count
}

// network fills the services, the entries and the guessed calls. pos maps
// builder indexes to report indexes.
func (b *builder) network(in Input, pos []int, rep *Report) {
	byName := map[string]int{} // namespace/name → rep.Services
	for _, s := range in.Services {
		out := Service{Ref: ref(resource.Services, s), Type: string(s.Spec.Type)}
		if len(s.Spec.Selector) > 0 {
			sel := labels.SelectorFromSet(s.Spec.Selector)
			for i := range b.apps {
				if b.apps[i].Ref.Namespace == s.Namespace && sel.Matches(labels.Set(b.podLabels[i])) {
					out.Apps = append(out.Apps, pos[i])
				}
			}
			slices.Sort(out.Apps)
		}
		i := len(rep.Services)
		byName[s.Namespace+"/"+s.Name] = i
		rep.Services = append(rep.Services, out)
		if s.Spec.Type == corev1.ServiceTypeLoadBalancer || s.Spec.Type == corev1.ServiceTypeNodePort {
			e := Entry{Ref: out.Ref, Services: []int{i}}
			for _, lb := range s.Status.LoadBalancer.Ingress {
				e.Hosts = append(e.Hosts, cmp.Or(lb.Hostname, lb.IP))
			}
			rep.Entries = append(rep.Entries, e)
		}
	}
	for _, ing := range in.Ingresses {
		e := Entry{Ref: ref(resource.Ingresses, ing)}
		backend := func(s *networkingv1.IngressServiceBackend) {
			if s != nil {
				e.to(byName, ing.Namespace, s.Name)
			}
		}
		if d := ing.Spec.DefaultBackend; d != nil {
			backend(d.Service)
		}
		for _, r := range ing.Spec.Rules {
			if r.Host != "" && !slices.Contains(e.Hosts, r.Host) {
				e.Hosts = append(e.Hosts, r.Host)
			}
			if r.HTTP != nil {
				for _, p := range r.HTTP.Paths {
					backend(p.Backend.Service)
				}
			}
		}
		rep.Entries = append(rep.Entries, e)
	}
	for _, u := range in.HTTPRoutes {
		e := Entry{Ref: resource.Ref{Kind: resource.HTTPRouteKindID, Namespace: u.GetNamespace(), Name: u.GetName(), UID: u.GetUID()}}
		e.Hosts, _, _ = unstructured.NestedStringSlice(u.Object, "spec", "hostnames")
		rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules")
		for _, r := range rules {
			rm, _ := r.(map[string]any)
			refs, _ := rm["backendRefs"].([]any)
			for _, x := range refs {
				bm, _ := x.(map[string]any)
				kind, _ := bm["kind"].(string)
				name, _ := bm["name"].(string)
				ns, _ := bm["namespace"].(string)
				if kind == "" || kind == "Service" {
					e.to(byName, cmp.Or(ns, u.GetNamespace()), name)
				}
			}
		}
		rep.Entries = append(rep.Entries, e)
	}
	for i := range b.apps {
		a := &rep.Apps[pos[i]]
		for _, c := range b.tmpl[i].Containers {
			for _, env := range c.Env {
				for _, host := range hosts(env.Name, env.Value) {
					j, ok := byName[serviceKey(host, a.Ref.Namespace)]
					if !ok || slices.Contains(rep.Services[j].Apps, pos[i]) {
						continue // unknown, or the application itself
					}
					l := Link{Ref: rep.Services[j].Ref, Guessed: true, Via: env.Name}
					if !slices.ContainsFunc(a.Uses, func(u Link) bool { return u.Ref == l.Ref }) {
						a.Uses = append(a.Uses, l)
					}
				}
			}
		}
	}
}

func (e *Entry) to(byName map[string]int, ns, name string) {
	if i, ok := byName[ns+"/"+name]; ok && !slices.Contains(e.Services, i) {
		e.Services = append(e.Services, i)
	}
}

// hosts are the host names in the value of an environment variable:
// "postgres:5432", "http://api.shop:80/v1", "k1:9092,k2:9092". A bare word
// only counts when the variable is about an address (DB_HOST), or any
// value equal to a Service name ("api") would draw a link.
func hosts(name, value string) []string {
	if value == "" || len(value) > 2048 {
		return nil
	}
	name = strings.ToUpper(name)
	named := slices.ContainsFunc([]string{"HOST", "ADDR", "URL", "URI", "ENDPOINT", "SERVER", "BROKER", "DSN", "SERVICE"},
		func(w string) bool { return strings.Contains(name, w) })
	var out []string
	for _, part := range strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
		_, rest, isURL := strings.Cut(part, "://")
		if !isURL {
			rest = part
		}
		rest, _, _ = strings.Cut(rest, "/")
		rest = rest[strings.LastIndexByte(rest, '@')+1:] // never keep credentials
		host, port, hasPort := strings.Cut(rest, ":")
		if host == "" || (hasPort && strings.Trim(port, "0123456789") != "") {
			continue
		}
		if isURL || hasPort || named {
			out = append(out, strings.ToLower(host))
		}
	}
	return out
}

// serviceKey is the namespace/name a cluster DNS name stands for: "db",
// "db.shop", "db.shop.svc.cluster.local". Other hosts match no Service.
func serviceKey(host, ns string) string {
	p := strings.Split(host, ".")
	switch {
	case len(p) == 1:
		return ns + "/" + p[0]
	case len(p) == 2 || p[2] == "svc":
		return p[1] + "/" + p[0]
	}
	return ""
}

// uses lists the ConfigMaps, Secrets and claims a pod references.
func uses(ns string, spec *corev1.PodSpec) []Link {
	var out []Link
	add := func(k resource.Kind, name, via string) {
		r := resource.Ref{Kind: k.ID(), Namespace: ns, Name: name}
		if name != "" && !slices.ContainsFunc(out, func(l Link) bool { return l.Ref == r }) {
			out = append(out, Link{Ref: r, Via: via})
		}
	}
	for _, v := range spec.Volumes {
		switch {
		case v.PersistentVolumeClaim != nil:
			add(resource.PersistentVolumeClaims, v.PersistentVolumeClaim.ClaimName, "volume")
		case v.Secret != nil:
			add(resource.Secrets, v.Secret.SecretName, "volume")
		case v.ConfigMap != nil:
			add(resource.ConfigMaps, v.ConfigMap.Name, "volume")
		case v.Projected != nil:
			for _, s := range v.Projected.Sources {
				if s.Secret != nil {
					add(resource.Secrets, s.Secret.Name, "volume")
				}
				if s.ConfigMap != nil {
					add(resource.ConfigMaps, s.ConfigMap.Name, "volume")
				}
			}
		}
	}
	for _, c := range slices.Concat(spec.InitContainers, spec.Containers) {
		for _, f := range c.EnvFrom {
			if f.SecretRef != nil {
				add(resource.Secrets, f.SecretRef.Name, "env")
			}
			if f.ConfigMapRef != nil {
				add(resource.ConfigMaps, f.ConfigMapRef.Name, "env")
			}
		}
		for _, e := range c.Env {
			if e.ValueFrom == nil {
				continue
			}
			if s := e.ValueFrom.SecretKeyRef; s != nil {
				add(resource.Secrets, s.Name, e.Name)
			}
			if m := e.ValueFrom.ConfigMapKeyRef; m != nil {
				add(resource.ConfigMaps, m.Name, e.Name)
			}
		}
	}
	return out
}

func ref(k resource.Kind, o metav1.Object) resource.Ref {
	return resource.Ref{Kind: k.ID(), Namespace: o.GetNamespace(), Name: o.GetName(), UID: o.GetUID()}
}

// controller is the controller owner of an object.
func controller(o metav1.Object) (resource.Ref, bool) {
	r := problems.ControllerRef(o.GetNamespace(), o.GetOwnerReferences())
	if r == nil {
		return resource.Ref{}, false
	}
	return *r, true
}

func replicas(n *int32) int {
	if n == nil {
		return 1
	}
	return int(*n)
}

func podReady(p *corev1.Pod) bool {
	return slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}
