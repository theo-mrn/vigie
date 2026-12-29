package protocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

// ErrClosed reports that the connection is closed, locally (Close) or by
// the peer (end of stream, protocol violation). Errors returned by a closed
// connection wrap it; [Conn.Err] tells the cause.
var ErrClosed = errors.New("protocol: connection closed")

// Default connection limits.
const (
	// DefaultMaxConcurrentRequests bounds the incoming requests a Conn runs
	// at once; beyond, requests are answered with [CodeRateLimited].
	DefaultMaxConcurrentRequests = 32
	// DefaultMaxPendingNotifications bounds the incoming notifications
	// waiting to be handled; a peer that floods beyond is disconnected.
	DefaultMaxPendingNotifications = 1024
)

// Request is an incoming request or notification, as given to a [Handler].
type Request struct {
	// ID is the request ID; it is invalid for notifications.
	ID ID
	// Method is the method name.
	Method string
	// Params is the raw params object (nil when absent).
	Params json.RawMessage
}

// IsNotification reports whether the request expects no response.
func (r *Request) IsNotification() bool { return !r.ID.IsValid() }

// DecodeParams decodes the params into v. It returns an [*Error] with
// [CodeInvalidParams] on failure. Unknown members are ignored (forward
// compatibility); absent params decode as an empty object.
func (r *Request) DecodeParams(v any) error { return DecodeParams(r.Params, v) }

// DecodeParams decodes raw params into v, as [Request.DecodeParams] does.
func DecodeParams(raw json.RawMessage, v any) error {
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage("{}")
	}
	if raw[0] != '{' {
		return NewError(CodeInvalidParams, "params must be an object")
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return NewError(CodeInvalidParams, err.Error())
	}
	return nil
}

// Handler serves incoming requests and notifications.
//
// Requests run concurrently, each in its own goroutine, with a context that
// is cancelled when the peer sends "$/cancelRequest", when the per-method
// timeout ([ConnOptions.HandlerTimeout]) expires, or when the connection
// closes. The returned value is encoded as the result; a returned error is
// converted with [ToError]. A panic is recovered and answered with
// [CodeInternalError].
//
// Notifications are handled one at a time, in arrival order, so ordered
// streams such as "k8s/changed" stay ordered; their result is ignored and
// their errors are logged. A notification handler should return quickly.
//
// "$/cancelRequest" is handled by the Conn itself and never reaches the
// Handler.
type Handler interface {
	Handle(ctx context.Context, req *Request) (any, error)
}

// HandlerFunc adapts a function to the [Handler] interface.
type HandlerFunc func(ctx context.Context, req *Request) (any, error)

// Handle implements [Handler].
func (f HandlerFunc) Handle(ctx context.Context, req *Request) (any, error) { return f(ctx, req) }

// ConnOptions configures a [Conn]. The zero value is usable: no handler
// (every request gets [CodeMethodNotFound]), default limits, no timeouts,
// no logs.
type ConnOptions struct {
	// Handler serves incoming requests and notifications.
	Handler Handler
	// MaxMessageSize bounds incoming and outgoing bodies
	// (default [DefaultMaxMessageSize]).
	MaxMessageSize int
	// CallTimeout returns the default deadline of an outgoing call; 0 means
	// none. An earlier deadline on the caller's context wins. Hosts
	// typically pass [DefaultTimeout].
	CallTimeout func(method string) time.Duration
	// HandlerTimeout returns the deadline of an incoming request's context;
	// 0 means none.
	HandlerTimeout func(method string) time.Duration
	// MaxConcurrentRequests bounds the incoming requests running at once
	// (default [DefaultMaxConcurrentRequests]).
	MaxConcurrentRequests int
	// MaxPendingNotifications bounds the queue of incoming notifications
	// (default [DefaultMaxPendingNotifications]).
	MaxPendingNotifications int
	// Logger receives protocol diagnostics (late responses, recovered
	// panics, notification errors). nil discards them.
	Logger *slog.Logger
}

// ConnStats is a snapshot of a connection's activity, for idle detection
// and diagnostics.
type ConnStats struct {
	// IncomingInFlight is the number of incoming requests being handled.
	IncomingInFlight int
	// OutgoingInFlight is the number of outgoing calls awaiting a response.
	OutgoingInFlight int
	// LastActivity is the time of the last message read or written.
	LastActivity time.Time
	// LastReceived is the time of the last message read; zero before it.
	LastReceived time.Time
}

// Conn is a bidirectional JSON-RPC 2.0 connection over a framed stream:
// both ends may call and notify the other. It is safe for concurrent use.
//
// A Conn starts reading as soon as it is created and lives until [Conn.Close]
// is called, the stream ends, or the peer violates the framing; [Conn.Done]
// is closed then and [Conn.Err] tells why. Closing fails every pending call
// with an error wrapping [ErrClosed], cancels the context of every running
// handler and waits for all the Conn's goroutines to return.
type Conn struct {
	rwc  io.ReadWriteCloser
	r    *Reader
	w    *Writer
	opts ConnOptions
	log  *slog.Logger

	nextID   atomic.Int64
	lastSeen atomic.Int64 // unix nanos
	lastRead atomic.Int64 // unix nanos, 0 = never

	mu      sync.Mutex
	pending map[idKey]chan *Message      // outgoing calls awaiting a response
	running map[idKey]context.CancelFunc // incoming requests being handled
	err     error

	out    chan outgoing
	notifQ chan *Request
	sem    chan struct{}

	ctx       context.Context // cancelled on close: parent of handler contexts
	cancel    context.CancelFunc
	done      chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

type outgoing struct {
	frame []byte
	done  chan error
}

type idKey struct {
	n     int64
	s     string
	isStr bool
}

func keyOf(id ID) idKey { return idKey{n: id.num, s: id.str, isStr: id.isStr} }

// NewConn returns a connection over rwc and starts serving it. rwc is
// closed when the connection closes.
func NewConn(rwc io.ReadWriteCloser, opts ConnOptions) *Conn {
	if opts.MaxMessageSize <= 0 {
		opts.MaxMessageSize = DefaultMaxMessageSize
	}
	if opts.MaxConcurrentRequests <= 0 {
		opts.MaxConcurrentRequests = DefaultMaxConcurrentRequests
	}
	if opts.MaxPendingNotifications <= 0 {
		opts.MaxPendingNotifications = DefaultMaxPendingNotifications
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &Conn{
		rwc:     rwc,
		r:       NewReader(rwc, opts.MaxMessageSize),
		w:       NewWriter(rwc, opts.MaxMessageSize),
		opts:    opts,
		log:     log,
		pending: map[idKey]chan *Message{},
		running: map[idKey]context.CancelFunc{},
		out:     make(chan outgoing),
		notifQ:  make(chan *Request, opts.MaxPendingNotifications),
		sem:     make(chan struct{}, opts.MaxConcurrentRequests),
		ctx:     ctx,
		cancel:  cancel,
		done:    make(chan struct{}),
	}
	c.touch()
	c.wg.Add(3)
	go c.readLoop()
	go c.writeLoop()
	go c.notifyLoop()
	return c
}

// Done returns a channel closed when the connection is closed.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Err returns why the connection closed: an error wrapping [ErrClosed]
// (alone after [Conn.Close], with the cause otherwise). It returns nil
// while the connection is open.
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Stats returns a snapshot of the connection's activity.
func (c *Conn) Stats() ConnStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := ConnStats{
		IncomingInFlight: len(c.running),
		OutgoingInFlight: len(c.pending),
		LastActivity:     time.Unix(0, c.lastSeen.Load()),
	}
	if n := c.lastRead.Load(); n != 0 {
		st.LastReceived = time.Unix(0, n)
	}
	return st
}

// Close closes the connection and waits for its goroutines, including
// running handlers (whose contexts are cancelled), to return. It is
// idempotent. Close must not be called from a [Handler]: it would wait for
// itself.
func (c *Conn) Close() error {
	c.shutdown(ErrClosed)
	c.wg.Wait()
	return nil
}

// Call sends a request and waits for its response, decoding the result into
// result (which may be nil to discard it).
//
// The call's deadline is the earlier of ctx's and [ConnOptions.CallTimeout].
// When ctx is done first, Call sends "$/cancelRequest" to the peer and
// returns an error wrapping ctx.Err() (so [CodeOf] gives [CodeCancelled] or
// [CodeTimeout]). An error response is returned as an [*Error]. A request
// larger than the size limit is refused with [CodeMessageTooLarge] before
// anything is sent.
func (c *Conn) Call(ctx context.Context, method string, params, result any) error {
	if d := c.timeout(c.opts.CallTimeout, method); d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}
	id := NumberID(c.nextID.Add(1))
	msg, err := NewRequest(id, method, params)
	if err != nil {
		return err
	}
	frame, err := c.encode(msg)
	if err != nil {
		return err
	}

	ch := make(chan *Message, 1)
	key := keyOf(id)
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return err
	}
	c.pending[key] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
	}()

	if err := c.send(ctx, frame); err != nil {
		if ctx.Err() != nil {
			// ctx ended while the writer held the frame: it may have been
			// written, so tell the peer (a cancel for an unknown ID is
			// ignored by spec) rather than leave its handler running.
			c.cancelRemote(id)
		}
		return fmt.Errorf("protocol: %s: %w", method, err)
	}
	select {
	case resp := <-ch:
		if resp.Error != nil {
			return resp.Error
		}
		if result != nil {
			if err := json.Unmarshal(resp.Result, result); err != nil {
				return Errorf(CodeInternalError, "%s: invalid result: %v", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.cancelRemote(id)
		return fmt.Errorf("protocol: %s: %w", method, ctx.Err())
	case <-c.done:
		return c.Err()
	}
}

// Notify sends a notification. It returns once the frame is written (or
// when ctx is done, in which case it may or may not have been sent).
func (c *Conn) Notify(ctx context.Context, method string, params any) error {
	msg, err := NewNotification(method, params)
	if err != nil {
		return err
	}
	frame, err := c.encode(msg)
	if err != nil {
		return err
	}
	if err := c.send(ctx, frame); err != nil {
		return fmt.Errorf("protocol: %s: %w", method, err)
	}
	return nil
}

func (c *Conn) timeout(f func(string) time.Duration, method string) time.Duration {
	if f == nil {
		return 0
	}
	return f(method)
}

func (c *Conn) encode(m *Message) ([]byte, error) {
	frame, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("protocol: encode %s: %w", m.Method, err)
	}
	if len(frame) > c.opts.MaxMessageSize {
		return nil, Errorf(CodeMessageTooLarge, "message of %d bytes exceeds the %d-byte limit",
			len(frame), c.opts.MaxMessageSize).WithData(ErrorData{Limit: int64(c.opts.MaxMessageSize)})
	}
	return frame, nil
}

// send hands a frame to the writer goroutine and waits until it is written.
func (c *Conn) send(ctx context.Context, frame []byte) error {
	item := outgoing{frame: frame, done: make(chan error, 1)}
	select {
	case c.out <- item:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return c.Err()
	}
	// The writer took the frame: it always reports the outcome, since
	// shutdown closes the stream (unblocking the write) before closing
	// c.done. Not selecting on c.done here keeps a frame that was written
	// from being reported as failed when the peer closes right after
	// reading it (e.g. "exit").
	select {
	case err := <-item.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// sendAsync sends a frame from a tracked goroutine, without blocking the
// caller (cancellations, responses produced off the read loop).
func (c *Conn) sendAsync(frame []byte) {
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return
	}
	c.wg.Add(1)
	c.mu.Unlock()
	go func() {
		defer c.wg.Done()
		_ = c.send(c.ctx, frame)
	}()
}

func (c *Conn) cancelRemote(id ID) {
	msg, err := NewNotification(MethodCancelRequest, CancelParams{ID: id})
	if err != nil {
		return
	}
	if frame, err := c.encode(msg); err == nil {
		c.sendAsync(frame)
	}
}

func (c *Conn) touch() { c.lastSeen.Store(time.Now().UnixNano()) }

// shutdown closes the connection once, recording cause.
func (c *Conn) shutdown(cause error) {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.err = cause
		for k, cancel := range c.running {
			cancel()
			delete(c.running, k)
		}
		c.mu.Unlock()
		c.cancel()
		_ = c.rwc.Close()
		close(c.done)
	})
}

func (c *Conn) writeLoop() {
	defer c.wg.Done()
	for {
		select {
		case item := <-c.out:
			err := c.w.WriteFrame(item.frame)
			item.done <- err
			if err != nil {
				c.shutdown(fmt.Errorf("%w: %w", ErrClosed, err))
				return
			}
			c.touch()
		case <-c.ctx.Done():
			return
		}
	}
}

func (c *Conn) readLoop() {
	defer c.wg.Done()
	for {
		body, err := c.r.ReadFrame()
		if err != nil {
			switch {
			case errors.Is(err, io.EOF):
				c.shutdown(fmt.Errorf("%w: peer closed the stream", ErrClosed))
			case c.ctx.Err() != nil:
				// Closed locally: the read failed because rwc was closed.
			default:
				c.shutdown(fmt.Errorf("%w: %w", ErrClosed, err))
			}
			return
		}
		c.touch()
		c.lastRead.Store(c.lastSeen.Load())
		msg, id, derr := DecodeMessage(body)
		if derr != nil {
			c.log.Warn("plugin protocol: invalid message", "err", derr)
			var perr *Error
			if errors.As(derr, &perr) {
				c.reply(id, perr)
			}
			continue
		}
		switch msg.Kind() {
		case KindResponse:
			c.deliver(msg)
		case KindRequest:
			c.startHandler(&Request{ID: msg.ID, Method: msg.Method, Params: msg.Params})
		case KindNotification:
			if msg.Method == MethodCancelRequest {
				c.cancelLocal(msg.Params)
				continue
			}
			select {
			case c.notifQ <- &Request{Method: msg.Method, Params: msg.Params}:
			default:
				c.shutdown(fmt.Errorf("%w: more than %d pending notifications", ErrClosed, c.opts.MaxPendingNotifications))
				return
			}
		default:
		}
	}
}

func (c *Conn) deliver(msg *Message) {
	if !msg.ID.IsValid() {
		c.log.Warn("plugin protocol: peer reported an error", "err", msg.Error)
		return
	}
	c.mu.Lock()
	ch, ok := c.pending[keyOf(msg.ID)]
	if ok {
		delete(c.pending, keyOf(msg.ID))
	}
	c.mu.Unlock()
	if !ok {
		c.log.Debug("plugin protocol: response to an unknown or abandoned request", "id", msg.ID.String())
		return
	}
	ch <- msg // buffered, never blocks
}

func (c *Conn) cancelLocal(raw json.RawMessage) {
	var p CancelParams
	if err := DecodeParams(raw, &p); err != nil || !p.ID.IsValid() {
		c.log.Warn("plugin protocol: invalid $/cancelRequest", "params", string(raw))
		return
	}
	c.mu.Lock()
	cancel, ok := c.running[keyOf(p.ID)]
	c.mu.Unlock()
	if ok {
		cancel()
	}
}

func (c *Conn) startHandler(req *Request) {
	select {
	case c.sem <- struct{}{}:
	default:
		c.reply(req.ID, Errorf(CodeRateLimited, "more than %d concurrent requests", c.opts.MaxConcurrentRequests).
			WithData(ErrorData{Reason: "concurrency", Limit: int64(c.opts.MaxConcurrentRequests)}))
		return
	}
	ctx, cancel := context.WithCancel(c.ctx)
	if d := c.timeout(c.opts.HandlerTimeout, req.Method); d > 0 {
		ctx, cancel = withTimeout(ctx, cancel, d)
	}
	key := keyOf(req.ID)
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		cancel()
		<-c.sem
		return
	}
	if _, dup := c.running[key]; dup {
		c.mu.Unlock()
		cancel()
		<-c.sem
		c.reply(req.ID, Errorf(CodeInvalidRequest, "id %s is already in use", req.ID))
		return
	}
	c.running[key] = cancel
	c.wg.Add(1)
	c.mu.Unlock()

	go func() {
		defer c.wg.Done()
		defer func() { <-c.sem }()
		result, err := c.invoke(ctx, req)
		c.mu.Lock()
		delete(c.running, key)
		c.mu.Unlock()
		if err != nil && ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			err = ctx.Err()
		}
		cancel()
		c.respond(req.ID, result, err)
	}()
}

// withTimeout wraps an existing cancellable context with a deadline and
// returns a cancel function releasing both.
func withTimeout(ctx context.Context, cancel context.CancelFunc, d time.Duration) (context.Context, context.CancelFunc) {
	tctx, tcancel := context.WithTimeout(ctx, d)
	return tctx, func() { tcancel(); cancel() }
}

func (c *Conn) notifyLoop() {
	defer c.wg.Done()
	for {
		select {
		case req := <-c.notifQ:
			ctx, cancel := context.WithCancel(c.ctx)
			if d := c.timeout(c.opts.HandlerTimeout, req.Method); d > 0 {
				ctx, cancel = withTimeout(ctx, cancel, d)
			}
			if _, err := c.invoke(ctx, req); err != nil {
				c.log.Warn("plugin protocol: notification handler failed", "method", req.Method, "err", err)
			}
			cancel()
		case <-c.ctx.Done():
			return
		}
	}
}

func (c *Conn) invoke(ctx context.Context, req *Request) (result any, err error) {
	defer func() {
		if r := recover(); r != nil {
			c.log.Error("plugin protocol: handler panicked", "method", req.Method, "panic", r, "stack", string(debug.Stack()))
			result, err = nil, Errorf(CodeInternalError, "handler for %s panicked", req.Method)
		}
	}()
	if c.opts.Handler == nil {
		return nil, Errorf(CodeMethodNotFound, "method %q not found", req.Method)
	}
	return c.opts.Handler.Handle(ctx, req)
}

// respond encodes and sends the response of a handled request.
func (c *Conn) respond(id ID, result any, err error) {
	if err != nil {
		c.reply(id, ToError(err))
		return
	}
	msg, merr := NewResponse(id, result)
	if merr != nil {
		c.reply(id, Errorf(CodeInternalError, "cannot encode result: %v", merr))
		return
	}
	frame, eerr := c.encode(msg)
	if eerr != nil {
		c.reply(id, ToError(eerr))
		return
	}
	_ = c.send(c.ctx, frame)
}

// reply sends an error response (or nothing if it cannot be encoded).
func (c *Conn) reply(id ID, e *Error) {
	frame, err := c.encode(NewErrorResponse(id, e))
	if err != nil {
		c.log.Error("plugin protocol: cannot encode error response", "err", err)
		return
	}
	c.sendAsync(frame)
}
