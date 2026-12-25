package portforward

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"
	"k8s.io/client-go/tools/portforward"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// fakeForwarder listens on a real loopback port and blocks until stopped
// or failed.
type fakeForwarder struct {
	req   Request
	stop  <-chan struct{}
	ready chan struct{}
	fail  chan error // a value makes ForwardPorts return it
	early error      // returned before ready
	never bool       // never becomes ready

	mu sync.Mutex
	ln net.Listener
}

func (f *fakeForwarder) ForwardPorts() error {
	if f.early != nil {
		return f.early
	}
	if f.never {
		<-f.stop
		return nil
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(Address, strconv.Itoa(f.req.LocalPort)))
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.ln = ln
	f.mu.Unlock()
	defer ln.Close()
	close(f.ready)
	select {
	case <-f.stop:
		return nil
	case err := <-f.fail:
		return err
	}
}

func (f *fakeForwarder) GetPorts() ([]portforward.ForwardedPort, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ln == nil {
		return nil, errors.New("not listening")
	}
	p := f.ln.Addr().(*net.TCPAddr).Port
	return []portforward.ForwardedPort{{Local: uint16(p), Remote: uint16(f.req.RemotePort)}}, nil
}

type fakes struct {
	mu   sync.Mutex
	all  []*fakeForwarder
	next func(f *fakeForwarder)
}

func (fs *fakes) factory(req Request, stop <-chan struct{}, ready chan struct{}) (Forwarder, error) {
	f := &fakeForwarder{req: req, stop: stop, ready: ready, fail: make(chan error, 1)}
	fs.mu.Lock()
	if fs.next != nil {
		fs.next(f)
	}
	fs.all = append(fs.all, f)
	fs.mu.Unlock()
	return f, nil
}

func newTestManager(fs *fakes) *Manager {
	return NewManager(Options{NewForwarder: fs.factory, ReadyTimeout: 200 * time.Millisecond})
}

func req() Request {
	return Request{
		Context: "ctx", Target: resource.Ref{Kind: "pods", Namespace: "ns", Name: "api-1"},
		Namespace: "ns", Pod: "api-1", RemotePort: 8080,
	}
}

func TestStartListStop(t *testing.T) {
	fs := &fakes{}
	m := newTestManager(fs)
	defer m.Close()
	info, err := m.Start(req())
	if err != nil {
		t.Fatal(err)
	}
	if !info.Active || info.Address != "127.0.0.1" || info.LocalPort == 0 || info.ID != "pf-1" {
		t.Fatalf("info = %+v", info)
	}
	conn, err := net.Dial("tcp", net.JoinHostPort(Address, strconv.Itoa(info.LocalPort)))
	if err != nil {
		t.Fatalf("dial forwarded port: %v", err)
	}
	_ = conn.Close()
	info2, err := m.Start(req())
	if err != nil {
		t.Fatal(err)
	}
	if got := m.List(); len(got) != 2 || got[0].ID != "pf-1" || got[1].ID != info2.ID {
		t.Fatalf("List = %+v", got)
	}
	if err := m.Stop(info.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(info.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second Stop = %v", err)
	}
	if got := m.List(); len(got) != 1 {
		t.Fatalf("List after stop = %+v", got)
	}
}

func TestLocalPortConflict(t *testing.T) {
	fs := &fakes{}
	m := newTestManager(fs)
	defer m.Close()
	info, err := m.Start(req())
	if err != nil {
		t.Fatal(err)
	}
	r := req()
	r.LocalPort = info.LocalPort
	if _, err := m.Start(r); !errors.Is(err, ErrPortInUse) {
		t.Fatalf("Start on a used port = %v", err)
	}
}

func TestInvalidPorts(t *testing.T) {
	m := newTestManager(&fakes{})
	defer m.Close()
	r := req()
	r.RemotePort = 0
	if _, err := m.Start(r); !errors.Is(err, ErrInvalidPort) {
		t.Fatalf("remote 0 = %v", err)
	}
	r = req()
	r.LocalPort = 70000
	if _, err := m.Start(r); !errors.Is(err, ErrInvalidPort) {
		t.Fatalf("local 70000 = %v", err)
	}
}

func TestFailureAfterStartIsKept(t *testing.T) {
	fs := &fakes{}
	m := newTestManager(fs)
	defer m.Close()
	info, err := m.Start(req())
	if err != nil {
		t.Fatal(err)
	}
	fs.all[0].fail <- errors.New("lost connection to pod")
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := m.List()
		if len(got) == 1 && !got[0].Active {
			if !strings.Contains(got[0].Err, "lost connection") {
				t.Fatalf("Err = %q", got[0].Err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still active: %+v", got)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := m.Stop(info.ID); err != nil {
		t.Fatalf("forget a failed port-forward: %v", err)
	}
}

func TestStartErrors(t *testing.T) {
	fs := &fakes{next: func(f *fakeForwarder) { f.early = errors.New("unable to listen") }}
	m := newTestManager(fs)
	defer m.Close()
	if _, err := m.Start(req()); err == nil || !strings.Contains(err.Error(), "unable to listen") {
		t.Fatalf("early error = %v", err)
	}
	fs.next = func(f *fakeForwarder) { f.never = true }
	if _, err := m.Start(req()); err == nil || !strings.Contains(err.Error(), "not ready") {
		t.Fatalf("timeout = %v", err)
	}
	if got := m.List(); len(got) != 0 {
		t.Fatalf("failed starts must not be listed: %+v", got)
	}
	noDial := NewManager(Options{})
	defer noDial.Close()
	if _, err := noDial.Start(req()); err == nil || !strings.Contains(err.Error(), "no dialer") {
		t.Fatalf("no dialer = %v", err)
	}
}

func TestCloseStopsEverything(t *testing.T) {
	fs := &fakes{}
	m := newTestManager(fs)
	for range 3 {
		if _, err := m.Start(req()); err != nil {
			t.Fatal(err)
		}
	}
	m.Close()
	m.Close() // idempotent
	if got := m.List(); len(got) != 0 {
		t.Fatalf("List after Close = %+v", got)
	}
	if _, err := m.Start(req()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Start after Close = %v", err)
	}
	var zero Manager // the zero value works too
	zero.Close()
}

func TestAutoReconnectAndStopProfile(t *testing.T) {
	var attempts atomic.Int32
	var mu sync.Mutex
	var first *fakeForwarder
	var gotLocal []int
	m := NewManager(Options{
		NewForwarder: func(r Request, stop <-chan struct{}, ready chan struct{}) (Forwarder, error) {
			mu.Lock()
			gotLocal = append(gotLocal, r.LocalPort)
			mu.Unlock()
			n := attempts.Add(1)
			f := &fakeForwarder{req: r, stop: stop, ready: ready, fail: make(chan error, 1)}
			if n == 1 {
				mu.Lock()
				first = f
				mu.Unlock()
			}
			return f, nil
		},
		ReadyTimeout: 2 * time.Second,
		BackoffMin:   10 * time.Millisecond,
		BackoffMax:   30 * time.Millisecond,
	})
	defer m.Close()

	r := req()
	r.LocalPort = 0
	r.AutoReconnect = true
	r.Profile = "dev-stack"
	r.Resolve = func(context.Context) (Resolved, error) {
		return Resolved{Namespace: "payments", Pod: "api-v2", RemotePort: 8080}, nil
	}
	info, err := m.Start(r)
	if err != nil {
		t.Fatal(err)
	}
	if info.LocalPort == 0 || info.Profile != "dev-stack" {
		t.Fatalf("info = %+v", info)
	}
	// Disconnect first tunnel; manager must reconnect on same local port with new pod.
	mu.Lock()
	ff := first
	mu.Unlock()
	ff.fail <- errors.New("pod deleted")
	deadline := time.Now().Add(2 * time.Second)
	for {
		list := m.List()
		if len(list) == 1 && list[0].Active && list[0].Reconnects == 1 && list[0].Pod == "api-v2" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for reconnect: %+v", list)
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	if len(gotLocal) < 2 || gotLocal[1] != info.LocalPort {
		mu.Unlock()
		t.Fatalf("expected reconnect on local port %d, got %v", info.LocalPort, gotLocal)
	}
	mu.Unlock()
	if n := m.StopProfile("dev-stack"); n != 1 {
		t.Fatalf("StopProfile = %d, want 1", n)
	}
	if got := m.List(); len(got) != 0 {
		t.Fatalf("expected empty list after StopProfile, got %+v", got)
	}
}

func TestAutoReconnectStopDuringBackoff(t *testing.T) {
	var mu sync.Mutex
	var first *fakeForwarder
	m := NewManager(Options{
		NewForwarder: func(r Request, stop <-chan struct{}, ready chan struct{}) (Forwarder, error) {
			f := &fakeForwarder{req: r, stop: stop, ready: ready, fail: make(chan error, 1)}
			mu.Lock()
			first = f
			mu.Unlock()
			return f, nil
		},
		ReadyTimeout: time.Second,
		BackoffMin:   5 * time.Second,
		BackoffMax:   10 * time.Second,
	})
	defer m.Close()
	r := req()
	r.AutoReconnect = true
	info, err := m.Start(r)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	ff := first
	mu.Unlock()
	ff.fail <- errors.New("lost")
	deadline := time.Now().Add(time.Second)
	for {
		list := m.List()
		if len(list) == 1 && list[0].Reconnecting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected reconnecting state, got %+v", list)
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Local port must stay reserved while reconnecting.
	r2 := req()
	r2.LocalPort = info.LocalPort
	if _, err := m.Start(r2); !errors.Is(err, ErrPortInUse) {
		t.Fatalf("expected ErrPortInUse during reconnect, got %v", err)
	}
	if err := m.Stop(info.ID); err != nil {
		t.Fatal(err)
	}
}
