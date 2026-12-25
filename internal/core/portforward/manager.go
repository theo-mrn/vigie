// Package portforward runs and tracks the port-forwards started by actions
// (ARCHITECTURE.md §5.5): they run in the background, bound to 127.0.0.1
// only, survive view changes, can be listed and stopped, and are all
// stopped when the engine closes.
package portforward

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"sync"
	"time"

	"k8s.io/client-go/tools/portforward"
	streamhttp "k8s.io/streaming/pkg/httpstream"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Address is the only local address port-forwards listen on: never expose
// a cluster port to the network.
const Address = "127.0.0.1"

// DefaultReadyTimeout bounds how long Start waits for the local listener
// and the first connection to the API server.
const DefaultReadyTimeout = 20 * time.Second

// Default backoff bounds for auto-reconnecting port-forwards.
const (
	DefaultBackoffMin = time.Second
	DefaultBackoffMax = 30 * time.Second
)

// Errors returned by the manager. Use errors.Is.
var (
	ErrNotFound    = errors.New("port-forward not found")
	ErrClosed      = errors.New("port-forward manager is closed")
	ErrPortInUse   = errors.New("local port already forwarded")
	ErrInvalidPort = errors.New("invalid port")
)

// Resolved holds the target pod and dialer resolved for one connect attempt.
type Resolved struct {
	Namespace  string
	Pod        string
	RemotePort int
	Dial       func() (streamhttp.Dialer, error)
}

// Request describes one port-forward to start.
type Request struct {
	Context string
	// Profile groups port-forwards started together from a config profile.
	Profile string
	// Target is what the user selected (pod, container or service).
	Target resource.Ref
	// Namespace and Pod name the pod actually forwarded to (a service is
	// resolved to one of its ready pods by the caller).
	Namespace string
	Pod       string
	// LocalPort is the port to listen on (0 = any free port).
	LocalPort int
	// RemotePort is the pod port.
	RemotePort int
	// Dial builds the dialer to the pod's portforward subresource.
	Dial func() (streamhttp.Dialer, error)
	// AutoReconnect re-establishes the tunnel with exponential backoff after
	// an unexpected disconnect.
	AutoReconnect bool
	// Resolve, when set, re-resolves the target pod and dialer before each
	// reconnect attempt (handling pod churn behind a Service).
	Resolve func(ctx context.Context) (Resolved, error)
}

// Info describes a running (or failed/reconnecting) port-forward.
type Info struct {
	ID           string
	Context      string
	Profile      string
	Target       resource.Ref
	Namespace    string
	Pod          string
	Address      string
	LocalPort    int
	RemotePort   int
	Started      time.Time
	Active       bool
	Reconnecting bool
	Reconnects   int
	Err          string // why it stopped or is reconnecting
}

// Forwarder is a running tunnel: client-go's *portforward.PortForwarder
// satisfies it. ForwardPorts blocks until the stop channel closes or the
// connection is lost; GetPorts returns the bound ports once ready.
type Forwarder interface {
	ForwardPorts() error
	GetPorts() ([]portforward.ForwardedPort, error)
}

// NewForwarderFunc builds a Forwarder for a request. stop is closed to stop
// it; ready must be closed by the forwarder once it listens.
type NewForwarderFunc func(req Request, stop <-chan struct{}, ready chan struct{}) (Forwarder, error)

// Options configures a Manager. Every field is optional.
type Options struct {
	// NewForwarder builds forwarders (nil = client-go port-forwarder bound
	// to Address). Tests inject fakes.
	NewForwarder NewForwarderFunc
	// ReadyTimeout bounds Start (0 = DefaultReadyTimeout).
	ReadyTimeout time.Duration
	// BackoffMin and BackoffMax bound exponential reconnect delay.
	BackoffMin time.Duration
	BackoffMax time.Duration
	// Now is the clock (nil = time.Now).
	Now func() time.Time
}

// Manager tracks port-forwards. The zero value is ready to use; it is safe
// for concurrent use.
type Manager struct {
	opts Options

	mu     sync.Mutex
	seq    int
	fwds   map[string]*forward
	closed bool
	wg     sync.WaitGroup
}

// forward is one tracked port-forward.
type forward struct {
	info    Info
	req     Request
	cancel  chan struct{} // closed only by Stop/Close
	stop    chan struct{} // current attempt stop channel
	stopped bool          // closed by Stop/Close (not a failure)
}

// NewManager returns a manager with options.
func NewManager(opts Options) *Manager { return &Manager{opts: opts} }

func (m *Manager) now() time.Time {
	if m.opts.Now != nil {
		return m.opts.Now()
	}
	return time.Now()
}

// Start starts a port-forward and waits until it listens (bounded by
// ReadyTimeout). The port-forward then runs in the background, independent
// of any caller context, until Stop, Close or a lost connection.
func (m *Manager) Start(req Request) (Info, error) {
	if req.RemotePort < 1 || req.RemotePort > 65535 {
		return Info{}, fmt.Errorf("%w: remote port %d", ErrInvalidPort, req.RemotePort)
	}
	if req.LocalPort < 0 || req.LocalPort > 65535 {
		return Info{}, fmt.Errorf("%w: local port %d", ErrInvalidPort, req.LocalPort)
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return Info{}, ErrClosed
	}
	if req.LocalPort != 0 {
		for _, f := range m.fwds {
			if (f.info.Active || f.info.Reconnecting) && f.info.LocalPort == req.LocalPort {
				m.mu.Unlock()
				return Info{}, fmt.Errorf("%w: %s:%d is used by port-forward %s", ErrPortInUse, Address, req.LocalPort, f.info.ID)
			}
		}
	}
	m.mu.Unlock()

	newFwd := m.opts.NewForwarder
	if newFwd == nil {
		newFwd = clientGoForwarder
	}
	stop := make(chan struct{})
	ready := make(chan struct{})
	fw, err := newFwd(req, stop, ready)
	if err != nil {
		return Info{}, fmt.Errorf("port-forward to %s/%s: %w", req.Namespace, req.Pod, err)
	}
	errc := make(chan error, 1)
	go func() { errc <- fw.ForwardPorts() }()

	timeout := m.opts.ReadyTimeout
	if timeout <= 0 {
		timeout = DefaultReadyTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ready:
	case err := <-errc:
		close(stop)
		if err == nil {
			err = errors.New("stopped before it was ready")
		}
		return Info{}, fmt.Errorf("port-forward to %s/%s: %w", req.Namespace, req.Pod, err)
	case <-timer.C:
		close(stop) // the goroutine ends on its own (errc is buffered)
		return Info{}, fmt.Errorf("port-forward to %s/%s: not ready after %s", req.Namespace, req.Pod, timeout)
	}

	local := req.LocalPort
	if ports, err := fw.GetPorts(); err == nil && len(ports) > 0 {
		local = int(ports[0].Local)
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		close(stop)
		return Info{}, ErrClosed
	}
	if m.fwds == nil {
		m.fwds = map[string]*forward{}
	}
	m.seq++
	f := &forward{
		req:    req,
		cancel: make(chan struct{}),
		stop:   stop,
		info: Info{
			ID: "pf-" + strconv.Itoa(m.seq), Context: req.Context, Profile: req.Profile, Target: req.Target,
			Namespace: req.Namespace, Pod: req.Pod, Address: Address,
			LocalPort: local, RemotePort: req.RemotePort, Started: m.now(), Active: true,
		},
	}
	f.req.LocalPort = local
	m.fwds[f.info.ID] = f
	info := f.info
	m.wg.Add(1)
	m.mu.Unlock()

	go m.watch(f, errc)
	return info, nil
}

func (m *Manager) backoffBounds() (time.Duration, time.Duration) {
	bmin := m.opts.BackoffMin
	if bmin <= 0 {
		bmin = DefaultBackoffMin
	}
	bmax := m.opts.BackoffMax
	if bmax <= 0 {
		bmax = DefaultBackoffMax
	}
	if bmax < bmin {
		bmax = bmin
	}
	return bmin, bmax
}

// watch records the end of a port-forward and, when AutoReconnect is enabled,
// reconnects with exponential backoff while reserving the same LocalPort.
func (m *Manager) watch(f *forward, errc <-chan error) {
	defer m.wg.Done()
	newFwd := m.opts.NewForwarder
	if newFwd == nil {
		newFwd = clientGoForwarder
	}
	timeout := m.opts.ReadyTimeout
	if timeout <= 0 {
		timeout = DefaultReadyTimeout
	}
	bmin, bmax := m.backoffBounds()

	for {
		err := <-errc
		m.mu.Lock()
		f.info.Active = false
		if f.stopped {
			m.mu.Unlock()
			return
		}
		if err == nil {
			err = errors.New("connection closed")
		}
		if !f.req.AutoReconnect {
			f.stopped = true
			close(f.stop)
			close(f.cancel)
			f.info.Err = err.Error()
			m.mu.Unlock()
			return
		}
		if f.stop != nil {
			close(f.stop)
			f.stop = nil
		}
		f.info.Reconnecting = true
		f.info.Err = err.Error()
		boundLocal := f.info.LocalPort
		curReq := f.req
		m.mu.Unlock()

		delay := bmin
		for {
			timer := time.NewTimer(delay)
			select {
			case <-f.cancel:
				timer.Stop()
				return
			case <-timer.C:
			}
			if delay < bmax {
				delay *= 2
				if delay > bmax {
					delay = bmax
				}
			}

			attemptReq := curReq
			attemptReq.LocalPort = boundLocal
			if attemptReq.Resolve != nil {
				rctx, rcancel := context.WithTimeout(context.Background(), timeout)
				resolved, rerr := attemptReq.Resolve(rctx)
				rcancel()
				if rerr != nil {
					m.mu.Lock()
					stopped := f.stopped
					if !stopped {
						f.info.Err = rerr.Error()
					}
					m.mu.Unlock()
					if stopped {
						return
					}
					continue
				}
				if resolved.Namespace != "" {
					attemptReq.Namespace = resolved.Namespace
				}
				if resolved.Pod != "" {
					attemptReq.Pod = resolved.Pod
				}
				if resolved.RemotePort > 0 {
					attemptReq.RemotePort = resolved.RemotePort
				}
				if resolved.Dial != nil {
					attemptReq.Dial = resolved.Dial
				}
			}

			stop := make(chan struct{})
			ready := make(chan struct{})
			m.mu.Lock()
			if f.stopped {
				m.mu.Unlock()
				close(stop)
				return
			}
			f.stop = stop
			m.mu.Unlock()

			fw, ferr := newFwd(attemptReq, stop, ready)
			if ferr != nil {
				m.mu.Lock()
				if f.stop == stop {
					close(f.stop)
					f.stop = nil
				}
				if !f.stopped {
					f.info.Err = ferr.Error()
				}
				m.mu.Unlock()
				continue
			}
			nextErrc := make(chan error, 1)
			go func() { nextErrc <- fw.ForwardPorts() }()

			rtimer := time.NewTimer(timeout)
			ok := false
			select {
			case <-f.cancel:
				rtimer.Stop()
				return
			case <-ready:
				rtimer.Stop()
				ok = true
			case rerr := <-nextErrc:
				rtimer.Stop()
				if rerr == nil {
					rerr = errors.New("stopped before it was ready")
				}
				m.mu.Lock()
				if f.stop == stop {
					close(f.stop)
					f.stop = nil
				}
				if !f.stopped {
					f.info.Err = rerr.Error()
				}
				m.mu.Unlock()
			case <-rtimer.C:
				m.mu.Lock()
				if f.stop == stop {
					close(f.stop)
					f.stop = nil
				}
				if !f.stopped {
					f.info.Err = fmt.Sprintf("not ready after %s", timeout)
				}
				m.mu.Unlock()
			}
			if ok {
				m.mu.Lock()
				if f.stopped {
					m.mu.Unlock()
					return
				}
				f.req = attemptReq
				f.info.Active = true
				f.info.Reconnecting = false
				f.info.Reconnects++
				f.info.Err = ""
				f.info.Namespace = attemptReq.Namespace
				f.info.Pod = attemptReq.Pod
				f.info.RemotePort = attemptReq.RemotePort
				m.mu.Unlock()
				errc = nextErrc
				break
			}
		}
	}
}

// List returns every tracked port-forward (active and failed), ordered by ID.
func (m *Manager) List() []Info {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Info, 0, len(m.fwds))
	for _, f := range m.fwds {
		out = append(out, f.info)
	}
	slices.SortFunc(out, func(a, b Info) int {
		ai, _ := strconv.Atoi(a.ID[3:])
		bi, _ := strconv.Atoi(b.ID[3:])
		return ai - bi
	})
	return out
}

func (m *Manager) stopLocked(id string, f *forward) {
	if !f.stopped {
		f.stopped = true
		if f.stop != nil {
			close(f.stop)
			f.stop = nil
		}
		close(f.cancel)
	}
	delete(m.fwds, id)
}

// Stop stops a port-forward (or forgets a failed one).
func (m *Manager) Stop(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.fwds[id]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	m.stopLocked(id, f)
	return nil
}

// StopProfile stops every port-forward belonging to profile and returns the
// number stopped.
func (m *Manager) StopProfile(profile string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for id, f := range m.fwds {
		if f.info.Profile == profile {
			m.stopLocked(id, f)
			n++
		}
	}
	return n
}

// Close stops every port-forward and waits for them to end. Start fails
// afterwards. It is idempotent.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	for id, f := range m.fwds {
		m.stopLocked(id, f)
	}
	m.mu.Unlock()
	m.wg.Wait()
}

// clientGoForwarder is the default NewForwarderFunc: client-go's
// port-forwarder listening on Address only.
func clientGoForwarder(req Request, stop <-chan struct{}, ready chan struct{}) (Forwarder, error) {
	if req.Dial == nil {
		return nil, errors.New("no dialer")
	}
	dialer, err := req.Dial()
	if err != nil {
		return nil, err
	}
	ports := []string{strconv.Itoa(req.LocalPort) + ":" + strconv.Itoa(req.RemotePort)}
	fw, err := portforward.NewOnAddressesForStreaming(dialer, []string{Address}, ports, stop, ready, io.Discard, io.Discard)
	if err != nil {
		return nil, fmt.Errorf("create port-forwarder: %w", err)
	}
	return fw, nil
}
