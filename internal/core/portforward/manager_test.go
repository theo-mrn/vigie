package portforward

import (
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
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
