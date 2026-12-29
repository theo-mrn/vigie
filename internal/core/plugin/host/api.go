package host

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// api serves the host API of one plugin process. Every request goes
// through, in order: the handshake gate, the method table, the rate limit,
// the permission check (PermissionSet.Check, first thing that looks at the
// request's target), then the method.
type api struct {
	in    *Instance
	r     *proc
	ready atomic.Bool

	rate   *bucket
	notify *bucket

	wmu       sync.Mutex
	watches   map[string]*watch
	nextWatch int
}

func newAPI(in *Instance, r *proc) *api {
	l := in.limits
	return &api{
		in: in, r: r,
		rate:    newBucket(l.HostAPI.PerSecond, l.HostAPI.Burst, nil),
		notify:  newBucket(l.Notify.PerSecond, l.Notify.Burst, nil),
		watches: map[string]*watch{},
	}
}

// Handle implements protocol.Handler.
func (a *api) Handle(ctx context.Context, req *protocol.Request) (any, error) {
	if req.IsNotification() {
		// Plugins send no notification but $/cancelRequest (handled by the
		// Conn); unknown ones are ignored.
		return nil, nil
	}
	if !a.ready.Load() {
		return nil, protocol.NewError(protocol.CodeNotInitialized, "host API used before initialized")
	}
	info, ok := protocol.Lookup(req.Method)
	if !ok || info.Direction != protocol.PluginToHost {
		return nil, protocol.Errorf(protocol.CodeMethodNotFound, "method %q not found", protocol.SanitizeLine(req.Method, 64))
	}
	if ok, wait := a.rate.take(1); !ok {
		return nil, protocol.Errorf(protocol.CodeRateLimited, "host API rate limit (%g/s) exceeded", a.in.limits.HostAPI.PerSecond).
			WithData(protocol.ErrorData{RetryAfterMs: wait.Milliseconds(), Reason: "rate"})
	}
	res, err := resourceOf(req)
	if err != nil {
		return nil, err
	}
	if err := a.in.perms.Check(req.Method, res); err != nil {
		return nil, err
	}
	return a.dispatch(ctx, req, res)
}

func (a *api) dispatch(ctx context.Context, req *protocol.Request, res string) (any, error) {
	switch req.Method {
	case protocol.MethodK8sList:
		return a.list(ctx, req)
	case protocol.MethodK8sGet:
		return a.get(ctx, req)
	case protocol.MethodK8sWatch:
		return a.watch(req)
	case protocol.MethodK8sUnwatch:
		return a.unwatch(req)
	case protocol.MethodK8sPatch, protocol.MethodK8sApply, protocol.MethodK8sDelete:
		return a.write(ctx, req)
	case protocol.MethodK8sExec:
		return a.execCall(ctx, req)
	case protocol.MethodK8sLogs:
		return a.podLogs(ctx, req)
	case protocol.MethodK8sProxy:
		return a.podProxy(ctx, req)
	case protocol.MethodUINotify:
		return a.uiNotify(req)
	case protocol.MethodUIConfirm:
		return a.uiConfirm(ctx, req)
	case protocol.MethodUIOpenURL:
		return a.uiOpenURL(res)
	case protocol.MethodNetFetch:
		return a.netFetch(ctx, req)
	case protocol.MethodSigstoreVerify:
		return a.sigstoreVerify(ctx, req)
	case protocol.MethodClipboardWrite:
		return a.clipboard(req)
	case protocol.MethodStorageGet, protocol.MethodStorageSet, protocol.MethodStorageDelete:
		return a.in.storage.call(req)
	}
	return nil, protocol.Errorf(protocol.CodeMethodNotFound, "method %q not implemented", req.Method)
}

// resourceOf extracts what the permission check applies to: the kind of
// k8s methods, the URL of ui/openURL and net/fetch.
func resourceOf(req *protocol.Request) (string, error) {
	switch req.Method {
	case protocol.MethodK8sList, protocol.MethodK8sGet, protocol.MethodK8sWatch,
		protocol.MethodK8sPatch, protocol.MethodK8sApply, protocol.MethodK8sDelete:
		var p struct {
			Kind string `json:"kind"`
		}
		if err := req.DecodeParams(&p); err != nil {
			return "", err
		}
		if !protocol.ValidKindID(p.Kind) {
			return "", protocol.Errorf(protocol.CodeInvalidTarget, "invalid kind ID %q", protocol.SanitizeLine(p.Kind, 128))
		}
		return p.Kind, nil
	case protocol.MethodK8sProxy:
		var p protocol.K8sProxyParams
		if err := req.DecodeParams(&p); err != nil {
			return "", err
		}
		return fmt.Sprintf("%s:%d", p.Kind, p.Port), nil
	case protocol.MethodUIOpenURL, protocol.MethodNetFetch:
		var p struct {
			URL string `json:"url"`
		}
		if err := req.DecodeParams(&p); err != nil {
			return "", err
		}
		return p.URL, nil
	default:
		return "", nil
	}
}
