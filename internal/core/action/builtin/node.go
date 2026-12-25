package builtin

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Drain tuning.
const (
	drainPollInterval  = time.Second     // wait-for-deletion polling
	drainRetryInterval = 5 * time.Second // eviction retry while a PDB refuses it
	drainParallelism   = 8               // concurrent evictions
)

// cordonAction marks nodes (un)schedulable.
type cordonAction struct {
	env    *env
	cordon bool
}

func (a *cordonAction) Descriptor() action.Descriptor {
	if a.cordon {
		return descriptor(action.Descriptor{ID: IDCordon, Title: "Cordon", Key: "C", Writes: true, Multi: true})
	}
	return descriptor(action.Descriptor{ID: IDUncordon, Title: "Uncordon", Key: "U", Writes: true, Multi: true})
}

func (a *cordonAction) Applies(k resource.Kind) bool { return is(k, resource.Nodes) && k.Can("patch") }

func (a *cordonAction) verb() string {
	if a.cordon {
		return "cordon"
	}
	return "uncordon"
}

func (a *cordonAction) Preview(ctx context.Context, t action.Target) (action.Preview, error) {
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return action.Preview{}, err
	}
	var b strings.Builder
	what := "Mark schedulable again"
	if a.cordon {
		what = "Mark unschedulable (running pods are not evicted)"
	}
	fmt.Fprintf(&b, "%s (context %s):\n", what, t.Context)
	for _, r := range t.Refs {
		line := "  • " + r.Name
		rctx, cancel := context.WithTimeout(ctx, RequestTimeout/6)
		n, err := sess.Clientset().CoreV1().Nodes().Get(rctx, r.Name, metav1.GetOptions{})
		cancel()
		switch {
		case err != nil:
			line += ": " + friendly(err, op{verb: "get", resource: "nodes", name: r.Name}).Error()
		case n.Spec.Unschedulable == a.cordon:
			line += ": already " + a.verb() + "ed (no change)"
		}
		b.WriteString(line + "\n")
	}
	return action.Preview{Summary: strings.TrimRight(b.String(), "\n")}, nil
}

func (a *cordonAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return action.Result{}, err
	}
	var errs []error
	for _, r := range t.Refs {
		if err := setUnschedulable(ctx, sess, r.Name, a.cordon); err != nil {
			errs = append(errs, err)
		}
	}
	done := len(t.Refs) - len(errs)
	msg := fmt.Sprintf("%sed %s", capitalize(a.verb()), plural(done, "node"))
	if len(t.Refs) == 1 && done == 1 {
		msg = fmt.Sprintf("%sed node %s", capitalize(a.verb()), t.Refs[0].Name)
	}
	if len(errs) > 0 {
		return action.Result{Message: msg}, errors.Join(errs...)
	}
	return action.Result{Message: msg}, nil
}

// setUnschedulable patches spec.unschedulable, like kubectl (un)cordon.
func setUnschedulable(ctx context.Context, sess *cluster.Session, node string, on bool) error {
	patch := []byte(`{"spec":{"unschedulable":null}}`)
	verb := "uncordon"
	if on {
		patch = []byte(`{"spec":{"unschedulable":true}}`)
		verb = "cordon"
	}
	rctx, cancel := withTimeout(ctx)
	defer cancel()
	_, err := sess.Clientset().CoreV1().Nodes().Patch(rctx, node, types.StrategicMergePatchType, patch,
		metav1.PatchOptions{FieldManager: FieldManager})
	if err != nil {
		return friendly(err, op{verb: verb, resource: "nodes", name: node})
	}
	return nil
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// drainAction cordons a node then evicts its pods through the Eviction API
// (PodDisruptionBudgets honored), with kubectl drain's rules: DaemonSet and
// static pods are skipped; pods with emptyDir volumes and pods without a
// controller are refused unless deleteEmptyDirData / force allow them.
type drainAction struct {
	env *env
	// poll and retry override the drain intervals (tests).
	poll, retry time.Duration
}

func (a *drainAction) Descriptor() action.Descriptor {
	return descriptor(action.Descriptor{
		ID: IDDrain, Title: "Drain", Key: "D", Destructive: true, Writes: true,
		Params: []action.Param{
			{Name: "deleteEmptyDirData", Prompt: "Evict pods using emptyDir volumes (their data is lost)? yes/no", Default: "false"},
			{Name: "force", Prompt: "Delete pods not managed by a controller (never recreated)? yes/no", Default: "false"},
			{Name: "timeout", Prompt: "Give up after (e.g. 5m)", Default: DefaultDrainTimeout.String()},
		},
	})
}

func (a *drainAction) Applies(k resource.Kind) bool { return is(k, resource.Nodes) && k.Can("patch") }

// drainOptions are the parsed parameters of a drain.
type drainOptions struct {
	deleteEmptyDir bool
	force          bool
	timeout        time.Duration
}

func parseDrainOptions(p map[string]string) (drainOptions, error) {
	var o drainOptions
	var err error
	if o.deleteEmptyDir, err = parseBool("deleteEmptyDirData", p["deleteEmptyDirData"]); err != nil {
		return o, err
	}
	if o.force, err = parseBool("force", p["force"]); err != nil {
		return o, err
	}
	o.timeout = DefaultDrainTimeout
	if v := strings.TrimSpace(p["timeout"]); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return o, userErrorf("timeout: %q is not a duration (e.g. 5m)", v)
		}
		o.timeout = d
	}
	return o, nil
}

// podVerdict is what drain does with one pod.
type podVerdict struct {
	pod    corev1.Pod
	evict  bool
	reason string // skip reason, warning or blocking error
	block  bool   // refuses the drain
}

// classify applies kubectl drain's filters to the pods of a node.
func classify(pods []corev1.Pod, o drainOptions) []podVerdict {
	out := make([]podVerdict, 0, len(pods))
	for i := range pods {
		p := pods[i]
		finished := p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
		c := metav1.GetControllerOf(&p)
		v := podVerdict{pod: p, evict: true}
		switch {
		case c != nil && c.Kind == "DaemonSet":
			v.evict, v.reason = false, "DaemonSet-managed (skipped)"
		case hasMirrorAnnotation(&p):
			v.evict, v.reason = false, "static pod (skipped)"
		case !finished:
			var blocks, warns []string
			if hasLocalStorage(&p) {
				if !o.deleteEmptyDir {
					blocks = append(blocks, "uses emptyDir local storage (set deleteEmptyDirData=yes; its data is lost)")
				} else {
					warns = append(warns, "emptyDir data is lost")
				}
			}
			if c == nil {
				if !o.force {
					blocks = append(blocks, "not managed by a controller (set force=yes; it will NOT be recreated)")
				} else {
					warns = append(warns, "not managed by a controller: deleted for good")
				}
			}
			if len(blocks) > 0 {
				v.evict, v.block = false, true
				v.reason = strings.Join(append(blocks, warns...), "; ")
			} else if len(warns) > 0 {
				v.reason = strings.Join(warns, "; ")
			}
		}
		out = append(out, v)
	}
	return out
}

func hasMirrorAnnotation(p *corev1.Pod) bool {
	_, ok := p.Annotations[corev1.MirrorPodAnnotationKey]
	return ok
}

func hasLocalStorage(p *corev1.Pod) bool {
	for _, v := range p.Spec.Volumes {
		if v.EmptyDir != nil {
			return true
		}
	}
	return false
}

// nodePods lists the pods scheduled on a node.
func nodePods(ctx context.Context, sess *cluster.Session, node string) ([]corev1.Pod, error) {
	rctx, cancel := withTimeout(ctx)
	defer cancel()
	list, err := sess.Clientset().CoreV1().Pods(metav1.NamespaceAll).List(rctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("spec.nodeName", node).String(),
	})
	if err != nil {
		return nil, friendly(err, op{verb: "list", resource: "pods"})
	}
	// Filter again: some servers (and fakes) ignore field selectors.
	pods := slices.DeleteFunc(list.Items, func(p corev1.Pod) bool { return p.Spec.NodeName != node })
	slices.SortFunc(pods, func(a, b corev1.Pod) int {
		return strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
	})
	return pods, nil
}

func (a *drainAction) Preview(ctx context.Context, t action.Target) (action.Preview, error) {
	o, err := parseDrainOptions(t.Params)
	if err != nil {
		return action.Preview{}, err
	}
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return action.Preview{}, err
	}
	node := t.Refs[0].Name
	rctx, cancel := withTimeout(ctx)
	n, err := sess.Clientset().CoreV1().Nodes().Get(rctx, node, metav1.GetOptions{})
	cancel()
	if err != nil {
		return action.Preview{}, friendly(err, op{verb: "get", resource: "nodes", name: node})
	}
	pods, err := nodePods(ctx, sess, node)
	if err != nil {
		return action.Preview{}, err
	}
	verdicts := classify(pods, o)
	var b strings.Builder
	fmt.Fprintf(&b, "Drain node %s (context %s):\n", node, t.Context)
	if n.Spec.Unschedulable {
		b.WriteString("  1. cordon the node (already cordoned)\n")
	} else {
		b.WriteString("  1. cordon the node (no new pods are scheduled on it)\n")
	}
	var evict, skipped, blocked []string
	var evictPods []corev1.Pod
	for _, v := range verdicts {
		name := v.pod.Namespace + "/" + v.pod.Name
		switch {
		case v.block:
			blocked = append(blocked, name+": "+v.reason)
		case !v.evict:
			skipped = append(skipped, name+": "+v.reason)
		case v.reason != "":
			evict = append(evict, name+" ("+v.reason+")")
		default:
			evict = append(evict, name)
		}
		if v.evict && v.pod.Status.Phase != corev1.PodSucceeded && v.pod.Status.Phase != corev1.PodFailed {
			evictPods = append(evictPods, v.pod)
		}
	}
	fmt.Fprintf(&b, "  2. evict %s (PodDisruptionBudgets are honored; give up after %s)\n", plural(len(evict), "pod"), o.timeout)
	for _, s := range evict {
		b.WriteString("     • " + s + "\n")
	}
	if len(evictPods) > 0 {
		pdbWarnings, pdbNote := inspectDrainPDBs(ctx, sess, evictPods)
		if len(pdbWarnings) > 0 {
			b.WriteString("PDB warnings:\n")
			for _, s := range pdbWarnings {
				b.WriteString("     • " + s + "\n")
			}
		}
		if pdbNote != "" {
			b.WriteString(pdbNote + "\n")
		}
	}
	if len(skipped) > 0 {
		b.WriteString("Skipped:\n")
		for _, s := range skipped {
			b.WriteString("     • " + s + "\n")
		}
	}
	if len(blocked) > 0 {
		b.WriteString("BLOCKED: the drain will stop after cordoning because of:\n")
		for _, s := range blocked {
			b.WriteString("     • " + s + "\n")
		}
	}
	return action.Preview{Summary: strings.TrimRight(b.String(), "\n")}, nil
}

// inspectDrainPDBs lists PDBs matching the evictable non-finished pods and
// returns concise warnings for blocking or tight budgets plus an optional
// non-fatal note if PDBs could not be inspected.
func inspectDrainPDBs(ctx context.Context, sess *cluster.Session, evictPods []corev1.Pod) (warnings []string, note string) {
	pdbs, unreadable, forbidden := listPDBsForPods(ctx, sess, evictPods)
	if len(pdbs) > 0 {
		byNS := make(map[string][]corev1.Pod)
		for i := range evictPods {
			p := evictPods[i]
			byNS[p.Namespace] = append(byNS[p.Namespace], p)
		}
		slices.SortFunc(pdbs, func(a, b policyv1.PodDisruptionBudget) int {
			return strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
		})
		for i := range pdbs {
			pdb := &pdbs[i]
			pods := byNS[pdb.Namespace]
			if len(pods) == 0 || pdb.Spec.Selector == nil {
				continue
			}
			sel, err := metav1.LabelSelectorAsSelector(pdb.Spec.Selector)
			if err != nil {
				continue
			}
			matched := 0
			for j := range pods {
				if sel.Matches(labels.Set(pods[j].Labels)) {
					matched++
				}
			}
			if matched == 0 {
				continue
			}
			allowed := int(pdb.Status.DisruptionsAllowed)
			switch {
			case allowed == 0:
				warnings = append(warnings, fmt.Sprintf("%s/%s: 0 disruptions allowed (will block eviction of %s)",
					pdb.Namespace, pdb.Name, plural(matched, "pod")))
			case matched > allowed:
				warnings = append(warnings, fmt.Sprintf("%s/%s: %d disruptions allowed for %s on this node (evictions will wait/serialize)",
					pdb.Namespace, pdb.Name, allowed, plural(matched, "pod")))
			}
		}
	}
	if unreadable {
		if forbidden {
			note = "PDBs: could not be inspected (forbidden)"
		} else {
			note = "PDBs: could not be inspected"
		}
	}
	return warnings, note
}

func listPDBsForPods(ctx context.Context, sess *cluster.Session, evictPods []corev1.Pod) (pdbs []policyv1.PodDisruptionBudget, unreadable, forbidden bool) {
	rctx, cancel := withTimeout(ctx)
	list, err := sess.Clientset().PolicyV1().PodDisruptionBudgets(metav1.NamespaceAll).List(rctx, metav1.ListOptions{})
	cancel()
	if err == nil {
		return list.Items, false, false
	}
	seen := make(map[string]bool)
	var namespaces []string
	for i := range evictPods {
		ns := evictPods[i].Namespace
		if !seen[ns] {
			seen[ns] = true
			namespaces = append(namespaces, ns)
		}
	}
	slices.Sort(namespaces)
	for _, ns := range namespaces {
		nctx, ncancel := withTimeout(ctx)
		nsList, nsErr := sess.Clientset().PolicyV1().PodDisruptionBudgets(ns).List(nctx, metav1.ListOptions{})
		ncancel()
		if nsErr != nil {
			unreadable = true
			if apierrors.IsForbidden(nsErr) {
				forbidden = true
			}
			continue
		}
		pdbs = append(pdbs, nsList.Items...)
	}
	if unreadable && !forbidden && apierrors.IsForbidden(err) {
		forbidden = true
	}
	return pdbs, unreadable, forbidden
}

func (a *drainAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	o, err := parseDrainOptions(t.Params)
	if err != nil {
		return action.Result{}, err
	}
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return action.Result{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	node := t.Refs[0].Name
	rep := &report{}

	if err := setUnschedulable(ctx, sess, node, true); err != nil {
		return action.Result{}, err
	}
	rep.printf("node/%s cordoned", node)

	pods, err := nodePods(ctx, sess, node)
	if err != nil {
		return action.Result{Output: rep.String()}, err
	}
	var toEvict []corev1.Pod
	var blocked []string
	for _, v := range classify(pods, o) {
		name := v.pod.Namespace + "/" + v.pod.Name
		switch {
		case v.block:
			blocked = append(blocked, name+": "+v.reason)
		case !v.evict:
			rep.printf("skipping pod %s: %s", name, v.reason)
		default:
			if v.reason != "" {
				rep.printf("warning: pod %s: %s", name, v.reason)
			}
			toEvict = append(toEvict, v.pod)
		}
	}
	if len(blocked) > 0 {
		for _, s := range blocked {
			rep.printf("cannot evict pod %s", s)
		}
		return action.Result{Output: rep.String()},
			userErrorf("node %s is cordoned but was not drained: %s blocked the drain (see the report)", node, plural(len(blocked), "pod"))
	}

	useEviction := evictionSupported(sess)
	errs := a.evictAll(ctx, sess, toEvict, useEviction, rep)
	if len(errs) > 0 {
		rep.printf("drain of node %s incomplete: %d of %d pods not removed", node, len(errs), len(toEvict))
		return action.Result{Output: rep.String()}, fmt.Errorf("drain node %s: %w", node, errors.Join(errs...))
	}
	rep.printf("node/%s drained", node)
	verb := "evicted"
	if !useEviction {
		verb = "deleted"
	}
	return action.Result{
		Message: fmt.Sprintf("Drained node %s (%s %s)", node, plural(len(toEvict), "pod"), verb),
		Output:  rep.String(),
	}, nil
}

// evictionSupported asks discovery whether pods/eviction exists.
func evictionSupported(sess *cluster.Session) bool {
	d := sess.Discovery()
	if d == nil {
		return true
	}
	list, err := d.ServerResourcesForGroupVersion("v1")
	if err != nil {
		return true // assume a modern server
	}
	for _, r := range list.APIResources {
		if r.Name == "pods/eviction" {
			return true
		}
	}
	return false
}

// evictAll evicts (or deletes) pods concurrently and waits for them to go.
func (a *drainAction) evictAll(ctx context.Context, sess *cluster.Session, pods []corev1.Pod, useEviction bool, rep *report) []error {
	poll, retry := a.poll, a.retry
	if poll <= 0 {
		poll = drainPollInterval
	}
	if retry <= 0 {
		retry = drainRetryInterval
	}
	var mu sync.Mutex
	var errs []error
	sem := make(chan struct{}, drainParallelism)
	var wg sync.WaitGroup
	for i := range pods {
		p := pods[i]
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if err := removePod(ctx, sess, &p, useEviction, poll, retry, rep); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return errs
}

// removePod evicts (retrying while a PodDisruptionBudget refuses) or
// deletes one pod, then waits until it is gone.
func removePod(ctx context.Context, sess *cluster.Session, p *corev1.Pod, useEviction bool, poll, retry time.Duration, rep *report) error {
	name := p.Namespace + "/" + p.Name
	cs := sess.Clientset()
	o := op{verb: "evict", resource: "pods", namespace: p.Namespace, name: p.Name}
	done := "evicted"
	if !useEviction {
		o.verb, done = "delete", "deleted"
	}
	for {
		var err error
		rctx, cancel := withTimeout(ctx)
		if useEviction {
			err = cs.PolicyV1().Evictions(p.Namespace).Evict(rctx, &policyv1.Eviction{
				ObjectMeta: metav1.ObjectMeta{Name: p.Name, Namespace: p.Namespace},
			})
		} else {
			err = cs.CoreV1().Pods(p.Namespace).Delete(rctx, p.Name, metav1.DeleteOptions{})
		}
		cancel()
		switch {
		case err == nil, apierrors.IsNotFound(err):
		case apierrors.IsTooManyRequests(err):
			rep.printf("pod %s: eviction refused for now (disruption budget), retrying in %s", name, retry)
			select {
			case <-ctx.Done():
				return userErrorf("pod %s: still refused by its disruption budget when the drain timed out", name)
			case <-time.After(retry):
			}
			continue
		default:
			err = friendly(err, o)
			rep.printf("error: pod %s: %v", name, err)
			return err
		}
		break
	}
	rep.printf("pod %s %s, waiting for it to terminate", name, done)
	for {
		rctx, cancel := withTimeout(ctx)
		cur, err := cs.CoreV1().Pods(p.Namespace).Get(rctx, p.Name, metav1.GetOptions{})
		cancel()
		if apierrors.IsNotFound(err) || (err == nil && cur.UID != p.UID) {
			rep.printf("pod %s gone", name)
			return nil
		}
		select {
		case <-ctx.Done():
			rep.printf("error: pod %s still terminating when the drain timed out", name)
			return userErrorf("pod %s: still terminating when the drain timed out", name)
		case <-time.After(poll):
		}
	}
}

// report is a concurrency-safe line buffer (drain output).
type report struct {
	mu    sync.Mutex
	lines []string
}

func (r *report) printf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, fmt.Sprintf(format, args...))
}

func (r *report) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.lines, "\n") + "\n"
}
