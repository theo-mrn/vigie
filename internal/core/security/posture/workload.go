package posture

import (
	"strconv"
	"strings"
	"sync"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

// Kind IDs handled by this package (resource.Kind.ID()).
const (
	kindPods                              = "pods"
	kindReplicationControllers            = "replicationcontrollers"
	kindDeployments                       = "deployments.apps"
	kindStatefulSets                      = "statefulsets.apps"
	kindDaemonSets                        = "daemonsets.apps"
	kindReplicaSets                       = "replicasets.apps"
	kindJobs                              = "jobs.batch"
	kindCronJobs                          = "cronjobs.batch"
	kindServices                          = "services"
	kindIngresses                         = "ingresses.networking.k8s.io"
	kindNamespaces                        = "namespaces"
	kindValidatingWebhookConfigurations   = "validatingwebhookconfigurations.admissionregistration.k8s.io"
	kindMutatingWebhookConfigurations     = "mutatingwebhookconfigurations.admissionregistration.k8s.io"
	kindValidatingAdmissionPolicies       = "validatingadmissionpolicies.admissionregistration.k8s.io"
	kindValidatingAdmissionPolicyBindings = "validatingadmissionpolicybindings.admissionregistration.k8s.io"
)

// IsWorkloadKind reports whether objects of kind k carry a pod spec that the
// pod rules check: Pods and the pod templates of Deployments, StatefulSets,
// DaemonSets, ReplicaSets, ReplicationControllers, Jobs and CronJobs.
func IsWorkloadKind(k resource.Kind) bool {
	switch k.ID() {
	case kindPods, kindDeployments, kindStatefulSets, kindDaemonSets, kindReplicaSets,
		kindReplicationControllers, kindJobs, kindCronJobs:
		return true
	}
	return false
}

// Workload is a pod spec found in a Pod or in the pod template of a
// controller. Findings on a workload target the object carrying the spec
// (the Deployment, not its pods).
type Workload struct {
	// Kind is the kind of the object carrying the spec.
	Kind resource.Kind
	// Ref identifies that object.
	Ref resource.Ref
	// Object is the metadata of that object (owner references, labels).
	Object *metav1.ObjectMeta
	// Template is the pod (template) metadata; its annotations carry the
	// legacy AppArmor profiles.
	Template *metav1.ObjectMeta
	// Spec is the pod spec. Never nil.
	Spec *corev1.PodSpec
	// Batch is true for run-to-completion workloads (Jobs, CronJobs, pods
	// owned by a Job or whose restartPolicy is not Always): probe rules skip them.
	Batch bool
	// path is the YAML path from the object root to the pod spec.
	path []string

	pssOnce  sync.Once
	pssLevel PSSLevel
	pssVs    []Violation
}

// Level returns the Pod Security Standards level of the workload (computed
// once).
func (w *Workload) Level() (PSSLevel, []Violation) {
	w.pssOnce.Do(func() { w.pssLevel, w.pssVs = Level(w.Spec, w.Template) })
	return w.pssLevel, w.pssVs
}

// memo remembers the Workload of the last object checked, so that the rules
// of one DefaultRules set extract it (and compute its PSS level) once per
// object instead of once per rule. Objects are identified by pointer: like
// informer cache objects, they must not be mutated in place.
type memo struct {
	mu   sync.Mutex
	obj  runtime.Object
	kind string
	w    *Workload
	ok   bool
}

// workload returns WorkloadOf(k, obj), from the memo when possible.
func (m *memo) workload(k resource.Kind, obj runtime.Object) (*Workload, bool) {
	if m == nil {
		return WorkloadOf(k, obj)
	}
	id := k.ID()
	m.mu.Lock()
	if m.obj == obj && m.kind == id {
		w, ok := m.w, m.ok
		m.mu.Unlock()
		return w, ok
	}
	m.mu.Unlock()
	w, ok := WorkloadOf(k, obj)
	m.mu.Lock()
	m.obj, m.kind, m.w, m.ok = obj, id, w, ok
	m.mu.Unlock()
	return w, ok
}

var (
	podPath      = []string{"spec"}
	templatePath = []string{"spec", "template", "spec"}
	cronJobPath  = []string{"spec", "jobTemplate", "spec", "template", "spec"}
)

// WorkloadOf extracts the pod spec of obj, of kind k. Typed objects and
// *unstructured.Unstructured are accepted; ok is false for other kinds.
func WorkloadOf(k resource.Kind, obj runtime.Object) (*Workload, bool) {
	if !IsWorkloadKind(k) || obj == nil {
		return nil, false
	}
	obj = Typed(k, obj)
	w := &Workload{Kind: k}
	if !matchesKind(k.ID(), obj) {
		return nil, false
	}
	switch o := obj.(type) {
	case *corev1.Pod:
		w.Object, w.Template, w.Spec, w.path = &o.ObjectMeta, &o.ObjectMeta, &o.Spec, podPath
		w.Batch = o.Spec.RestartPolicy == corev1.RestartPolicyNever || o.Spec.RestartPolicy == corev1.RestartPolicyOnFailure
		for _, or := range o.OwnerReferences {
			if or.Kind == "Job" {
				w.Batch = true
			}
		}
	case *appsv1.Deployment:
		w.Object, w.Template, w.Spec, w.path = &o.ObjectMeta, &o.Spec.Template.ObjectMeta, &o.Spec.Template.Spec, templatePath
	case *appsv1.StatefulSet:
		w.Object, w.Template, w.Spec, w.path = &o.ObjectMeta, &o.Spec.Template.ObjectMeta, &o.Spec.Template.Spec, templatePath
	case *appsv1.DaemonSet:
		w.Object, w.Template, w.Spec, w.path = &o.ObjectMeta, &o.Spec.Template.ObjectMeta, &o.Spec.Template.Spec, templatePath
	case *appsv1.ReplicaSet:
		w.Object, w.Template, w.Spec, w.path = &o.ObjectMeta, &o.Spec.Template.ObjectMeta, &o.Spec.Template.Spec, templatePath
	case *corev1.ReplicationController:
		if o.Spec.Template == nil {
			return nil, false
		}
		w.Object, w.Template, w.Spec, w.path = &o.ObjectMeta, &o.Spec.Template.ObjectMeta, &o.Spec.Template.Spec, templatePath
	case *batchv1.Job:
		w.Object, w.Template, w.Spec, w.path = &o.ObjectMeta, &o.Spec.Template.ObjectMeta, &o.Spec.Template.Spec, templatePath
		w.Batch = true
	case *batchv1.CronJob:
		w.Object, w.Template, w.Spec, w.path = &o.ObjectMeta, &o.Spec.JobTemplate.Spec.Template.ObjectMeta,
			&o.Spec.JobTemplate.Spec.Template.Spec, cronJobPath
		w.Batch = true
	default:
		return nil, false
	}
	w.Ref = resource.Ref{Kind: k.ID(), Namespace: w.Object.Namespace, Name: w.Object.Name, UID: w.Object.UID}
	return w, true
}

// matchesKind reports whether the Go type of obj is the one of kind id.
func matchesKind(id string, obj runtime.Object) bool {
	switch obj.(type) {
	case *corev1.Pod:
		return id == kindPods
	case *appsv1.Deployment:
		return id == kindDeployments
	case *appsv1.StatefulSet:
		return id == kindStatefulSets
	case *appsv1.DaemonSet:
		return id == kindDaemonSets
	case *appsv1.ReplicaSet:
		return id == kindReplicaSets
	case *corev1.ReplicationController:
		return id == kindReplicationControllers
	case *batchv1.Job:
		return id == kindJobs
	case *batchv1.CronJob:
		return id == kindCronJobs
	}
	return false
}

// Typed converts an *unstructured.Unstructured of a kind known to this
// package (workloads, Services, Ingresses, Namespaces) to its typed form.
// Any other object, or a failed conversion, is returned unchanged. It is a
// security.Normalizer, meant for security.WithNormalizer.
func Typed(k resource.Kind, obj runtime.Object) runtime.Object {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return obj
	}
	var typed runtime.Object
	switch k.ID() {
	case kindPods:
		typed = &corev1.Pod{}
	case kindDeployments:
		typed = &appsv1.Deployment{}
	case kindStatefulSets:
		typed = &appsv1.StatefulSet{}
	case kindDaemonSets:
		typed = &appsv1.DaemonSet{}
	case kindReplicaSets:
		typed = &appsv1.ReplicaSet{}
	case kindReplicationControllers:
		typed = &corev1.ReplicationController{}
	case kindJobs:
		typed = &batchv1.Job{}
	case kindCronJobs:
		typed = &batchv1.CronJob{}
	case kindServices:
		typed = &corev1.Service{}
	case kindIngresses:
		typed = &networkingv1.Ingress{}
	case kindNamespaces:
		typed = &corev1.Namespace{}
	case kindValidatingWebhookConfigurations:
		typed = &admissionv1.ValidatingWebhookConfiguration{}
	case kindMutatingWebhookConfigurations:
		typed = &admissionv1.MutatingWebhookConfiguration{}
	case kindValidatingAdmissionPolicies:
		typed = &admissionv1.ValidatingAdmissionPolicy{}
	case kindValidatingAdmissionPolicyBindings:
		typed = &admissionv1.ValidatingAdmissionPolicyBinding{}
	default:
		return obj
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.UnstructuredContent(), typed); err != nil {
		return obj
	}
	return typed
}

var _ security.Normalizer = Typed

// container is a flattened view of a container, init container or
// ephemeral container.
type container struct {
	list    string // "containers", "initContainers", "ephemeralContainers"
	index   int
	name    string
	image   string
	sc      *corev1.SecurityContext
	ports   []corev1.ContainerPort
	env     []corev1.EnvVar
	envFrom []corev1.EnvFromSource
	res     corev1.ResourceRequirements
	live    *corev1.Probe
	ready   *corev1.Probe
	mounts  []corev1.VolumeMount
	// sidecar is true for init containers with restartPolicy Always.
	sidecar bool
}

// field returns the path of a field of the container, relative to the pod:
// "spec.containers[0].securityContext.privileged".
func (c *container) field(sub string) string {
	p := "spec." + c.list + "[" + strconv.Itoa(c.index) + "]"
	if sub != "" {
		p += "." + sub
	}
	return p
}

// main reports whether the container is a regular, long-running container.
func (c *container) main() bool { return c.list == "containers" }

// visitContainers calls fn for every container of spec: init containers,
// then containers, then ephemeral containers. c is passed by value so the
// visit does not allocate.
func visitContainers(spec *corev1.PodSpec, fn func(c container)) {
	var c container
	for i := range spec.InitContainers {
		k := &spec.InitContainers[i]
		c = container{
			list: "initContainers", index: i, name: k.Name, image: k.Image, sc: k.SecurityContext,
			ports: k.Ports, env: k.Env, envFrom: k.EnvFrom, res: k.Resources, live: k.LivenessProbe,
			ready: k.ReadinessProbe, mounts: k.VolumeMounts,
			sidecar: k.RestartPolicy != nil && *k.RestartPolicy == corev1.ContainerRestartPolicyAlways,
		}
		fn(c)
	}
	for i := range spec.Containers {
		k := &spec.Containers[i]
		c = container{
			list: "containers", index: i, name: k.Name, image: k.Image, sc: k.SecurityContext,
			ports: k.Ports, env: k.Env, envFrom: k.EnvFrom, res: k.Resources, live: k.LivenessProbe,
			ready: k.ReadinessProbe, mounts: k.VolumeMounts,
		}
		fn(c)
	}
	for i := range spec.EphemeralContainers {
		k := &spec.EphemeralContainers[i].EphemeralContainerCommon
		c = container{
			list: "ephemeralContainers", index: i, name: k.Name, image: k.Image, sc: k.SecurityContext,
			ports: k.Ports, env: k.Env, envFrom: k.EnvFrom, mounts: k.VolumeMounts,
		}
		fn(c)
	}
}

// isWindows reports whether the pod declares the Windows OS (some restricted
// checks are Linux-only).
func isWindows(spec *corev1.PodSpec) bool {
	return spec.OS != nil && spec.OS.Name == corev1.Windows
}

// patch is a YAML fragment to set on one container, used to build fixes.
type patch struct {
	list  string
	name  string
	lines []string // YAML lines relative to the container item (no indentation)
}

// fix renders a remediation as valid YAML: comment lines followed by the
// pod-spec-relative body placed under the workload's path.
func (w *Workload) fix(comment string, body []string) string {
	var b strings.Builder
	for _, l := range strings.Split(comment, "\n") {
		b.WriteString("# ")
		b.WriteString(l)
		b.WriteByte('\n')
	}
	indent := ""
	for _, p := range w.path {
		b.WriteString(indent + p + ":\n")
		indent += "  "
	}
	for _, l := range body {
		b.WriteString(indent + l + "\n")
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// containerFix renders container patches grouped by list, as a pod-spec
// relative body.
func containerBody(patches []patch) []string {
	var body []string
	for _, list := range []string{"initContainers", "containers", "ephemeralContainers"} {
		header := false
		for _, p := range patches {
			if p.list != list {
				continue
			}
			if !header {
				body = append(body, list+":")
				header = true
			}
			body = append(body, "  - name: "+p.name)
			for _, l := range p.lines {
				body = append(body, "    "+l)
			}
		}
	}
	return body
}

// quoteList renders names as `"a", "b"`.
func quoteList(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = strconv.Quote(n)
	}
	return strings.Join(q, ", ")
}

// containerWord is "container" or "containers".
func containerWord(n int) string {
	if n == 1 {
		return "container"
	}
	return "containers"
}

// containerTitle is "Container" or "Containers".
func containerTitle(n int) string {
	if n == 1 {
		return "Container"
	}
	return "Containers"
}

// agree picks the verb form matching n subjects.
func agree(n int, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}

// maxSev returns the highest of two severities.
func maxSev(a, b security.Severity) security.Severity { return max(a, b) }

// AppName returns the name of the top-level workload a pod spec belongs
// to, for remediations that suggest a name (a dedicated ServiceAccount…).
// It follows the owner chain from the object's own metadata, without
// looking other objects up:
//   - a pod (or ReplicaSet) owned by a ReplicaSet created by a Deployment
//     → the Deployment ("risky-54b768fcc8-ngrf5" → "risky"), recognized by
//     the pod-template-hash suffix of the ReplicaSet name;
//   - a ReplicaSet owned by a Deployment, a Job owned by a CronJob → the owner;
//   - a pod owned by a Job created by a CronJob → the CronJob, recognized
//     by the scheduled-time suffix of the Job name ("backup-29012345");
//   - a pod owned by any other controller (StatefulSet, DaemonSet, Job…) → it;
//   - otherwise the object's own name ("app" when empty).
func (w *Workload) AppName() string {
	name := w.Ref.Name
	if w.Object != nil {
		if n := appName(w.Kind.ID(), w.Object); n != "" {
			name = n
		}
	}
	if name == "" {
		return "app"
	}
	return name
}

// podTemplateHashLabel is the label Deployments put on their ReplicaSets
// and pods; ReplicaSet names end with "-<hash>".
const podTemplateHashLabel = "pod-template-hash"

func appName(kindID string, m *metav1.ObjectMeta) string {
	or := controllerRef(m)
	switch kindID {
	case kindPods:
		if or == nil {
			return m.Name
		}
		switch or.Kind {
		case "ReplicaSet":
			return trimHash(or.Name, m.Labels[podTemplateHashLabel])
		case "Job":
			return trimCronSuffix(or.Name)
		}
		return or.Name
	case kindReplicaSets:
		if or != nil && or.Kind == "Deployment" {
			return or.Name
		}
		return trimHash(m.Name, m.Labels[podTemplateHashLabel])
	case kindJobs:
		if or != nil && or.Kind == "CronJob" {
			return or.Name
		}
	}
	return m.Name
}

// controllerRef returns the controller owner reference (or the first owner).
func controllerRef(m *metav1.ObjectMeta) *metav1.OwnerReference {
	for i := range m.OwnerReferences {
		if c := m.OwnerReferences[i].Controller; c != nil && *c {
			return &m.OwnerReferences[i]
		}
	}
	if len(m.OwnerReferences) > 0 {
		return &m.OwnerReferences[0]
	}
	return nil
}

// trimHash removes a "-<pod-template-hash>" suffix.
func trimHash(name, hash string) string {
	if hash != "" {
		if base, ok := strings.CutSuffix(name, "-"+hash); ok && base != "" {
			return base
		}
	}
	return name
}

// minCronSuffix is the minimal length of the scheduled-time suffix the
// CronJob controller appends to Job names (minutes since the epoch: 8 digits
// until the year 2160).
const minCronSuffix = 8

// trimCronSuffix removes the "-<scheduled minutes>" suffix the CronJob
// controller gives its Jobs.
func trimCronSuffix(name string) string {
	i := strings.LastIndexByte(name, '-')
	if i <= 0 || len(name)-i-1 < minCronSuffix {
		return name
	}
	for _, c := range name[i+1:] {
		if c < '0' || c > '9' {
			return name
		}
	}
	return name[:i]
}
