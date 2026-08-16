package protocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// pipeEnd is one end of an in-memory full-duplex stream.
type pipeEnd struct {
	io.Reader
	io.Writer
	closers []io.Closer
}

func (p *pipeEnd) Close() error {
	for _, c := range p.closers {
		_ = c.Close()
	}
	return nil
}

func streams() (a, b *pipeEnd) {
	ar, bw := io.Pipe()
	br, aw := io.Pipe()
	a = &pipeEnd{Reader: ar, Writer: aw, closers: []io.Closer{ar, aw}}
	b = &pipeEnd{Reader: br, Writer: bw, closers: []io.Closer{br, bw}}
	return a, b
}

func connPair(t *testing.T, ha, hb Handler, tweak ...func(a, b *ConnOptions)) (a, b *Conn) {
	t.Helper()
	sa, sb := streams()
	oa, ob := ConnOptions{Handler: ha}, ConnOptions{Handler: hb}
	for _, f := range tweak {
		f(&oa, &ob)
	}
	a, b = NewConn(sa, oa), NewConn(sb, ob)
	t.Cleanup(func() {
		_ = a.Close()
		_ = b.Close()
	})
	return a, b
}

type echoParams struct {
	N     int    `json:"n"`
	Sleep int    `json:"sleepMs,omitempty"`
	Pad   string `json:"pad,omitempty"`
}

func echo(ctx context.Context, req *Request) (any, error) {
	var p echoParams
	if err := req.DecodeParams(&p); err != nil {
		return nil, err
	}
	if p.Sleep > 0 {
		select {
		case <-time.After(time.Duration(p.Sleep) * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return p, nil
}

func TestConnCallBothDirections(t *testing.T) {
	a, b := connPair(t, HandlerFunc(echo), HandlerFunc(echo))
	var got echoParams
	if err := a.Call(context.Background(), "echo", echoParams{N: 1}, &got); err != nil || got.N != 1 {
		t.Fatalf("a→b: %v %+v", err, got)
	}
	if err := b.Call(context.Background(), "echo", echoParams{N: 2}, &got); err != nil || got.N != 2 {
		t.Fatalf("b→a: %v %+v", err, got)
	}
	if err := a.Call(context.Background(), "echo", echoParams{N: 3}, nil); err != nil {
		t.Fatalf("nil result: %v", err)
	}
}

func TestConnMultiplexesConcurrentCalls(t *testing.T) {
	a, b := connPair(t, HandlerFunc(echo), HandlerFunc(echo), func(a, b *ConnOptions) {
		a.MaxConcurrentRequests = 256
		b.MaxConcurrentRequests = 256
	})
	var wg sync.WaitGroup
	for i := range 200 {
		c := a
		if i%2 == 1 {
			c = b
		}
		wg.Go(func() {
			var got echoParams
			in := echoParams{N: i, Sleep: rand.IntN(20), Pad: strings.Repeat("p", rand.IntN(2000))}
			if err := c.Call(context.Background(), "echo", in, &got); err != nil {
				t.Errorf("call %d: %v", i, err)
				return
			}
			if got != in {
				t.Errorf("call %d: response of another call: %+v", i, got)
			}
		})
	}
	wg.Wait()
}

func TestConnNotificationsAreOrdered(t *testing.T) {
	var (
		mu  sync.Mutex
		got []int
	)
	done := make(chan struct{})
	h := HandlerFunc(func(ctx context.Context, req *Request) (any, error) {
		if !req.IsNotification() {
			return nil, errors.New("want notifications")
		}
		var p echoParams
		_ = req.DecodeParams(&p)
		time.Sleep(time.Duration(rand.IntN(100)) * time.Microsecond)
		mu.Lock()
		got = append(got, p.N)
		if len(got) == 300 {
			close(done)
		}
		mu.Unlock()
		return nil, nil
	})
	a, _ := connPair(t, nil, h)
	for i := range 300 {
		if err := a.Notify(context.Background(), "n", echoParams{N: i}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("notifications not delivered")
	}
	for i, n := range got {
		if n != i {
			t.Fatalf("notification %d delivered at position %d", n, i)
		}
	}
}

func TestConnCancelPropagatesToPeer(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan error, 1)
	h := HandlerFunc(func(ctx context.Context, req *Request) (any, error) {
		close(started)
		<-ctx.Done()
		cancelled <- ctx.Err()
		return nil, ctx.Err()
	})
	a, _ := connPair(t, nil, h)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- a.Call(ctx, "slow", nil, nil) }()
	<-started
	cancel()
	err := <-errc
	if !errors.Is(err, context.Canceled) || CodeOf(err) != CodeCancelled {
		t.Fatalf("got %v, want a cancellation", err)
	}
	select {
	case err := <-cancelled:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("handler ctx: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("$/cancelRequest did not cancel the handler")
	}
}

func TestConnCallTimeout(t *testing.T) {
	cancelled := make(chan struct{})
	h := HandlerFunc(func(ctx context.Context, req *Request) (any, error) {
		<-ctx.Done()
		close(cancelled)
		return nil, ctx.Err()
	})
	a, _ := connPair(t, nil, h, func(a, _ *ConnOptions) {
		a.CallTimeout = func(m string) time.Duration {
			if m == "slow" {
				return 30 * time.Millisecond
			}
			return 0
		}
	})
	start := time.Now()
	err := a.Call(context.Background(), "slow", nil, nil)
	if CodeOf(err) != CodeTimeout || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want a timeout", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("timeout not applied")
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("peer not cancelled on timeout")
	}
}

func TestConnHandlerTimeout(t *testing.T) {
	h := HandlerFunc(func(ctx context.Context, req *Request) (any, error) {
		<-ctx.Done()
		return nil, fmt.Errorf("wrapped: %w", ctx.Err())
	})
	a, _ := connPair(t, nil, h, func(_, b *ConnOptions) {
		b.HandlerTimeout = func(string) time.Duration { return 20 * time.Millisecond }
	})
	err := a.Call(context.Background(), "slow", nil, nil)
	if CodeOf(err) != CodeTimeout {
		t.Fatalf("got %v, want Timeout from the peer", err)
	}
}

func TestConnErrorsAndPanics(t *testing.T) {
	h := HandlerFunc(func(ctx context.Context, req *Request) (any, error) {
		switch req.Method {
		case "panic":
			panic("boom")
		case "denied":
			return nil, NewError(CodePermissionDenied, "no").WithData(ErrorData{Permission: "k8s:read:pods"})
		case "plain":
			return nil, errors.New("plain failure")
		case "unencodable":
			return func() {}, nil
		case "params":
			var p K8sGetParams
			return nil, req.DecodeParams(&p)
		}
		return nil, Errorf(CodeMethodNotFound, "no %s", req.Method)
	})
	a, _ := connPair(t, nil, h)
	ctx := context.Background()

	err := a.Call(ctx, "panic", nil, nil)
	if CodeOf(err) != CodeInternalError {
		t.Fatalf("panic: %v", err)
	}
	err = a.Call(ctx, "denied", nil, nil)
	var perr *Error
	if !errors.As(err, &perr) || perr.Code != CodePermissionDenied || perr.Data == nil || perr.Data.Permission != "k8s:read:pods" {
		t.Fatalf("denied: %#v", err)
	}
	if err := a.Call(ctx, "plain", nil, nil); CodeOf(err) != CodeInternalError || !strings.Contains(err.Error(), "plain failure") {
		t.Fatalf("plain: %v", err)
	}
	if err := a.Call(ctx, "unencodable", nil, nil); CodeOf(err) != CodeInternalError {
		t.Fatalf("unencodable: %v", err)
	}
	if err := a.Call(ctx, "params", json.RawMessage(`[1]`), nil); CodeOf(err) != CodeInvalidParams {
		t.Fatalf("params: %v", err)
	}
	if err := a.Call(ctx, "params", map[string]any{"kind": 3}, nil); CodeOf(err) != CodeInvalidParams {
		t.Fatalf("params type: %v", err)
	}
	// The connection survived all of this.
	if err := a.Call(ctx, "nope", nil, nil); CodeOf(err) != CodeMethodNotFound {
		t.Fatalf("nope: %v", err)
	}
	var res struct{ N string }
	if err := a.Call(ctx, "denied", nil, &res); CodeOf(err) != CodePermissionDenied {
		t.Fatal(err)
	}
}

func TestConnNilHandler(t *testing.T) {
	a, _ := connPair(t, nil, nil)
	if err := a.Call(context.Background(), "x", nil, nil); CodeOf(err) != CodeMethodNotFound {
		t.Fatalf("got %v", err)
	}
	if err := a.Notify(context.Background(), "x", nil); err != nil {
		t.Fatalf("notify: %v", err)
	}
}

func TestConnInvalidResult(t *testing.T) {
	h := HandlerFunc(func(context.Context, *Request) (any, error) { return "text", nil })
	a, _ := connPair(t, nil, h)
	var n int
	if err := a.Call(context.Background(), "x", nil, &n); CodeOf(err) != CodeInternalError {
		t.Fatalf("got %v", err)
	}
}

func TestConnMessageSizeLimits(t *testing.T) {
	big := HandlerFunc(func(ctx context.Context, req *Request) (any, error) {
		return strings.Repeat("x", 2048), nil
	})
	a, _ := connPair(t, HandlerFunc(echo), big, func(a, b *ConnOptions) {
		a.MaxMessageSize = 1024
		b.MaxMessageSize = 1024
	})
	err := a.Call(context.Background(), "echo", echoParams{Pad: strings.Repeat("x", 2048)}, nil)
	if CodeOf(err) != CodeMessageTooLarge {
		t.Fatalf("oversize request: %v", err)
	}
	if err := a.Notify(context.Background(), "n", echoParams{Pad: strings.Repeat("x", 2048)}); CodeOf(err) != CodeMessageTooLarge {
		t.Fatalf("oversize notification: %v", err)
	}
	err = a.Call(context.Background(), "big", nil, nil)
	var perr *Error
	if !errors.As(err, &perr) || perr.Code != CodeMessageTooLarge || perr.Data.Limit != 1024 {
		t.Fatalf("oversize result: %v", err)
	}
	// Still usable.
	if err := a.Call(context.Background(), "big", nil, nil); CodeOf(err) != CodeMessageTooLarge {
		t.Fatal(err)
	}
}

func TestConnConcurrencyLimit(t *testing.T) {
	release := make(chan struct{})
	var running atomic.Int32
	h := HandlerFunc(func(ctx context.Context, req *Request) (any, error) {
		running.Add(1)
		<-release
		return nil, nil
	})
	a, _ := connPair(t, nil, h, func(_, b *ConnOptions) { b.MaxConcurrentRequests = 2 })
	errs := make(chan error, 2)
	for range 2 {
		go func() { errs <- a.Call(context.Background(), "block", nil, nil) }()
	}
	deadline := time.Now().Add(2 * time.Second)
	for running.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	err := a.Call(context.Background(), "block", nil, nil)
	if CodeOf(err) != CodeRateLimited {
		t.Fatalf("third call: %v", err)
	}
	close(release)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
}

func TestConnCloseSemantics(t *testing.T) {
	handlerCtx := make(chan context.Context, 1)
	h := HandlerFunc(func(ctx context.Context, req *Request) (any, error) {
		handlerCtx <- ctx
		<-ctx.Done()
		return nil, ctx.Err()
	})
	a, b := connPair(t, h, nil)

	// b calls a; a's handler blocks; closing a cancels it and b's pending call fails.
	errc := make(chan error, 1)
	go func() { errc <- b.Call(context.Background(), "block", nil, nil) }()
	hctx := <-handlerCtx
	if st := a.Stats(); st.IncomingInFlight != 1 {
		t.Fatalf("stats: %+v", st)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if hctx.Err() == nil {
		t.Fatal("handler context not cancelled by Close")
	}
	select {
	case <-a.Done():
	default:
		t.Fatal("Done not closed")
	}
	if !errors.Is(a.Err(), ErrClosed) {
		t.Fatalf("Err: %v", a.Err())
	}
	select {
	case err := <-errc:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("pending call: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending call not failed when the peer closed")
	}
	<-b.Done()
	if !errors.Is(b.Err(), ErrClosed) || !strings.Contains(b.Err().Error(), "peer closed") {
		t.Fatalf("peer Err: %v", b.Err())
	}
	// Idempotent, and everything fails afterwards.
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if err := a.Call(context.Background(), "x", nil, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("call after close: %v", err)
	}
	if err := a.Notify(context.Background(), "x", nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("notify after close: %v", err)
	}
}

func TestConnStatsTracksActivity(t *testing.T) {
	a, _ := connPair(t, nil, HandlerFunc(echo))
	before := a.Stats().LastActivity
	time.Sleep(5 * time.Millisecond)
	if err := a.Call(context.Background(), "echo", nil, nil); err != nil {
		t.Fatal(err)
	}
	st := a.Stats()
	if !st.LastActivity.After(before) || st.OutgoingInFlight != 0 {
		t.Fatalf("stats: %+v", st)
	}
}

// rawPeer drives one end of a connection by hand.
type rawPeer struct {
	r *Reader
	w *Writer
	s *pipeEnd
}

func newRawPeer(t *testing.T, h Handler, opts ...func(*ConnOptions)) (*Conn, *rawPeer) {
	t.Helper()
	sa, sb := streams()
	o := ConnOptions{Handler: h}
	for _, f := range opts {
		f(&o)
	}
	c := NewConn(sa, o)
	t.Cleanup(func() {
		_ = c.Close()
		_ = sb.Close()
	})
	return c, &rawPeer{r: NewReader(sb, 0), w: NewWriter(sb, 0), s: sb}
}

func (p *rawPeer) send(t *testing.T, body string) {
	t.Helper()
	if err := p.w.WriteFrame([]byte(body)); err != nil {
		t.Fatal(err)
	}
}

func (p *rawPeer) recv(t *testing.T) *Message {
	t.Helper()
	m, _, err := p.r.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestConnAnswersInvalidMessagesAndSurvives(t *testing.T) {
	c, p := newRawPeer(t, HandlerFunc(echo))
	for body, code := range map[string]Code{
		`{not json`: CodeParseError,
		`[{"jsonrpc":"2.0","id":1,"method":"echo"}]`:            CodeInvalidRequest,
		`{"jsonrpc":"2.0","id":4,"method":"echo","bogus":true}`: CodeInvalidRequest,
	} {
		p.send(t, body)
		m := p.recv(t)
		if m.Error == nil || m.Error.Code != code {
			t.Fatalf("%s: got %+v", body, m)
		}
	}
	p.send(t, `{"jsonrpc":"2.0","id":5,"method":"echo","params":{"n":5}}`)
	if m := p.recv(t); m.Error != nil || m.ID != NumberID(5) || string(m.Result) != `{"n":5}` {
		t.Fatalf("got %+v", m)
	}
	// A response nobody waits for and an error with a null id are ignored.
	p.send(t, `{"jsonrpc":"2.0","id":999,"result":1}`)
	p.send(t, `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"x"}}`)
	p.send(t, `{"jsonrpc":"2.0","method":"$/cancelRequest","params":{"id":12345}}`)
	p.send(t, `{"jsonrpc":"2.0","method":"$/cancelRequest","params":{}}`)
	p.send(t, `{"jsonrpc":"2.0","id":"s","method":"echo","params":{"n":6}}`)
	if m := p.recv(t); m.ID != StringID("s") {
		t.Fatalf("got %+v", m)
	}
	select {
	case <-c.Done():
		t.Fatal("connection closed")
	default:
	}
}

func TestConnRejectsDuplicateInFlightID(t *testing.T) {
	release := make(chan struct{})
	h := HandlerFunc(func(ctx context.Context, req *Request) (any, error) {
		<-release
		return "ok", nil
	})
	_, p := newRawPeer(t, h)
	p.send(t, `{"jsonrpc":"2.0","id":1,"method":"block"}`)
	p.send(t, `{"jsonrpc":"2.0","id":1,"method":"block"}`)
	m := p.recv(t)
	if m.Error == nil || m.Error.Code != CodeInvalidRequest {
		t.Fatalf("duplicate: %+v", m)
	}
	close(release)
	if m := p.recv(t); m.Error != nil || string(m.Result) != `"ok"` {
		t.Fatalf("first: %+v", m)
	}
}

func TestConnClosesOnFrameError(t *testing.T) {
	c, p := newRawPeer(t, nil)
	if _, err := p.s.Write([]byte("Content-Length: 2\r\nX-Evil: 1\r\n\r\n{}")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("connection not closed on an invalid frame")
	}
	if !errors.Is(c.Err(), ErrInvalidFrame) || !errors.Is(c.Err(), ErrClosed) {
		t.Fatalf("Err: %v", c.Err())
	}
}

func TestConnClosesOnOversizeFrame(t *testing.T) {
	c, p := newRawPeer(t, nil, func(o *ConnOptions) { o.MaxMessageSize = 16 })
	if _, err := p.s.Write([]byte("Content-Length: 17\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	<-c.Done()
	if !errors.Is(c.Err(), ErrMessageTooLarge) {
		t.Fatalf("Err: %v", c.Err())
	}
}

func TestConnClosesOnNotificationFlood(t *testing.T) {
	block := make(chan struct{})
	h := HandlerFunc(func(ctx context.Context, req *Request) (any, error) {
		select {
		case <-block:
		case <-ctx.Done():
		}
		return nil, nil
	})
	c, p := newRawPeer(t, h, func(o *ConnOptions) { o.MaxPendingNotifications = 4 })
	go func() {
		for range 50 {
			if p.w.WriteFrame([]byte(`{"jsonrpc":"2.0","method":"flood"}`)) != nil {
				return
			}
		}
	}()
	select {
	case <-c.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("flood not detected")
	}
	close(block)
	if !strings.Contains(c.Err().Error(), "pending notifications") {
		t.Fatalf("Err: %v", c.Err())
	}
}

func TestConnSendsCancelRequestOnTheWire(t *testing.T) {
	c, p := newRawPeer(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- c.Call(ctx, "slow", nil, nil) }()
	req := p.recv(t)
	if req.Kind() != KindRequest || req.Method != "slow" {
		t.Fatalf("got %+v", req)
	}
	cancel()
	n := p.recv(t)
	var cp CancelParams
	if n.Method != MethodCancelRequest || DecodeParams(n.Params, &cp) != nil || cp.ID != req.ID {
		t.Fatalf("got %+v", n)
	}
	<-errc
	// A late response is dropped silently.
	p.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32800,"message":"cancelled"}}`, req.ID))
}

func TestConnPeerDisappears(t *testing.T) {
	c, p := newRawPeer(t, nil)
	errc := make(chan error, 1)
	go func() { errc <- c.Call(context.Background(), "x", nil, nil) }()
	p.recv(t)
	_ = p.s.Close()
	if err := <-errc; !errors.Is(err, ErrClosed) {
		t.Fatalf("got %v", err)
	}
}

func TestDecodeParams(t *testing.T) {
	var p K8sGetParams
	if err := DecodeParams(nil, &p); err != nil {
		t.Fatal(err)
	}
	if err := DecodeParams(json.RawMessage(`null`), &p); err != nil {
		t.Fatal(err)
	}
	if err := DecodeParams(json.RawMessage(`{"kind":"pods","unknown":1}`), &p); err != nil || p.Kind != "pods" {
		t.Fatalf("unknown members must be ignored: %v", err)
	}
	if err := DecodeParams(json.RawMessage(`[]`), &p); CodeOf(err) != CodeInvalidParams {
		t.Fatal(err)
	}
}
