package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	autoscalingv1 "k8s.io/api/autoscaling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// RestartedAtAnnotation is the pod template annotation kubectl rollout
// restart sets.
const RestartedAtAnnotation = "kubectl.kubernetes.io/restartedAt"

// errPaused marks a paused deployment, which kubectl refuses to restart.
var errPaused = errors.New("deployment is paused")

// scaleAction changes the replica count through the scale subresource.
type scaleAction struct{ env *env }

func (a *scaleAction) Descriptor() action.Descriptor {
	return descriptor(action.Descriptor{
		ID: IDScale, Title: "Scale", Key: "S", Writes: true,
		Params: []action.Param{{
			Name: "replicas", Prompt: "Replicas (number, +N, -N; empty keeps the current count)", Default: Current,
		}},
	})
}

func (a *scaleAction) Applies(k resource.Kind) bool {
	return isAny(k, resource.Deployments, resource.StatefulSets, resource.ReplicaSets) && (k.Can("patch") || k.Can("update"))
}

// scalePlan is the computed change of a scale action.
type scalePlan struct {
	scale    *autoscalingv1.Scale
	from, to int32
}

func (a *scaleAction) plan(ctx context.Context, t action.Target) (*cluster.Session, scalePlan, error) {
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return nil, scalePlan{}, err
	}
	r := t.Refs[0]
	rctx, cancel := withTimeout(ctx)
	defer cancel()
	sc, err := getScale(rctx, sess, t.Kind, r)
	if err != nil {
		return nil, scalePlan{}, friendly(err, op{verb: "get the scale of", resource: t.Kind.GVR.Resource, namespace: r.Namespace, name: r.Name})
	}
	to, err := parseReplicas(t.Params["replicas"], sc.Spec.Replicas)
	if err != nil {
		return nil, scalePlan{}, err
	}
	return sess, scalePlan{scale: sc, from: sc.Spec.Replicas, to: to}, nil
}

func (a *scaleAction) Preview(ctx context.Context, t action.Target) (action.Preview, error) {
	sess, p, err := a.plan(ctx, t)
	if err != nil {
		return action.Preview{}, err
	}
	r := t.Refs[0]
	var b strings.Builder
	if p.from == p.to {
		fmt.Fprintf(&b, "No change: %s %s already has %s (context %s).", kindLabel(t.Kind), refLabel(r), plural(int(p.to), "replica"), t.Context)
		return action.Preview{Summary: b.String()}, nil
	}
	fmt.Fprintf(&b, "Scale %s %s from %d to %d replicas (context %s).", kindLabel(t.Kind), refLabel(r), p.from, p.to, t.Context)
	if p.to == 0 {
		b.WriteString("\nWARNING: scaling to 0 stops every pod.")
	} else if p.to < p.from {
		fmt.Fprintf(&b, "\n%s will be terminated.", plural(int(p.from-p.to), "pod"))
	}
	if hpa := hpaFor(ctx, sess, t.Kind, r); hpa != "" {
		fmt.Fprintf(&b, "\nWARNING: HorizontalPodAutoscaler %s manages this replica count and may override it.", hpa)
	}
	name := t.Kind.ID() + "/" + refLabel(r)
	diff := unifiedDiff(name+" (live)", name+" (scaled)",
		fmt.Sprintf("spec:\n  replicas: %d\n", p.from), fmt.Sprintf("spec:\n  replicas: %d\n", p.to))
	return action.Preview{Summary: b.String(), Diff: diff}, nil
}

func (a *scaleAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	sess, p, err := a.plan(ctx, t)
	if err != nil {
		return action.Result{}, err
	}
	r := t.Refs[0]
	if p.from == p.to {
		return action.Result{Message: fmt.Sprintf("%s %s already has %s", kindLabel(t.Kind), refLabel(r), plural(int(p.to), "replica"))}, nil
	}
	rctx, cancel := withTimeout(ctx)
	defer cancel()
	if err := applyScale(rctx, sess, t.Kind, r, p); err != nil {
		return action.Result{}, friendly(err, op{verb: "scale", resource: t.Kind.GVR.Resource, namespace: r.Namespace, name: r.Name})
	}
	return action.Result{Message: fmt.Sprintf("Scaled %s %s: %d → %d replicas", kindLabel(t.Kind), refLabel(r), p.from, p.to)}, nil
}

// applyScale writes the new count with optimistic concurrency. During a
// rollout the controller keeps updating the status, which also conflicts: such
// a conflict is retried as long as the count is still the one p started from.
func applyScale(ctx context.Context, sess *cluster.Session, k resource.Kind, r resource.Ref, p scalePlan) error {
	const attempts = 5
	sc := p.scale
	for i := 1; ; i++ {
		next := sc.DeepCopy()
		next.Spec.Replicas = p.to
		err := updateScale(ctx, sess, k, r, next)
		if !apierrors.IsConflict(err) || i == attempts {
			return err
		}
		fresh, getErr := getScale(ctx, sess, k, r)
		if getErr != nil || fresh.UID != sc.UID || fresh.Spec.Replicas != p.from {
			return err
		}
		sc = fresh
	}
}

// parseReplicas parses "5", "+2", "-1" or "current".
func parseReplicas(v string, current int32) (int32, error) {
	v = strings.TrimSpace(v)
	if v == "" || strings.EqualFold(v, Current) {
		return current, nil
	}
	rel := strings.HasPrefix(v, "+") || strings.HasPrefix(v, "-")
	n, err := strconv.ParseInt(v, 10, 32)
	if err != nil {
		return 0, userErrorf("replicas: %q is not a number", v)
	}
	if rel {
		n += int64(current)
	}
	if n < 0 {
		return 0, userErrorf("replicas: %d is negative", n)
	}
	if n > 10000 {
		return 0, userErrorf("replicas: %d is unreasonably high (max 10000)", n)
	}
	return int32(n), nil
}

func getScale(ctx context.Context, sess *cluster.Session, k resource.Kind, r resource.Ref) (*autoscalingv1.Scale, error) {
	apps := sess.Clientset().AppsV1()
	switch k.ID() {
	case resource.Deployments.ID():
		return apps.Deployments(r.Namespace).GetScale(ctx, r.Name, metav1.GetOptions{})
	case resource.StatefulSets.ID():
		return apps.StatefulSets(r.Namespace).GetScale(ctx, r.Name, metav1.GetOptions{})
	case resource.ReplicaSets.ID():
		return apps.ReplicaSets(r.Namespace).GetScale(ctx, r.Name, metav1.GetOptions{})
	}
	return nil, fmt.Errorf("%s cannot be scaled", k.ID())
}

func updateScale(ctx context.Context, sess *cluster.Session, k resource.Kind, r resource.Ref, sc *autoscalingv1.Scale) error {
	apps := sess.Clientset().AppsV1()
	var err error
	switch k.ID() {
	case resource.Deployments.ID():
		_, err = apps.Deployments(r.Namespace).UpdateScale(ctx, r.Name, sc, metav1.UpdateOptions{})
	case resource.StatefulSets.ID():
		_, err = apps.StatefulSets(r.Namespace).UpdateScale(ctx, r.Name, sc, metav1.UpdateOptions{})
	case resource.ReplicaSets.ID():
		_, err = apps.ReplicaSets(r.Namespace).UpdateScale(ctx, r.Name, sc, metav1.UpdateOptions{})
	default:
		err = fmt.Errorf("%s cannot be scaled", k.ID())
	}
	return err
}

// hpaFor returns the name of an autoscaler targeting the object, best effort.
func hpaFor(ctx context.Context, sess *cluster.Session, k resource.Kind, r resource.Ref) string {
	ctx, cancel := context.WithTimeout(ctx, RequestTimeout/6)
	defer cancel()
	list, err := sess.Clientset().AutoscalingV2().HorizontalPodAutoscalers(r.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return ""
	}
	for i := range list.Items {
		ref := list.Items[i].Spec.ScaleTargetRef
		if ref.Name == r.Name && ref.Kind == k.GVK.Kind {
			return list.Items[i].Name
		}
	}
	return ""
}

// restartAction does a rollout restart: it sets the restartedAt annotation
// of the pod template, exactly like kubectl rollout restart.
type restartAction struct{ env *env }

func (a *restartAction) Descriptor() action.Descriptor {
	return descriptor(action.Descriptor{ID: IDRestart, Title: "Rollout restart", Key: "r", Writes: true, Multi: true})
}

func (a *restartAction) Applies(k resource.Kind) bool {
	return isAny(k, resource.Deployments, resource.StatefulSets, resource.DaemonSets) && k.Can("patch")
}

func (a *restartAction) Preview(ctx context.Context, t action.Target) (action.Preview, error) {
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return action.Preview{}, err
	}
	var b strings.Builder
	if len(t.Refs) == 1 {
		fmt.Fprintf(&b, "Rollout restart %s %s (context %s):\n", kindLabel(t.Kind), refLabel(t.Refs[0]), t.Context)
	} else {
		fmt.Fprintf(&b, "Rollout restart %d %s (context %s):\n", len(t.Refs), t.Kind.GVR.Resource, t.Context)
	}
	for i, r := range t.Refs {
		line := "  • " + refLabel(r)
		if i < maxConsequenceLookups {
			if s, err := restartInfo(ctx, sess, t.Kind, r); err != nil {
				line += ": " + err.Error()
			} else if s != "" {
				line += ": " + s
			}
		}
		b.WriteString(line + "\n")
	}
	b.WriteString("Pods are replaced following each workload's update strategy.")
	return action.Preview{Summary: b.String()}, nil
}

// restartInfo describes how one workload restarts, or refuses it (paused).
func restartInfo(ctx context.Context, sess *cluster.Session, k resource.Kind, r resource.Ref) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, RequestTimeout/6)
	defer cancel()
	apps := sess.Clientset().AppsV1()
	o := op{verb: "get", resource: k.GVR.Resource, namespace: r.Namespace, name: r.Name}
	switch k.ID() {
	case resource.Deployments.ID():
		d, err := apps.Deployments(r.Namespace).Get(ctx, r.Name, metav1.GetOptions{})
		if err != nil {
			return "", friendly(err, o)
		}
		if d.Spec.Paused {
			return "", &userError{msg: fmt.Sprintf("deployment %s is paused: resume it first (kubectl rollout resume)", refLabel(r)), cause: errPaused}
		}
		return fmt.Sprintf("%d replicas, strategy %s", ptrInt32(d.Spec.Replicas, 1), d.Spec.Strategy.Type), nil
	case resource.StatefulSets.ID():
		s, err := apps.StatefulSets(r.Namespace).Get(ctx, r.Name, metav1.GetOptions{})
		if err != nil {
			return "", friendly(err, o)
		}
		return fmt.Sprintf("%d replicas, restarted one at a time (strategy %s)", ptrInt32(s.Spec.Replicas, 1), s.Spec.UpdateStrategy.Type), nil
	case resource.DaemonSets.ID():
		d, err := apps.DaemonSets(r.Namespace).Get(ctx, r.Name, metav1.GetOptions{})
		if err != nil {
			return "", friendly(err, o)
		}
		return fmt.Sprintf("pods on %d node(s), strategy %s", d.Status.DesiredNumberScheduled, d.Spec.UpdateStrategy.Type), nil
	}
	return "", nil
}

func (a *restartAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return action.Result{}, err
	}
	patch, err := restartPatch(a.env.Now())
	if err != nil {
		return action.Result{}, err
	}
	var errs []error
	done := 0
	for _, r := range t.Refs {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if _, err := restartInfo(ctx, sess, t.Kind, r); errors.Is(err, errPaused) {
			errs = append(errs, err)
			continue
		}
		rctx, cancel := withTimeout(ctx)
		perr := patchWorkload(rctx, sess, t.Kind, r, patch)
		cancel()
		if perr != nil {
			errs = append(errs, friendly(perr, op{verb: "patch", resource: t.Kind.GVR.Resource, namespace: r.Namespace, name: r.Name}))
			continue
		}
		done++
	}
	msg := fmt.Sprintf("Restarted %d %s", done, t.Kind.GVR.Resource)
	if len(t.Refs) == 1 && done == 1 {
		msg = fmt.Sprintf("Restarted %s %s", kindLabel(t.Kind), refLabel(t.Refs[0]))
	}
	if len(errs) > 0 {
		if len(t.Refs) > 1 {
			return action.Result{Message: msg}, fmt.Errorf("restarted %d of %d: %w", done, len(t.Refs), errors.Join(errs...))
		}
		return action.Result{}, errors.Join(errs...)
	}
	return action.Result{Message: msg}, nil
}

// restartPatch is the strategic merge patch of kubectl rollout restart.
func restartPatch(now time.Time) ([]byte, error) {
	p := map[string]any{"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{RestartedAtAnnotation: now.Format(time.RFC3339)},
	}}}}
	b, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("restart patch: %w", err)
	}
	return b, nil
}

func patchWorkload(ctx context.Context, sess *cluster.Session, k resource.Kind, r resource.Ref, patch []byte) error {
	apps := sess.Clientset().AppsV1()
	opts := metav1.PatchOptions{FieldManager: FieldManager}
	var err error
	switch k.ID() {
	case resource.Deployments.ID():
		_, err = apps.Deployments(r.Namespace).Patch(ctx, r.Name, types.StrategicMergePatchType, patch, opts)
	case resource.StatefulSets.ID():
		_, err = apps.StatefulSets(r.Namespace).Patch(ctx, r.Name, types.StrategicMergePatchType, patch, opts)
	case resource.DaemonSets.ID():
		_, err = apps.DaemonSets(r.Namespace).Patch(ctx, r.Name, types.StrategicMergePatchType, patch, opts)
	default:
		err = fmt.Errorf("%s cannot be restarted", k.ID())
	}
	return err
}

func ptrInt32(p *int32, def int32) int32 {
	if p == nil {
		return def
	}
	return *p
}
