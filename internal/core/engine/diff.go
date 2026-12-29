package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/diff"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

// Diff compares an object or namespace across two kubeconfig contexts. It
// reads both API servers directly: an informer that has not synced on the
// other context must not look like a missing object, and neither must an
// object the user may not read (an error, or Result.Skipped).
func (e *engine) Diff(ctx context.Context, req diff.Request) (diff.Result, error) {
	if req.LeftContext == "" || req.RightContext == "" {
		return diff.Result{}, errors.New("diff: both left and right contexts are required")
	}
	if req.KindID == "" || req.Name == "" {
		req.KindID = resource.Namespaces.ID()
	}
	object := req.KindID != resource.Namespaces.ID()
	if object && !diff.Supported(req.KindID) {
		return diff.Result{}, fmt.Errorf("diff: %s cannot be compared between contexts", req.KindID)
	}

	var left, right *state
	err := bothSides(
		func() (err error) { left, err = e.diffState(ctx, req.LeftContext); return err },
		func() (err error) { right, err = e.diffState(ctx, req.RightContext); return err },
	)
	if err != nil {
		return diff.Result{}, err
	}
	if req.Namespace == "" {
		req.Namespace = left.sess.Namespace
	}

	var res diff.Result
	if object {
		res, err = e.diffObject(ctx, left, right, req)
	} else {
		res, err = e.diffNamespace(ctx, left, right, req.Namespace)
	}
	if err != nil {
		return diff.Result{}, err
	}
	res.LeftContext, res.RightContext = req.LeftContext, req.RightContext
	res.Namespace, res.Name = req.Namespace, req.Name
	return res, nil
}

// diffState returns the state of a context, opening its session if needed.
func (e *engine) diffState(ctx context.Context, name string) (*state, error) {
	if st, _ := e.current(); st != nil && st.impersonating && st.name == name {
		return st, nil // stay on the identity shown in the header
	}
	sess, err := e.mgr.Open(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("diff: open context %s: %w", name, err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, ErrNoSession
	}
	return e.stateForLocked(name, sess), nil
}

func (e *engine) diffObject(ctx context.Context, left, right *state, req diff.Request) (diff.Result, error) {
	k, ok := left.kindByID(req.KindID)
	if !ok {
		return diff.Result{}, fmt.Errorf("diff: unknown kind %q", req.KindID)
	}
	var lObj, rObj runtime.Object
	err := bothSides(
		func() (err error) { lObj, err = getDiffObject(ctx, left, req); return err },
		func() (err error) { rObj, err = getDiffObject(ctx, right, req); return err },
	)
	if err != nil {
		return diff.Result{}, err
	}
	return diff.CompareObjects(lObj, rObj, k, e.diffFindings(left, k, lObj), e.diffFindings(right, k, rObj)), nil
}

func (e *engine) diffFindings(st *state, k resource.Kind, o runtime.Object) []security.Finding {
	if o == nil {
		return nil
	}
	f, _ := e.sec(st).compute(k, o)
	return f
}

func (e *engine) diffNamespace(ctx context.Context, left, right *state, ns string) (diff.Result, error) {
	var lists [2]map[string][]runtime.Object // kind ID → objects
	var failed [2]map[string]error
	read := func(side int, st *state) func() error {
		return func() error {
			lists[side], failed[side] = listDiffObjects(ctx, st, ns)
			return nil
		}
	}
	if err := bothSides(read(0, left), read(1, right)); err != nil {
		return diff.Result{}, err
	}

	var skipped []string
	var errs []error
	objs := [2]map[string]runtime.Object{{}, {}}
	var findings [2][]security.Finding
	for _, k := range diff.Kinds {
		unread := false
		for side, st := range []*state{left, right} {
			err := failed[side][k.ID()]
			if err == nil {
				continue
			}
			unread = true
			errs = append(errs, fmt.Errorf("%s on %s: %w", k.Title(), st.name, err))
			why := "unreadable"
			if apierrors.IsForbidden(err) {
				why = "forbidden"
			}
			skipped = append(skipped, fmt.Sprintf("%s (%s on %s)", k.Title(), why, st.name))
		}
		if unread {
			continue
		}
		for side, st := range []*state{left, right} {
			for _, o := range lists[side][k.ID()] {
				m, err := meta.Accessor(o)
				if err != nil || diff.Ignored(k.ID(), m.GetName()) {
					continue
				}
				objs[side][k.ID()+"/"+m.GetName()] = o
				findings[side] = append(findings[side], e.diffFindings(st, k, o)...)
			}
		}
	}
	if len(skipped) > 0 && !slices.ContainsFunc(diff.Kinds, func(k resource.Kind) bool {
		return failed[0][k.ID()] == nil && failed[1][k.ID()] == nil
	}) {
		return diff.Result{}, fmt.Errorf("diff: nothing could be compared: %w", errs[0])
	}
	res := diff.CompareNamespaces(objs[0], objs[1], findings[0], findings[1])
	res.Skipped = skipped
	return res, nil
}

// bothSides runs the two sides of a comparison at the same time: they are
// different clusters.
func bothSides(left, right func() error) error {
	var wg sync.WaitGroup
	var rErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		rErr = right()
	}()
	lErr := left()
	wg.Wait()
	return errors.Join(lErr, rErr)
}

// getDiffObject reads one object; nil without error when it does not exist.
func getDiffObject(ctx context.Context, st *state, req diff.Request) (runtime.Object, error) {
	cs, ns, opts := st.sess.Clientset(), req.Namespace, metav1.GetOptions{}
	var o runtime.Object
	var err error
	switch req.KindID {
	case resource.Deployments.ID():
		o, err = cs.AppsV1().Deployments(ns).Get(ctx, req.Name, opts)
	case resource.StatefulSets.ID():
		o, err = cs.AppsV1().StatefulSets(ns).Get(ctx, req.Name, opts)
	case resource.DaemonSets.ID():
		o, err = cs.AppsV1().DaemonSets(ns).Get(ctx, req.Name, opts)
	case resource.ConfigMaps.ID():
		o, err = cs.CoreV1().ConfigMaps(ns).Get(ctx, req.Name, opts)
	case resource.Services.ID():
		o, err = cs.CoreV1().Services(ns).Get(ctx, req.Name, opts)
	case resource.Ingresses.ID():
		o, err = cs.NetworkingV1().Ingresses(ns).Get(ctx, req.Name, opts)
	default:
		return nil, fmt.Errorf("diff: unsupported kind %q", req.KindID)
	}
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil //nolint:nilnil // missing on this side is a result, not a failure
	case err != nil:
		return nil, fmt.Errorf("diff: read %s/%s on %s: %w", ns, req.Name, st.name, err)
	}
	return o, nil
}

// listDiffObjects lists the compared kinds of a namespace, and the error of
// each kind that could not be read.
func listDiffObjects(ctx context.Context, st *state, ns string) (map[string][]runtime.Object, map[string]error) {
	cs, opts := st.sess.Clientset(), metav1.ListOptions{}
	out, failed := map[string][]runtime.Object{}, map[string]error{}
	for _, k := range diff.Kinds {
		var list runtime.Object
		var err error
		switch k.ID() {
		case resource.Deployments.ID():
			list, err = cs.AppsV1().Deployments(ns).List(ctx, opts)
		case resource.StatefulSets.ID():
			list, err = cs.AppsV1().StatefulSets(ns).List(ctx, opts)
		case resource.DaemonSets.ID():
			list, err = cs.AppsV1().DaemonSets(ns).List(ctx, opts)
		case resource.ConfigMaps.ID():
			list, err = cs.CoreV1().ConfigMaps(ns).List(ctx, opts)
		case resource.Services.ID():
			list, err = cs.CoreV1().Services(ns).List(ctx, opts)
		case resource.Ingresses.ID():
			list, err = cs.NetworkingV1().Ingresses(ns).List(ctx, opts)
		}
		if err == nil {
			out[k.ID()], err = meta.ExtractList(list)
		}
		if err != nil {
			failed[k.ID()] = err
		}
	}
	return out, failed
}
