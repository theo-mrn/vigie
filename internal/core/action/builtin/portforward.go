package builtin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
	streamhttp "k8s.io/streaming/pkg/httpstream"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	pf "github.com/theo-mrn/vigie/internal/core/portforward"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// portForwardAction starts a background port-forward to a pod, a container
// or a service (resolved to one of its ready pods), listening on 127.0.0.1
// only. It is audited: it opens a path into the cluster network.
type portForwardAction struct {
	env *env
	fwd Forwarder
}

func (a *portForwardAction) Descriptor() action.Descriptor {
	return descriptor(action.Descriptor{
		ID: IDPortForward, Title: "Port-forward", Key: "p", Audit: true,
		Params: []action.Param{
			{Name: "remotePort", Prompt: "Remote port, number or name (auto = first declared port)", Default: Auto},
			{Name: "localPort", Prompt: "Local port on 127.0.0.1 (auto = same as remote, or any free port)", Default: Auto},
		},
	})
}

func (a *portForwardAction) Applies(k resource.Kind) bool {
	return is(k, resource.Pods) || is(k, resource.Services) || k.ID() == resource.Containers.ID()
}

// forwardPlan is a resolved port-forward.
type forwardPlan struct {
	sess        *cluster.Session
	namespace   string
	pod         string
	remote      int    // pod port
	servicePort int    // service port, for services
	local       int    // 0 = any
	localAuto   bool   // local port was not chosen by the user
	via         string // "svc/api:80 → " for services
}

func (a *portForwardAction) resolve(ctx context.Context, t action.Target) (forwardPlan, error) {
	// Port choices offered by ResolveParams ("8080/TCP (http)") are accepted too.
	remoteParam := normalizePort(t.Params["remotePort"])
	localParam := normalizePort(t.Params["localPort"])
	var fp forwardPlan
	if is(t.Kind, resource.Services) {
		sess, err := a.env.session(ctx, t)
		if err != nil {
			return fp, err
		}
		fp, err = resolveService(ctx, sess, t.Refs[0], remoteParam)
		if err != nil {
			return fp, err
		}
		fp.sess = sess
	} else {
		pt, err := resolvePod(ctx, a.env, t)
		if err != nil {
			return fp, err
		}
		if pt.pod.Status.Phase != corev1.PodRunning {
			return fp, userErrorf("pod %s/%s is %s: cannot forward to it", pt.pod.Namespace, pt.pod.Name, pt.pod.Status.Phase)
		}
		onlyContainer := ""
		if t.Kind.ID() == resource.Containers.ID() {
			onlyContainer = pt.container
		}
		port, err := podPort(pt.pod, onlyContainer, remoteParam)
		if err != nil {
			return fp, err
		}
		fp = forwardPlan{sess: pt.sess, namespace: pt.pod.Namespace, pod: pt.pod.Name, remote: port}
	}
	switch localParam {
	case "", Auto:
		fp.localAuto = true
		fp.local = fp.remote
		if fp.servicePort != 0 {
			fp.local = fp.servicePort
		}
	default:
		n, err := strconv.Atoi(localParam)
		if err != nil || n < 0 || n > 65535 {
			return fp, userErrorf("localPort: %q is not a port number", localParam)
		}
		fp.local = n
	}
	return fp, nil
}

// podPort resolves a port of a pod: a number, a container port name, or
// the first declared port (of one container, when given).
func podPort(p *corev1.Pod, container, param string) (int, error) {
	if param != "" && param != Auto {
		if n, err := strconv.Atoi(param); err == nil {
			if n < 1 || n > 65535 {
				return 0, userErrorf("remotePort: %d is not a valid port", n)
			}
			return n, nil
		}
		if n, ok := namedPort(p, param); ok {
			return n, nil
		}
		return 0, userErrorf("pod %s/%s has no port named %q", p.Namespace, p.Name, param)
	}
	for _, c := range p.Spec.Containers {
		if container != "" && c.Name != container {
			continue
		}
		for _, cp := range c.Ports {
			if cp.Protocol == "" || cp.Protocol == corev1.ProtocolTCP {
				return int(cp.ContainerPort), nil
			}
		}
	}
	return 0, userErrorf("pod %s/%s declares no TCP port: set remotePort", p.Namespace, p.Name)
}

func namedPort(p *corev1.Pod, name string) (int, bool) {
	for _, c := range p.Spec.Containers {
		for _, cp := range c.Ports {
			if cp.Name == name {
				return int(cp.ContainerPort), true
			}
		}
	}
	return 0, false
}

// resolveService picks a service port and a ready pod behind it, mapping
// the targetPort (number or name) to the pod port.
func resolveService(ctx context.Context, sess *cluster.Session, ref resource.Ref, param string) (forwardPlan, error) {
	cs := sess.Clientset()
	rctx, cancel := withTimeout(ctx)
	defer cancel()
	svc, err := cs.CoreV1().Services(ref.Namespace).Get(rctx, ref.Name, metav1.GetOptions{})
	if err != nil {
		return forwardPlan{}, friendly(err, op{verb: "get", resource: "services", namespace: ref.Namespace, name: ref.Name})
	}
	if len(svc.Spec.Selector) == 0 {
		return forwardPlan{}, userErrorf("service %s has no selector: forward to one of its pods instead", refLabel(ref))
	}
	var sp *corev1.ServicePort
	for i := range svc.Spec.Ports {
		p := &svc.Spec.Ports[i]
		if p.Protocol != "" && p.Protocol != corev1.ProtocolTCP {
			continue
		}
		if param == "" || param == Auto || param == p.Name || param == strconv.Itoa(int(p.Port)) {
			sp = p
			break
		}
	}
	if sp == nil {
		if param == "" || param == Auto {
			return forwardPlan{}, userErrorf("service %s has no TCP port", refLabel(ref))
		}
		return forwardPlan{}, userErrorf("service %s has no port %q", refLabel(ref), param)
	}
	pods, err := cs.CoreV1().Pods(ref.Namespace).List(rctx, metav1.ListOptions{
		LabelSelector: labels.SelectorFromSet(svc.Spec.Selector).String(),
	})
	if err != nil {
		return forwardPlan{}, friendly(err, op{verb: "list", resource: "pods", namespace: ref.Namespace})
	}
	items := pods.Items
	slices.SortFunc(items, func(a, b corev1.Pod) int { return strings.Compare(a.Name, b.Name) })
	var pod *corev1.Pod
	for i := range items {
		if items[i].DeletionTimestamp == nil && podReady(&items[i]) {
			pod = &items[i]
			break
		}
	}
	if pod == nil {
		return forwardPlan{}, userErrorf("service %s has no ready pod", refLabel(ref))
	}
	remote, err := targetPort(pod, sp)
	if err != nil {
		return forwardPlan{}, err
	}
	return forwardPlan{
		namespace: pod.Namespace, pod: pod.Name, remote: remote, servicePort: int(sp.Port),
		via: fmt.Sprintf("svc/%s:%d → ", ref.Name, sp.Port),
	}, nil
}

// targetPort maps a service port to the pod port (named target ports are
// looked up in the pod's containers).
func targetPort(p *corev1.Pod, sp *corev1.ServicePort) (int, error) {
	tp := sp.TargetPort
	switch {
	case tp.Type == intstr.String && tp.StrVal != "":
		if n, ok := namedPort(p, tp.StrVal); ok {
			return n, nil
		}
		return 0, userErrorf("pod %s/%s has no port named %q (service targetPort)", p.Namespace, p.Name, tp.StrVal)
	case tp.Type == intstr.Int && tp.IntVal > 0:
		return int(tp.IntVal), nil
	}
	return int(sp.Port), nil
}

func podReady(p *corev1.Pod) bool {
	if p.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func (a *portForwardAction) Preview(ctx context.Context, t action.Target) (action.Preview, error) {
	fp, err := a.resolve(ctx, t)
	if err != nil {
		return action.Preview{}, err
	}
	local := strconv.Itoa(fp.local)
	if fp.local == 0 {
		local = "<any free port>"
	}
	return action.Preview{Summary: fmt.Sprintf(
		"Forward %s:%s → %spod %s/%s:%d (context %s), in the background until you stop it or quit.\n"+
			"Listens on %s only. Needs permission to create pods/portforward. Recorded in the audit log.",
		pf.Address, local, fp.via, fp.namespace, fp.pod, fp.remote, t.Context, pf.Address)}, nil
}

func (a *portForwardAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	fp, err := a.resolve(ctx, t)
	if err != nil {
		return action.Result{}, err
	}
	sess := fp.sess
	targetRef := t.Refs[0]
	remoteParam := t.Params["remotePort"]
	resolveFn := func(rctx context.Context) (pf.Resolved, error) {
		return ResolvePortForward(rctx, sess, targetRef, remoteParam)
	}
	req := pf.Request{
		Context: t.Context, Target: targetRef, Namespace: fp.namespace, Pod: fp.pod,
		LocalPort: fp.local, RemotePort: fp.remote,
		Dial:          func() (streamhttp.Dialer, error) { return podDialer(sess, fp.namespace, fp.pod) },
		AutoReconnect: true,
		Resolve:       resolveFn,
	}
	info, err := a.fwd.Start(req)
	if err != nil && fp.localAuto && req.LocalPort != 0 && !errors.Is(err, pf.ErrClosed) {
		// The same port is busy (or privileged): take any free port.
		req.LocalPort = 0
		info, err = a.fwd.Start(req)
	}
	if err != nil {
		return action.Result{}, userErrorf("port-forward failed: %v", err)
	}
	return action.Result{Message: fmt.Sprintf("Forwarding %s:%d → %s%s:%d (%s)",
		info.Address, info.LocalPort, fp.via, fp.pod, fp.remote, info.ID)}, nil
}

// ResolvePortForward resolves a pod or service target to a ready pod, remote
// port, and dialer builder. Used for initial start and auto-reconnect.
func ResolvePortForward(ctx context.Context, sess *cluster.Session, target resource.Ref, remoteParam string) (pf.Resolved, error) {
	if target.Kind == resource.Services.ID() {
		fp, err := resolveService(ctx, sess, target, remoteParam)
		if err != nil {
			return pf.Resolved{}, err
		}
		return pf.Resolved{
			Namespace:  fp.namespace,
			Pod:        fp.pod,
			RemotePort: fp.remote,
			Dial:       func() (streamhttp.Dialer, error) { return podDialer(sess, fp.namespace, fp.pod) },
		}, nil
	}
	rctx, cancel := withTimeout(ctx)
	defer cancel()
	pod, err := sess.Clientset().CoreV1().Pods(target.Namespace).Get(rctx, target.Name, metav1.GetOptions{})
	if err != nil {
		return pf.Resolved{}, friendly(err, op{verb: "get", resource: "pods", namespace: target.Namespace, name: target.Name})
	}
	remote, err := podPort(pod, "", remoteParam)
	if err != nil {
		return pf.Resolved{}, err
	}
	return pf.Resolved{
		Namespace:  pod.Namespace,
		Pod:        pod.Name,
		RemotePort: remote,
		Dial:       func() (streamhttp.Dialer, error) { return podDialer(sess, pod.Namespace, pod.Name) },
	}, nil
}

// podDialer builds the dialer of a pod's portforward subresource: SPDY over
// WebSocket first, plain SPDY when the upgrade fails (kubectl's behaviour).
func podDialer(sess *cluster.Session, namespace, pod string) (streamhttp.Dialer, error) {
	cfg := sess.RESTConfig()
	if cfg == nil {
		return nil, errors.New("port-forward is not available for this session")
	}
	u, err := podSubresourceURL(cfg, namespace, pod, "portforward", nil)
	if err != nil {
		return nil, err
	}
	transport, upgrader, err := spdy.RoundTripperFor(cfg)
	if err != nil {
		return nil, fmt.Errorf("create SPDY transport: %w", err)
	}
	dialer := spdy.NewDialerForStreaming(upgrader, &http.Client{Transport: transport}, http.MethodPost, u)
	tunneling, err := portforward.NewSPDYOverWebsocketDialerForStreaming(u, cfg)
	if err != nil {
		return dialer, nil //nolint:nilerr // plain SPDY still works
	}
	return portforward.NewFallbackDialerForStreaming(tunneling, dialer, shouldFallback), nil
}
