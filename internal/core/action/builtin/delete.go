package builtin

import (
	"context"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// maxConsequenceLookups bounds the per-object API lookups of a delete
// preview (the preview has a short timeout).
const maxConsequenceLookups = 10

// systemNamespaces get an extra warning when deleted.
var systemNamespaces = map[string]bool{
	"default": true, "kube-system": true, "kube-public": true, "kube-node-lease": true,
}

// deleteAction deletes objects of any kind with the delete verb, with
// background propagation (dependents go through the garbage collector).
type deleteAction struct{ env *env }

func (a *deleteAction) Descriptor() action.Descriptor {
	return descriptor(action.Descriptor{
		ID: IDDelete, Title: "Delete", Key: "d", Destructive: true, Writes: true, Multi: true,
	})
}

func (a *deleteAction) Applies(k resource.Kind) bool { return isAPIKind(k) && k.Can("delete") }

func (a *deleteAction) Preview(ctx context.Context, t action.Target) (action.Preview, error) {
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return action.Preview{}, err
	}
	var b strings.Builder
	writeDeleteHeader(&b, "Delete", t)
	for i, r := range t.Refs {
		line := "  • " + refLabel(r)
		if i < maxConsequenceLookups {
			if c := consequences(ctx, sess, t.Kind, r); c != "" {
				line += ": " + c
			}
		}
		b.WriteString(line + "\n")
	}
	if len(t.Refs) > maxConsequenceLookups {
		fmt.Fprintf(&b, "  (consequences shown for the first %d objects only)\n", maxConsequenceLookups)
	}
	b.WriteString("Dependents are deleted in the background by the garbage collector.\nThis cannot be undone.")
	return action.Preview{Summary: b.String()}, nil
}

func (a *deleteAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	return deleteRefs(ctx, a.env, t, metav1.DeleteOptions{PropagationPolicy: ptr.To(metav1.DeletePropagationBackground)})
}

// deleteForceAction deletes pods with a zero grace period.
type deleteForceAction struct{ env *env }

func (a *deleteForceAction) Descriptor() action.Descriptor {
	return descriptor(action.Descriptor{
		ID: IDDeleteForce, Title: "Force delete (no grace period)", Destructive: true, Writes: true, Multi: true,
	})
}

func (a *deleteForceAction) Applies(k resource.Kind) bool {
	return is(k, resource.Pods) && k.Can("delete")
}

func (a *deleteForceAction) Preview(ctx context.Context, t action.Target) (action.Preview, error) {
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return action.Preview{}, err
	}
	var b strings.Builder
	writeDeleteHeader(&b, "FORCE delete", t)
	for i, r := range t.Refs {
		line := "  • " + refLabel(r)
		if i < maxConsequenceLookups {
			if c := consequences(ctx, sess, t.Kind, r); c != "" {
				line += ": " + c
			}
		}
		b.WriteString(line + "\n")
	}
	b.WriteString("WARNING: the API object is removed immediately, without waiting for the kubelet to stop the containers.\n" +
		"They may keep running on the node, and a StatefulSet may start a second pod with the same identity.\n" +
		"Use only for pods stuck in Terminating on a lost node.")
	return action.Preview{Summary: b.String()}, nil
}

func (a *deleteForceAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	return deleteRefs(ctx, a.env, t, metav1.DeleteOptions{
		GracePeriodSeconds: ptr.To[int64](0),
		PropagationPolicy:  ptr.To(metav1.DeletePropagationBackground),
	})
}

func writeDeleteHeader(b *strings.Builder, verb string, t action.Target) {
	if len(t.Refs) == 1 {
		fmt.Fprintf(b, "%s %s %s (context %s):\n", verb, kindLabel(t.Kind), refLabel(t.Refs[0]), t.Context)
		return
	}
	fmt.Fprintf(b, "%s %d %s (context %s):\n", verb, len(t.Refs), t.Kind.GVR.Resource, t.Context)
}

// deleteRefs deletes every ref through the dynamic client (any kind,
// CRDs included) and reports partial failures.
func deleteRefs(ctx context.Context, e *env, t action.Target, opts metav1.DeleteOptions) (action.Result, error) {
	sess, err := e.session(ctx, t)
	if err != nil {
		return action.Result{}, err
	}
	dyn := sess.Dynamic()
	if dyn == nil {
		return action.Result{}, errors.New("delete is not available for this session (no dynamic client)")
	}
	var errs []error
	deleted := 0
	for _, r := range t.Refs {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		rctx, cancel := withTimeout(ctx)
		var derr error
		if t.Kind.Namespaced {
			derr = dyn.Resource(t.Kind.GVR).Namespace(r.Namespace).Delete(rctx, r.Name, opts)
		} else {
			derr = dyn.Resource(t.Kind.GVR).Delete(rctx, r.Name, opts)
		}
		cancel()
		if derr != nil {
			errs = append(errs, friendly(derr, op{verb: "delete", resource: t.Kind.GVR.Resource, namespace: r.Namespace, name: r.Name}))
			continue
		}
		deleted++
	}
	msg := deletedMessage(t, deleted)
	if len(errs) > 0 {
		if len(t.Refs) > 1 {
			return action.Result{Message: msg}, fmt.Errorf("deleted %d of %d %s: %w", deleted, len(t.Refs), t.Kind.GVR.Resource, errors.Join(errs...))
		}
		return action.Result{}, errors.Join(errs...)
	}
	return action.Result{Message: msg}, nil
}

func deletedMessage(t action.Target, n int) string {
	if len(t.Refs) == 1 && n == 1 {
		return fmt.Sprintf("Deleted %s %s", kindLabel(t.Kind), refLabel(t.Refs[0]))
	}
	return fmt.Sprintf("Deleted %d %s", n, t.Kind.GVR.Resource)
}

// consequences describes, best effort, what deleting an object implies.
// Lookup errors are ignored: the preview must not fail because of them.
func consequences(ctx context.Context, sess *cluster.Session, k resource.Kind, r resource.Ref) string {
	ctx, cancel := context.WithTimeout(ctx, RequestTimeout/6)
	defer cancel()
	cs := sess.Clientset()
	switch k.ID() {
	case resource.Pods.ID():
		pod, err := cs.CoreV1().Pods(r.Namespace).Get(ctx, r.Name, metav1.GetOptions{})
		if err != nil {
			return ""
		}
		return podDeleteConsequence(ctx, sess, pod)
	case resource.Deployments.ID():
		d, err := cs.AppsV1().Deployments(r.Namespace).Get(ctx, r.Name, metav1.GetOptions{})
		if err != nil {
			return ""
		}
		return fmt.Sprintf("its ReplicaSets and %s will be deleted", countPods(ctx, sess, r.Namespace, d.Spec.Selector))
	case resource.StatefulSets.ID():
		s, err := cs.AppsV1().StatefulSets(r.Namespace).Get(ctx, r.Name, metav1.GetOptions{})
		if err != nil {
			return ""
		}
		pvc := "its PersistentVolumeClaims are kept"
		if p := s.Spec.PersistentVolumeClaimRetentionPolicy; p != nil && p.WhenDeleted == "Delete" {
			pvc = "its PersistentVolumeClaims are DELETED too (retention policy)"
		}
		return fmt.Sprintf("%s will be deleted; %s", countPods(ctx, sess, r.Namespace, s.Spec.Selector), pvc)
	case resource.DaemonSets.ID():
		d, err := cs.AppsV1().DaemonSets(r.Namespace).Get(ctx, r.Name, metav1.GetOptions{})
		if err != nil {
			return ""
		}
		return fmt.Sprintf("its pods on %d node(s) will be deleted", d.Status.CurrentNumberScheduled)
	case resource.ReplicaSets.ID():
		rs, err := cs.AppsV1().ReplicaSets(r.Namespace).Get(ctx, r.Name, metav1.GetOptions{})
		if err != nil {
			return ""
		}
		if c := metav1.GetControllerOf(rs); c != nil {
			return fmt.Sprintf("managed by %s %s: it will be recreated", c.Kind, c.Name)
		}
		return fmt.Sprintf("%s will be deleted", countPods(ctx, sess, r.Namespace, rs.Spec.Selector))
	case resource.Jobs.ID():
		return "its pods will be deleted"
	case resource.CronJobs.ID():
		return "its Jobs and their pods will be deleted"
	case resource.Namespaces.ID():
		return namespaceConsequence(ctx, sess, r.Name)
	case resource.PersistentVolumeClaims.ID():
		pvc, err := cs.CoreV1().PersistentVolumeClaims(r.Namespace).Get(ctx, r.Name, metav1.GetOptions{})
		if err != nil || pvc.Spec.VolumeName == "" {
			return ""
		}
		return pvConsequence(ctx, sess, pvc.Spec.VolumeName) + " (deletion waits while a pod uses it)"
	case resource.PersistentVolumes.ID():
		return pvConsequence(ctx, sess, r.Name)
	case resource.Nodes.ID():
		return "the node object is removed; its pods are not drained (drain it first)"
	case resource.Secrets.ID(), resource.ConfigMaps.ID():
		return "pods that reference it may fail to start"
	case resource.CRDs.ID():
		return "EVERY custom resource of this type is deleted too"
	}
	return ""
}

func podDeleteConsequence(ctx context.Context, sess *cluster.Session, pod *corev1.Pod) string {
	if _, mirror := pod.Annotations[corev1.MirrorPodAnnotationKey]; mirror {
		return "static pod: the kubelet recreates it from its manifest on the node"
	}
	c := metav1.GetControllerOf(pod)
	if c == nil {
		return "not managed by a controller: it will NOT be recreated"
	}
	switch c.Kind {
	case "ReplicaSet":
		rs, err := sess.Clientset().AppsV1().ReplicaSets(pod.Namespace).Get(ctx, c.Name, metav1.GetOptions{})
		if err == nil {
			if d := metav1.GetControllerOf(rs); d != nil {
				return fmt.Sprintf("managed by ReplicaSet %s (%s %s): a replacement pod will be created", c.Name, d.Kind, d.Name)
			}
		}
		return fmt.Sprintf("managed by ReplicaSet %s: a replacement pod will be created", c.Name)
	case "StatefulSet":
		return fmt.Sprintf("managed by StatefulSet %s: it will be recreated with the same name", c.Name)
	case "DaemonSet":
		return fmt.Sprintf("managed by DaemonSet %s: it will be recreated on the same node", c.Name)
	case "Job":
		return fmt.Sprintf("owned by Job %s: the Job may start a new pod (backoff limit)", c.Name)
	}
	return fmt.Sprintf("managed by %s %s: it will probably be recreated", c.Kind, c.Name)
}

// countPods counts the pods matching a selector ("3 pods"), best effort.
func countPods(ctx context.Context, sess *cluster.Session, ns string, sel *metav1.LabelSelector) string {
	if sel == nil {
		return "its pods"
	}
	s, err := metav1.LabelSelectorAsSelector(sel)
	if err != nil || s.Empty() {
		return "its pods"
	}
	list, err := sess.Clientset().CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: s.String()})
	if err != nil {
		return "its pods"
	}
	return plural(len(list.Items), "pod")
}

func namespaceConsequence(ctx context.Context, sess *cluster.Session, ns string) string {
	cs := sess.Clientset()
	opts := metav1.ListOptions{}
	var parts []string
	add := func(n int, what string) {
		if n > 0 {
			parts = append(parts, plural(n, what))
		}
	}
	if l, err := cs.CoreV1().Pods(ns).List(ctx, opts); err == nil {
		add(len(l.Items), "pod")
	}
	if l, err := cs.AppsV1().Deployments(ns).List(ctx, opts); err == nil {
		add(len(l.Items), "deployment")
	}
	if l, err := cs.AppsV1().StatefulSets(ns).List(ctx, opts); err == nil {
		add(len(l.Items), "statefulset")
	}
	if l, err := cs.CoreV1().Services(ns).List(ctx, opts); err == nil {
		add(len(l.Items), "service")
	}
	if l, err := cs.CoreV1().PersistentVolumeClaims(ns).List(ctx, opts); err == nil {
		add(len(l.Items), "persistentvolumeclaim")
	}
	if l, err := cs.CoreV1().Secrets(ns).List(ctx, opts); err == nil {
		add(len(l.Items), "secret")
	}
	if l, err := cs.CoreV1().ConfigMaps(ns).List(ctx, opts); err == nil {
		add(len(l.Items), "configmap")
	}
	msg := "EVERY object in the namespace is deleted"
	if len(parts) > 0 {
		msg += " (at least " + strings.Join(parts, ", ") + ")"
	}
	if systemNamespaces[ns] {
		msg = "SYSTEM NAMESPACE: " + msg
	}
	return msg
}

func pvConsequence(ctx context.Context, sess *cluster.Session, pvName string) string {
	pv, err := sess.Clientset().CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
	if err != nil {
		return fmt.Sprintf("bound to volume %s", pvName)
	}
	switch pv.Spec.PersistentVolumeReclaimPolicy {
	case corev1.PersistentVolumeReclaimDelete:
		return fmt.Sprintf("volume %s has reclaim policy Delete: its DATA WILL BE LOST", pvName)
	case corev1.PersistentVolumeReclaimRetain:
		return fmt.Sprintf("volume %s has reclaim policy Retain: the data is kept", pvName)
	}
	return fmt.Sprintf("volume %s has reclaim policy %s", pvName, pv.Spec.PersistentVolumeReclaimPolicy)
}

// plural renders "1 pod", "3 pods".
func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}
