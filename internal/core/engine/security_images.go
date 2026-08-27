package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/core/security/images"
	"github.com/theo-mrn/vigie/internal/core/security/posture"
)

// imageProviderID is the ID of the image findings provider.
const imageProviderID = "images"

// imageProvider exposes known image vulnerability reports as findings
// (one per vulnerable image, Source "trivy" or "trivy-operator"). It only
// serves what is already in memory: Trivy Operator reports indexed from the
// cache, or the results of scans run (or loaded from disk) in this session.
type imageProvider struct{ ss *secState }

var (
	_ security.Provider      = (*imageProvider)(nil)
	_ security.FindingLister = (*imageProvider)(nil)
)

// ID implements security.Provider.
func (p *imageProvider) ID() string { return imageProviderID }

// Source implements security.Provider.
func (p *imageProvider) Source() contrib.Source { return contrib.Builtin }

// Findings implements security.Provider.
func (p *imageProvider) Findings(ref resource.Ref) []security.Finding {
	if k, ok := p.ss.st.kindByID(ref.Kind); !ok || !posture.IsWorkloadKind(k) {
		return nil
	}
	var reports []images.Report
	if x := p.ss.opIndex.Load(); x != nil && x.Len() > 0 {
		k, obj, err := p.ss.e.object(p.ss.st, ref)
		if err != nil {
			return nil
		}
		reports = p.ss.operatorReports(x, k, obj)
	} else {
		reports = p.ss.scannedReports(ref)
	}
	return images.ReportFindings(ref, reports)
}

// AllFindings implements security.FindingLister.
func (p *imageProvider) AllFindings(namespace string) []security.Finding {
	var out []security.Finding
	if x := p.ss.opIndex.Load(); x != nil && x.Len() > 0 {
		byTarget := map[resource.Ref][]images.Report{}
		var order []resource.Ref
		for _, r := range x.All() {
			if namespace != "" && r.Owner.Namespace != namespace {
				continue
			}
			ref := p.ss.ownerTarget(r.Owner)
			if _, ok := byTarget[ref]; !ok {
				order = append(order, ref)
			}
			byTarget[ref] = append(byTarget[ref], r.Report)
		}
		for _, ref := range order {
			out = append(out, images.ReportFindings(ref, byTarget[ref])...)
		}
		return out
	}
	p.ss.scanMu.Lock()
	defer p.ss.scanMu.Unlock()
	for key, reports := range p.ss.scanned {
		ref := parseRefKey(key)
		if namespace != "" && ref.Namespace != namespace {
			continue
		}
		out = append(out, images.ReportFindings(ref, reports)...)
	}
	return out
}

// refKey identifies a reference without its UID.
func refKey(ref resource.Ref) string { return ref.Kind + "\x00" + ref.Namespace + "\x00" + ref.Name }

func parseRefKey(key string) resource.Ref {
	var parts [3]string
	i := 0
	start := 0
	for j := 0; j < len(key) && i < 2; j++ {
		if key[j] == 0 {
			parts[i] = key[start:j]
			i++
			start = j + 1
		}
	}
	parts[i] = key[start:]
	return resource.Ref{Kind: parts[0], Namespace: parts[1], Name: parts[2]}
}

// scannedReports returns the CLI results remembered for ref.
func (ss *secState) scannedReports(ref resource.Ref) []images.Report {
	ss.scanMu.Lock()
	defer ss.scanMu.Unlock()
	return slices.Clone(ss.scanned[refKey(ref)])
}

func (ss *secState) remember(ref resource.Ref, reports []images.Report) {
	ss.scanMu.Lock()
	defer ss.scanMu.Unlock()
	if len(reports) == 0 {
		delete(ss.scanned, refKey(ref))
		return
	}
	ss.scanned[refKey(ref)] = reports
}

// --- Trivy Operator ----------------------------------------------------------------

// operatorKind returns the VulnerabilityReport kind when the Trivy Operator
// CRD is served.
func (ss *secState) operatorKind() (resource.Kind, bool) {
	return ss.st.sess.Registry().ByID(images.OperatorKindID)
}

// ensureOperator starts watching VulnerabilityReports (once per session)
// when the CRD exists, and keeps the report index up to date.
func (ss *secState) ensureOperator() bool {
	k, ok := ss.operatorKind()
	if !ok {
		return false
	}
	ss.opOnce.Do(func() {
		ss.e.watchKinds(ss.st, watchSpec{
			kinds: []resource.Kind{k}, debounce: depsDebounce, immediate: true,
			onChange: func() { ss.reindexOperator(k) },
		})
	})
	return true
}

// reindexOperator rebuilds the report index from the cache.
func (ss *secState) reindexOperator(k resource.Kind) {
	objs, cst := ss.st.sess.Cache().ListWithStatus(k, "")
	if cst.Forbidden {
		slog.Debug("security: vulnerability reports forbidden", "context", ss.st.name)
		ss.opSync.Store(true)
		return
	}
	prev := ss.opIndex.Load()
	x := ss.opCache.Index(objs)
	ss.opSync.Store(cst.Synced)
	if x != prev {
		ss.opIndex.Store(x)
		ss.dependenciesChanged()
	}
}

// operatorIndex returns the current index, building it synchronously the
// first time (ImageReports must answer from the first call).
func (ss *secState) operatorIndex(k resource.Kind) *images.OperatorIndex {
	if x := ss.opIndex.Load(); x != nil {
		return x
	}
	objs, _ := ss.st.sess.Cache().ListWithStatus(k, "")
	x := ss.opCache.Index(objs)
	ss.opIndex.CompareAndSwap(nil, x)
	return ss.opIndex.Load()
}

// operatorReports returns the reports of an object: Trivy Operator reports
// are attached to the controller running the pods (ReplicaSet for a
// Deployment, StatefulSet, DaemonSet, Job, CronJob) or to bare pods.
func (ss *secState) operatorReports(x *images.OperatorIndex, k resource.Kind, obj runtime.Object) []images.Report {
	m, err := meta.Accessor(obj)
	if err != nil {
		return nil
	}
	ns := m.GetNamespace()
	var out []images.Report
	add := func(kind, name string) { out = append(out, x.ByOwner(kind, ns, name)...) }
	switch k.ID() {
	case resource.Pods.ID():
		add("Pod", m.GetName())
		if or := controllerOf(m); or != nil {
			add(or.Kind, or.Name)
			if or.Kind == "Job" {
				if job, err := ss.st.sess.Cache().Get(ss.st.kind(resource.Jobs), ns, or.Name); err == nil {
					if jm, err := meta.Accessor(job); err == nil {
						if cj := controllerOf(jm); cj != nil {
							add(cj.Kind, cj.Name)
						}
					}
				}
			}
		}
	case resource.Deployments.ID():
		for _, rs := range ss.ownedBy(resource.ReplicaSets, ns, m.GetUID()) {
			if rm, err := meta.Accessor(rs); err == nil {
				add("ReplicaSet", rm.GetName())
			}
		}
	default:
		add(k.GVK.Kind, m.GetName())
	}
	images.SortReports(out)
	return out
}

// ownerTarget maps a report owner to the object findings are shown on:
// ReplicaSets owned by a Deployment are reported on the Deployment.
func (ss *secState) ownerTarget(o images.Owner) resource.Ref {
	ref := resource.Ref{Kind: kindIDOf(o.Kind), Namespace: o.Namespace, Name: o.Name}
	if o.Kind == "ReplicaSet" {
		if rs, err := ss.st.sess.Cache().Get(ss.st.kind(resource.ReplicaSets), o.Namespace, o.Name); err == nil {
			if m, err := meta.Accessor(rs); err == nil {
				ref.UID = m.GetUID()
				if or := controllerOf(m); or != nil && or.Kind == "Deployment" {
					return resource.Ref{Kind: resource.Deployments.ID(), Namespace: o.Namespace, Name: or.Name, UID: or.UID}
				}
			}
		}
	}
	return ref
}

// kindIDOf maps a Kubernetes kind name to a builtin kind ID ("ReplicaSet"
// → "replicasets.apps").
func kindIDOf(kind string) string {
	for _, k := range resource.Builtins() {
		if k.GVK.Kind == kind {
			return k.ID()
		}
	}
	return kind
}

// controllerOf returns the controller owner reference of an object (or its
// first owner when none is marked controller).
func controllerOf(m metav1.Object) *metav1.OwnerReference {
	refs := m.GetOwnerReferences()
	for i := range refs {
		if refs[i].Controller != nil && *refs[i].Controller {
			return &refs[i]
		}
	}
	if len(refs) > 0 {
		return &refs[0]
	}
	return nil
}

// ownedBy lists the cached objects of kind k in ns owned by uid.
func (ss *secState) ownedBy(k resource.Kind, ns string, uid types.UID) []runtime.Object {
	return ss.ownedByCtx(context.Background(), false, k, ns, uid)
}

// ownedByCtx is ownedBy; with wait it first waits (bounded) for
// the informer to sync, for on-demand network operations such as scans.
func (ss *secState) ownedByCtx(ctx context.Context, wait bool, k resource.Kind, ns string, uid types.UID) []runtime.Object {
	objs := ss.listCtx(ctx, wait, k, ns)
	var out []runtime.Object
	for _, o := range objs {
		m, err := meta.Accessor(o)
		if err != nil {
			continue
		}
		if slices.ContainsFunc(m.GetOwnerReferences(), func(r metav1.OwnerReference) bool { return r.UID == uid }) {
			out = append(out, o)
		}
	}
	return out
}

// syncWait bounds how long an on-demand operation waits for an informer.
const syncWait = 3 * time.Second

// listCtx lists cached objects; with wait it first waits up to
// syncWait for the informer to sync.
func (ss *secState) listCtx(ctx context.Context, wait bool, k resource.Kind, ns string) []runtime.Object {
	c := ss.st.sess.Cache()
	k = ss.st.kind(k)
	if wait {
		deadline := time.Now().Add(syncWait)
		for {
			if cst := c.Status(k, ns); cst.Synced || cst.Forbidden || time.Now().After(deadline) {
				break
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	objs, _ := c.ListWithStatus(k, ns)
	return objs
}

// --- image resolution (CLI) ---------------------------------------------------------

// resolveImages lists the images an object runs, with digests taken from a
// running pod when possible (the pod itself, or one of the workload's).
// With wait, it waits (bounded by ctx and syncWait) for the informers it reads.
func (ss *secState) resolveImages(ctx context.Context, wait bool, k resource.Kind, obj runtime.Object) ([]images.Image, error) {
	if k.ID() == resource.Pods.ID() {
		pod, ok := posture.Typed(k, obj).(*corev1.Pod)
		if !ok {
			return nil, fmt.Errorf("unexpected pod type %T", obj)
		}
		return podImages(pod), nil
	}
	w, ok := posture.WorkloadOf(k, obj)
	if !ok {
		return nil, fmt.Errorf("%s objects run no container", k.ID())
	}
	if pod := ss.runningPod(ctx, wait, k, w.Object); pod != nil {
		return podImages(pod), nil
	}
	var out []images.Image
	add := func(name, image string) {
		if image != "" {
			out = append(out, images.Image{Container: name, Image: image})
		}
	}
	for _, c := range w.Spec.InitContainers {
		add(c.Name, c.Image)
	}
	for _, c := range w.Spec.Containers {
		add(c.Name, c.Image)
	}
	return out, nil
}

// podImages lists the images of a pod, with the digests of its statuses.
func podImages(pod *corev1.Pod) []images.Image {
	ids := map[string]string{}
	for _, list := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, cs := range list {
			ids[cs.Name] = cs.ImageID
		}
	}
	var out []images.Image
	add := func(name, image string) {
		if image == "" {
			return
		}
		img := images.Image{Container: name, Image: image}
		img.Digest, img.Pinned = images.ParseImageID(ids[name])
		out = append(out, img)
	}
	for _, c := range pod.Spec.InitContainers {
		add(c.Name, c.Image)
	}
	for _, c := range pod.Spec.Containers {
		add(c.Name, c.Image)
	}
	return out
}

// runningPod finds a pod of a workload, preferring a running one whose
// containers report their image IDs.
func (ss *secState) runningPod(ctx context.Context, wait bool, k resource.Kind, owner *metav1.ObjectMeta) *corev1.Pod {
	ns := owner.Namespace
	owners := map[types.UID]bool{owner.UID: true}
	switch k.ID() {
	case resource.Deployments.ID():
		for _, rs := range ss.ownedByCtx(ctx, wait, resource.ReplicaSets, ns, owner.UID) {
			if m, err := meta.Accessor(rs); err == nil && replicasOf(rs) > 0 {
				owners[m.GetUID()] = true
			}
		}
	case resource.CronJobs.ID():
		for _, job := range ss.ownedByCtx(ctx, wait, resource.Jobs, ns, owner.UID) {
			if m, err := meta.Accessor(job); err == nil {
				owners[m.GetUID()] = true
			}
		}
	}
	podKind := ss.st.kind(resource.Pods)
	objs := ss.listCtx(ctx, wait, resource.Pods, ns)
	var best *corev1.Pod
	bestScore := -1
	for _, o := range objs {
		pod, ok := posture.Typed(podKind, o).(*corev1.Pod)
		if !ok || !slices.ContainsFunc(pod.OwnerReferences, func(r metav1.OwnerReference) bool { return owners[r.UID] }) {
			continue
		}
		score := 0
		if pod.Status.Phase == corev1.PodRunning {
			score += 2
		}
		if len(pod.Status.ContainerStatuses) > 0 && pod.Status.ContainerStatuses[0].ImageID != "" {
			score++
		}
		if score > bestScore {
			best, bestScore = pod, score
		}
	}
	return best
}

func replicasOf(o runtime.Object) int32 {
	if rs, ok := o.(*appsv1.ReplicaSet); ok {
		if rs.Spec.Replicas == nil {
			return 1
		}
		return *rs.Spec.Replicas
	}
	return 1
}

// --- Engine methods ------------------------------------------------------------------

// ImageReports returns the known vulnerability reports of the images of an
// object (pod or workload): Trivy Operator reports when the operator is
// installed, otherwise cached trivy CLI results (memory, then disk). It
// never scans.
func (e *engine) ImageReports(ref resource.Ref) []images.Report {
	st, _ := e.current()
	if st == nil {
		return nil
	}
	ss := e.sec(st)
	k, obj, err := e.object(st, ref)
	if err != nil || !posture.IsWorkloadKind(k) {
		return nil
	}
	if opKind, ok := ss.operatorKind(); ok {
		ss.ensureOperator()
		return slices.Clone(ss.operatorReports(ss.operatorIndex(opKind), k, obj))
	}
	imgs, err := ss.resolveImages(context.Background(), false, k, obj)
	if err != nil {
		return nil
	}
	var out []images.Report
	for _, img := range imgs {
		if r, ok := ss.cli.Cached(img); ok {
			out = append(out, r)
		}
	}
	if len(out) > 0 {
		before := ss.scannedReports(ref)
		ss.remember(ref, out)
		if len(before) != len(out) {
			ss.dependenciesChanged()
		}
	}
	return out
}

// ScanImages scans the images of an object with the trivy CLI, on demand
// (bounded concurrency, timeout, results cached by digest). With the Trivy
// Operator installed it returns the operator reports instead (no local
// scan). Every image gets a report; failed scans carry Err. The error is
// non-nil when no scanner is available or when every scan failed.
func (e *engine) ScanImages(ctx context.Context, ref resource.Ref) ([]images.Report, error) {
	st, _ := e.current()
	if st == nil {
		return nil, ErrNoSession
	}
	ss := e.sec(st)
	k, obj, err := e.object(st, ref)
	if err != nil {
		return nil, fmt.Errorf("scan images: %w", err)
	}
	if !posture.IsWorkloadKind(k) {
		return nil, fmt.Errorf("scan images: %s objects run no container", k.ID())
	}
	if opKind, ok := ss.operatorKind(); ok {
		ss.ensureOperator()
		return slices.Clone(ss.operatorReports(ss.operatorIndex(opKind), k, obj)), nil
	}
	if _, err := ss.cli.Path(); err != nil {
		return nil, fmt.Errorf("scan images: %w: %w", ErrNoScanner, err)
	}
	imgs, err := ss.resolveImages(ctx, true, k, obj)
	if err != nil {
		return nil, fmt.Errorf("scan images: %w", err)
	}
	reports := make([]images.Report, len(imgs))
	errs := make([]error, len(imgs))
	var wg sync.WaitGroup
	for i, img := range imgs {
		wg.Go(func() { reports[i], errs[i] = ss.cli.Scan(ctx, img) })
	}
	wg.Wait()
	images.SortReports(reports)
	ss.remember(ref, reports)
	ss.dependenciesChanged()
	if len(imgs) > 0 && !slices.ContainsFunc(errs, func(err error) bool { return err == nil }) {
		return reports, fmt.Errorf("scan images of %s: %w", ref, errors.Join(errs...))
	}
	return reports, nil
}

// Scanner describes the available image scanner: "trivy-operator" when its
// CRD is served, "trivy <version>" (or "trivy" while the version is being
// probed) when the CLI is usable, "" otherwise.
func (e *engine) Scanner() string {
	st, _ := e.current()
	if st == nil {
		return ""
	}
	ss := e.sec(st)
	if _, ok := ss.operatorKind(); ok {
		ss.ensureOperator()
		return images.SourceOperator
	}
	d := ss.cli.Describe()
	if d != "" && ss.cli.Version() == "" {
		ss.versionOnce.Do(func() {
			e.goBackground(func(ctx context.Context) {
				if _, err := ss.cli.ProbeVersion(ctx); err != nil {
					slog.Debug("security: trivy version probe failed", "err", err)
				}
			})
		})
	}
	return d
}
