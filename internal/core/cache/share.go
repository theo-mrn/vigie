package cache

import (
	"maps"
	"sync"
	"weak"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/types"
)

// sharer makes the pods of a controller share what they have in common:
// most of a pod comes from a template, and the decoder gives each replica
// its own copy. Cached objects are never modified, so sharing is safe.
type sharer struct {
	mu sync.Mutex
	// pods is a pod of each controller, not kept alive: its parts live as
	// long as a pod uses them.
	pods  map[types.UID]weak.Pointer[corev1.Pod]
	sweep int // the size from which dead entries are dropped
}

// transform is Transform, then sharing.
func (s *sharer) transform(obj any) (any, error) {
	obj, err := Transform(obj)
	if pod, ok := obj.(*corev1.Pod); ok && err == nil {
		s.share(pod)
	}
	return obj, err
}

func (s *sharer) share(pod *corev1.Pod) {
	var owner types.UID
	for i := range pod.OwnerReferences {
		if c := pod.OwnerReferences[i].Controller; c != nil && *c {
			owner = pod.OwnerReferences[i].UID
		}
	}
	if owner == "" {
		return
	}
	s.mu.Lock()
	model := s.pods[owner].Value()
	if model == nil {
		if s.pods == nil {
			s.pods, s.sweep = map[types.UID]weak.Pointer[corev1.Pod]{}, 1024
		}
		if len(s.pods) >= s.sweep {
			maps.DeleteFunc(s.pods, func(_ types.UID, p weak.Pointer[corev1.Pod]) bool { return p.Value() == nil })
			s.sweep = max(1024, 2*len(s.pods))
		}
		s.pods[owner] = weak.Make(pod)
	}
	s.mu.Unlock()
	if model == nil || model == pod {
		return
	}
	if maps.Equal(pod.Labels, model.Labels) {
		pod.Labels = model.Labels
	}
	if maps.Equal(pod.Annotations, model.Annotations) {
		pod.Annotations = model.Annotations
	}
	same(&pod.OwnerReferences, model.OwnerReferences)
	p, m := &pod.Spec, &model.Spec
	same(&p.NodeSelector, m.NodeSelector)
	same(&p.Affinity, m.Affinity)
	same(&p.Tolerations, m.Tolerations)
	same(&p.TopologySpreadConstraints, m.TopologySpreadConstraints)
	same(&p.SecurityContext, m.SecurityContext)
	if len(p.Volumes) == len(m.Volumes) { // each pod names its token volume
		for i := range p.Volumes {
			same(&p.Volumes[i].VolumeSource, m.Volumes[i].VolumeSource)
		}
	}
	shareContainers(p.InitContainers, m.InitContainers)
	shareContainers(p.Containers, m.Containers)
}

func shareContainers(cs, model []corev1.Container) {
	if len(cs) != len(model) {
		return
	}
	for i := range cs {
		c, m := &cs[i], &model[i]
		if c.Name != m.Name {
			continue
		}
		if c.Image == m.Image {
			c.Image = m.Image
		}
		c.Name = m.Name
		same(&c.Command, m.Command)
		same(&c.Args, m.Args)
		same(&c.Ports, m.Ports)
		same(&c.EnvFrom, m.EnvFrom)
		same(&c.Env, m.Env)
		same(&c.Resources, m.Resources)
		same(&c.VolumeMounts, m.VolumeMounts)
		same(&c.LivenessProbe, m.LivenessProbe)
		same(&c.ReadinessProbe, m.ReadinessProbe)
		same(&c.StartupProbe, m.StartupProbe)
		same(&c.Lifecycle, m.Lifecycle)
		same(&c.SecurityContext, m.SecurityContext)
	}
}

// same makes v point at the value of the model when they are equal.
func same[T any](v *T, model T) {
	if equality.Semantic.DeepEqual(*v, model) {
		*v = model
	}
}
