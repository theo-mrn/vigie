package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

var _ action.ParamResolver = (*rollbackAction)(nil)

// rollbackAction rolls a Deployment, StatefulSet, or DaemonSet back to a
// previous revision using its ReplicaSet or ControllerRevision history.
type rollbackAction struct{ env *env }

func (a *rollbackAction) Descriptor() action.Descriptor {
	return descriptor(action.Descriptor{
		ID: IDRollback, Title: "Rollback", Key: "u", Writes: true,
		Params: []action.Param{{
			Name: "revision", Prompt: "Target revision", Default: Auto,
		}},
	})
}

func (a *rollbackAction) Applies(k resource.Kind) bool {
	return isAny(k, resource.Deployments, resource.StatefulSets, resource.DaemonSets) && k.Can("patch")
}

// ResolveParams implements action.ParamResolver: populates Choices with
// non-current revisions formatted as "<rev>  <images>  (<cause>)" and
// defaults to the highest non-current revision.
func (a *rollbackAction) ResolveParams(ctx context.Context, t action.Target) ([]action.Param, error) {
	params := a.Descriptor().Params
	if len(t.Refs) == 0 {
		return params, errNoTarget(IDRollback)
	}
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return params, err
	}
	plan, err := loadRollbackState(ctx, sess, t.Kind, t.Refs[0], true)
	if err != nil {
		return params, err
	}
	var choices []string
	for i := range plan.revs {
		if plan.revs[i].Current {
			continue
		}
		choices = append(choices, formatRevisionChoice(&plan.revs[i]))
	}
	if len(choices) == 0 {
		params[0].Prompt = "Target revision (no previous revisions found)"
		params[0].Default = ""
		return params, nil
	}
	params[0].Choices = choices
	params[0].Default = choices[0]
	if raw := strings.TrimSpace(t.Params["revision"]); raw != "" && !strings.EqualFold(raw, Auto) {
		if want, ok := parseRevisionNumber(raw); ok {
			for _, c := range choices {
				if n, ok := parseRevisionNumber(c); ok && n == want {
					params[0].Default = c
					break
				}
			}
		}
	}
	return params, nil
}

type rollbackState struct {
	revs    []render.Revision
	current *render.Revision
	paused  bool
	// Raw source objects keyed by revision name.
	rsByName map[string]*appsv1.ReplicaSet
	crByName map[string]*appsv1.ControllerRevision
}

func (s *rollbackState) selectTarget(param string) (*render.Revision, error) {
	param = strings.TrimSpace(param)
	if param == "" || strings.EqualFold(param, Auto) {
		for i := range s.revs {
			if !s.revs[i].Current {
				return &s.revs[i], nil
			}
		}
		return nil, userErrorf("no previous revision available to roll back to")
	}
	want, ok := parseRevisionNumber(param)
	if !ok {
		return nil, userErrorf("revision: %q is not a revision number", param)
	}
	for i := range s.revs {
		if s.revs[i].Number == want {
			return &s.revs[i], nil
		}
	}
	return nil, userErrorf("revision %d not found", want)
}

func (a *rollbackAction) prepare(ctx context.Context, t action.Target) (*cluster.Session, *rollbackState, *render.Revision, error) {
	if len(t.Refs) == 0 {
		return nil, nil, nil, errNoTarget(IDRollback)
	}
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return nil, nil, nil, err
	}
	r := t.Refs[0]
	st, err := loadRollbackState(ctx, sess, t.Kind, r, false)
	if err != nil {
		return nil, nil, nil, err
	}
	if st.paused {
		return nil, nil, nil, &userError{
			msg:   fmt.Sprintf("deployment %s is paused: resume it first (kubectl rollout resume)", refLabel(r)),
			cause: errPaused,
		}
	}
	target, err := st.selectTarget(t.Params["revision"])
	if err != nil {
		return nil, nil, nil, err
	}
	if target.Current {
		return nil, nil, nil, userErrorf("%s %s is already at revision %d", kindLabel(t.Kind), refLabel(r), target.Number)
	}
	return sess, st, target, nil
}

func (a *rollbackAction) Preview(ctx context.Context, t action.Target) (action.Preview, error) {
	_, st, target, err := a.prepare(ctx, t)
	if err != nil {
		return action.Preview{}, err
	}
	r := t.Refs[0]
	fromLabel := "current"
	fromYAML := ""
	if st.current != nil {
		fromLabel = fmt.Sprintf("revision %d (current)", st.current.Number)
		fromYAML = st.current.TemplateYAML
	}
	toLabel := fmt.Sprintf("revision %d (target)", target.Number)
	summary := fmt.Sprintf("Roll back %s %s to revision %d (context %s).", kindLabel(t.Kind), refLabel(r), target.Number, t.Context)
	if st.current != nil {
		summary = fmt.Sprintf("Roll back %s %s from revision %d to revision %d (context %s).", kindLabel(t.Kind), refLabel(r), st.current.Number, target.Number, t.Context)
	}
	if target.ChangeCause != "" {
		summary += "\nCause: " + target.ChangeCause
	}
	diff := render.RevisionDiff(fromLabel, toLabel, fromYAML, target.TemplateYAML)
	return action.Preview{Summary: summary, Diff: diff}, nil
}

func (a *rollbackAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	sess, st, target, err := a.prepare(ctx, t)
	if err != nil {
		return action.Result{}, err
	}
	r := t.Refs[0]
	var patch []byte
	switch t.Kind.ID() {
	case resource.Deployments.ID():
		rs := st.rsByName[target.Name]
		if rs == nil {
			return action.Result{}, userErrorf("replicaset %s for revision %d not found", target.Name, target.Number)
		}
		patch, err = deploymentRollbackPatch(rs)
	case resource.StatefulSets.ID(), resource.DaemonSets.ID():
		cr := st.crByName[target.Name]
		if cr == nil {
			return action.Result{}, userErrorf("controllerrevision %s for revision %d not found", target.Name, target.Number)
		}
		if len(cr.Data.Raw) == 0 {
			return action.Result{}, userErrorf("controllerrevision %s has empty data", cr.Name)
		}
		patch = cr.Data.Raw
	default:
		return action.Result{}, fmt.Errorf("%s cannot be rolled back", t.Kind.ID())
	}
	if err != nil {
		return action.Result{}, err
	}
	rctx, cancel := withTimeout(ctx)
	defer cancel()
	if err := patchWorkload(rctx, sess, t.Kind, r, patch); err != nil {
		return action.Result{}, friendly(err, op{verb: "patch", resource: t.Kind.GVR.Resource, namespace: r.Namespace, name: r.Name})
	}
	return action.Result{
		Message: fmt.Sprintf("Rolled back %s %s to revision %d", kindLabel(t.Kind), refLabel(r), target.Number),
	}, nil
}

func deploymentRollbackPatch(rs *appsv1.ReplicaSet) ([]byte, error) {
	tmpl := rs.Spec.Template.DeepCopy()
	if len(tmpl.Labels) > 0 {
		delete(tmpl.Labels, render.PodTemplateHashLabel)
		if len(tmpl.Labels) == 0 {
			tmpl.Labels = nil
		}
	}
	rawTmpl, err := json.Marshal(tmpl)
	if err != nil {
		return nil, fmt.Errorf("marshal template: %w", err)
	}
	var tmplMap map[string]any
	if err := json.Unmarshal(rawTmpl, &tmplMap); err != nil {
		return nil, fmt.Errorf("unmarshal template: %w", err)
	}
	tmplMap["$patch"] = "replace"

	// Match kubectl rollout undo: copy change-cause annotation if present,
	// otherwise clear it.
	var causeVal any
	if cause := rs.Annotations[render.ChangeCauseAnnotation]; cause != "" {
		causeVal = cause
	}
	patchObj := map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]any{
				render.ChangeCauseAnnotation: causeVal,
			},
		},
		"spec": map[string]any{
			"template": tmplMap,
		},
	}
	b, err := json.Marshal(patchObj)
	if err != nil {
		return nil, fmt.Errorf("rollback patch: %w", err)
	}
	return b, nil
}

func loadRollbackState(ctx context.Context, sess *cluster.Session, k resource.Kind, r resource.Ref, useCache bool) (*rollbackState, error) {
	st := &rollbackState{}
	switch k.ID() {
	case resource.Deployments.ID():
		d, err := getDeployment(ctx, sess, k, r, useCache)
		if err != nil {
			return nil, err
		}
		st.paused = d.Spec.Paused
		rss, err := listReplicaSets(ctx, sess, r.Namespace, useCache)
		if err != nil {
			return nil, err
		}
		st.revs = render.DeploymentRevisions(d, rss)
		st.rsByName = make(map[string]*appsv1.ReplicaSet, len(rss))
		for _, rs := range rss {
			st.rsByName[rs.Name] = rs
		}
	case resource.StatefulSets.ID():
		s, err := getStatefulSet(ctx, sess, k, r, useCache)
		if err != nil {
			return nil, err
		}
		crs, err := listControllerRevisions(ctx, sess, r.Namespace, useCache)
		if err != nil {
			return nil, err
		}
		st.revs = render.ControllerRevisions(s.UID, s.Status.CurrentRevision, crs)
		st.crByName = make(map[string]*appsv1.ControllerRevision, len(crs))
		for _, cr := range crs {
			st.crByName[cr.Name] = cr
		}
	case resource.DaemonSets.ID():
		ds, err := getDaemonSet(ctx, sess, k, r, useCache)
		if err != nil {
			return nil, err
		}
		crs, err := listControllerRevisions(ctx, sess, r.Namespace, useCache)
		if err != nil {
			return nil, err
		}
		st.revs = render.ControllerRevisions(ds.UID, "", crs)
		st.crByName = make(map[string]*appsv1.ControllerRevision, len(crs))
		for _, cr := range crs {
			st.crByName[cr.Name] = cr
		}
	default:
		return nil, fmt.Errorf("%s cannot be rolled back", k.ID())
	}
	for i := range st.revs {
		if st.revs[i].Current {
			st.current = &st.revs[i]
			break
		}
	}
	return st, nil
}

func getDeployment(ctx context.Context, sess *cluster.Session, k resource.Kind, r resource.Ref, useCache bool) (*appsv1.Deployment, error) {
	if useCache {
		obj, err := cachedOrLive(ctx, sess, k, r)
		if err != nil {
			return nil, err
		}
		return typedAs[appsv1.Deployment](obj)
	}
	rctx, cancel := withTimeout(ctx)
	defer cancel()
	d, err := sess.Clientset().AppsV1().Deployments(r.Namespace).Get(rctx, r.Name, metav1.GetOptions{})
	if err != nil {
		return nil, friendly(err, op{verb: "get", resource: k.GVR.Resource, namespace: r.Namespace, name: r.Name})
	}
	return d, nil
}

func getStatefulSet(ctx context.Context, sess *cluster.Session, k resource.Kind, r resource.Ref, useCache bool) (*appsv1.StatefulSet, error) {
	if useCache {
		obj, err := cachedOrLive(ctx, sess, k, r)
		if err != nil {
			return nil, err
		}
		return typedAs[appsv1.StatefulSet](obj)
	}
	rctx, cancel := withTimeout(ctx)
	defer cancel()
	s, err := sess.Clientset().AppsV1().StatefulSets(r.Namespace).Get(rctx, r.Name, metav1.GetOptions{})
	if err != nil {
		return nil, friendly(err, op{verb: "get", resource: k.GVR.Resource, namespace: r.Namespace, name: r.Name})
	}
	return s, nil
}

func getDaemonSet(ctx context.Context, sess *cluster.Session, k resource.Kind, r resource.Ref, useCache bool) (*appsv1.DaemonSet, error) {
	if useCache {
		obj, err := cachedOrLive(ctx, sess, k, r)
		if err != nil {
			return nil, err
		}
		return typedAs[appsv1.DaemonSet](obj)
	}
	rctx, cancel := withTimeout(ctx)
	defer cancel()
	ds, err := sess.Clientset().AppsV1().DaemonSets(r.Namespace).Get(rctx, r.Name, metav1.GetOptions{})
	if err != nil {
		return nil, friendly(err, op{verb: "get", resource: k.GVR.Resource, namespace: r.Namespace, name: r.Name})
	}
	return ds, nil
}

func listReplicaSets(ctx context.Context, sess *cluster.Session, ns string, useCache bool) ([]*appsv1.ReplicaSet, error) {
	if useCache {
		if objs, ok := cachedList(sess, resource.ReplicaSets, ns); ok {
			return convertList[appsv1.ReplicaSet](objs)
		}
	}
	rctx, cancel := withTimeout(ctx)
	defer cancel()
	list, err := sess.Clientset().AppsV1().ReplicaSets(ns).List(rctx, metav1.ListOptions{})
	if err != nil {
		return nil, friendly(err, op{verb: "list", resource: "replicasets", namespace: ns})
	}
	out := make([]*appsv1.ReplicaSet, len(list.Items))
	for i := range list.Items {
		out[i] = &list.Items[i]
	}
	return out, nil
}

func listControllerRevisions(ctx context.Context, sess *cluster.Session, ns string, useCache bool) ([]*appsv1.ControllerRevision, error) {
	if useCache {
		if objs, ok := cachedList(sess, resource.ControllerRevisions, ns); ok {
			return convertList[appsv1.ControllerRevision](objs)
		}
	}
	rctx, cancel := withTimeout(ctx)
	defer cancel()
	list, err := sess.Clientset().AppsV1().ControllerRevisions(ns).List(rctx, metav1.ListOptions{})
	if err != nil {
		return nil, friendly(err, op{verb: "list", resource: "controllerrevisions", namespace: ns})
	}
	out := make([]*appsv1.ControllerRevision, len(list.Items))
	for i := range list.Items {
		out[i] = &list.Items[i]
	}
	return out, nil
}

func cachedList(sess *cluster.Session, k resource.Kind, ns string) ([]runtime.Object, bool) {
	c := sess.Cache()
	if c == nil || !c.HasSynced(k, ns) {
		return nil, false
	}
	objs, st := c.ListWithStatus(k, ns)
	if !st.Synced || st.Forbidden || st.Err != nil {
		return nil, false
	}
	return objs, true
}

func convertList[T any, PT interface {
	*T
	runtime.Object
}](objs []runtime.Object) ([]PT, error) {
	out := make([]PT, 0, len(objs))
	for _, o := range objs {
		item, err := typedAs[T, PT](o)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}

func formatRevisionChoice(rev *render.Revision) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d", rev.Number)
	if len(rev.Images) > 0 {
		fmt.Fprintf(&b, "  %s", strings.Join(rev.Images, ", "))
	}
	if rev.ChangeCause != "" {
		fmt.Fprintf(&b, "  (%s)", rev.ChangeCause)
	}
	return b.String()
}

func parseRevisionNumber(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	fields := strings.Fields(s)
	n, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// pauseAction pauses or resumes a Deployment rollout.
type pauseAction struct {
	env   *env
	pause bool
}

func (a *pauseAction) Descriptor() action.Descriptor {
	if a.pause {
		return descriptor(action.Descriptor{ID: IDPause, Title: "Pause rollout", Key: "p", Writes: true, Multi: true})
	}
	return descriptor(action.Descriptor{ID: IDResume, Title: "Resume rollout", Key: "R", Writes: true, Multi: true})
}

func (a *pauseAction) Applies(k resource.Kind) bool {
	return is(k, resource.Deployments) && k.Can("patch")
}

func (a *pauseAction) stateLabel() string {
	if a.pause {
		return "paused"
	}
	return "running"
}

func (a *pauseAction) pastVerb() string {
	if a.pause {
		return "Paused"
	}
	return "Resumed"
}

func (a *pauseAction) Preview(ctx context.Context, t action.Target) (action.Preview, error) {
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return action.Preview{}, err
	}
	var b strings.Builder
	what := "Resume rollout"
	if a.pause {
		what = "Pause rollout"
	}
	fmt.Fprintf(&b, "%s (context %s):\n", what, t.Context)
	diff := ""
	for _, r := range t.Refs {
		line := "  • " + refLabel(r)
		rctx, cancel := context.WithTimeout(ctx, RequestTimeout/6)
		d, err := sess.Clientset().AppsV1().Deployments(r.Namespace).Get(rctx, r.Name, metav1.GetOptions{})
		cancel()
		switch {
		case err != nil:
			line += ": " + friendly(err, op{verb: "get", resource: "deployments", namespace: r.Namespace, name: r.Name}).Error()
		case d.Spec.Paused == a.pause:
			line += ": already " + a.stateLabel() + " (no change)"
		case len(t.Refs) == 1:
			name := t.Kind.ID() + "/" + refLabel(r)
			diff = render.RevisionDiff(name+" (live)", name+" (patched)",
				fmt.Sprintf("spec:\n  paused: %t\n", d.Spec.Paused),
				fmt.Sprintf("spec:\n  paused: %t\n", a.pause))
		}
		b.WriteString(line + "\n")
	}
	return action.Preview{Summary: strings.TrimRight(b.String(), "\n"), Diff: diff}, nil
}

func (a *pauseAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return action.Result{}, err
	}
	patch := []byte(`{"spec":{"paused":false}}`)
	if a.pause {
		patch = []byte(`{"spec":{"paused":true}}`)
	}
	var errs []error
	for _, r := range t.Refs {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		rctx, cancel := withTimeout(ctx)
		perr := patchWorkload(rctx, sess, t.Kind, r, patch)
		cancel()
		if perr != nil {
			errs = append(errs, friendly(perr, op{verb: "patch", resource: t.Kind.GVR.Resource, namespace: r.Namespace, name: r.Name}))
		}
	}
	done := len(t.Refs) - len(errs)
	msg := fmt.Sprintf("%s %s", a.pastVerb(), plural(done, "deployment"))
	if len(t.Refs) == 1 && done == 1 {
		msg = fmt.Sprintf("%s deployment %s", a.pastVerb(), refLabel(t.Refs[0]))
	}
	if len(errs) > 0 {
		return action.Result{Message: msg}, errors.Join(errs...)
	}
	return action.Result{Message: msg}, nil
}
