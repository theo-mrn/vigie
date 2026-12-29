package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// ErrExitWithoutShutdown is returned by Serve when Vigie sent "exit"
// without "shutdown" first (an abnormal stop: exit with status 1).
var ErrExitWithoutShutdown = errors.New("sdk: exit without shutdown")

// closeGrace bounds how long Serve waits for the connection's goroutines
// after the session ended. A read blocked on the process's stdin cannot be
// interrupted; the process exits right after anyway.
const closeGrace = time.Second

// Serve serves the plugin on stdin/stdout until Vigie asks it to exit. It
// returns nil after a clean "shutdown" + "exit", and an error otherwise
// (registration mistakes, lost connection, exit without shutdown): exit
// the process with a non-zero status then.
//
// While serving, os.Stdout is redirected to stderr and os.Stdin to an empty
// reader, so a stray fmt.Println cannot corrupt the protocol stream.
func (p *Plugin) Serve() error {
	rwc, restore, err := stdioTransport()
	if err != nil {
		return err
	}
	defer restore()
	return p.ServeConn(context.Background(), rwc)
}

// ServeConn serves the plugin on an arbitrary stream (tests, custom
// transports) until "exit", the end of the stream or ctx's cancellation.
// rwc is closed when it returns.
func (p *Plugin) ServeConn(ctx context.Context, rwc io.ReadWriteCloser) error {
	if len(p.regErrs) > 0 {
		_ = rwc.Close()
		return errors.Join(p.regErrs...)
	}
	p.mu.Lock()
	if p.serving {
		p.mu.Unlock()
		_ = rwc.Close()
		return errors.New("sdk: plugin is already serving")
	}
	p.serving = true
	p.mu.Unlock()

	st := &session{
		p:        p,
		exit:     make(chan struct{}),
		connSet:  make(chan struct{}),
		watches:  map[string]*Watch{},
		earlyEvt: map[string][]protocol.K8sChangedParams{},
	}
	conn := protocol.NewConn(rwc, protocol.ConnOptions{
		Handler:        protocol.HandlerFunc(st.handle),
		HandlerTimeout: st.timeout,
		Logger:         p.log,
	})
	st.conn = conn
	close(st.connSet)
	p.setState(st)

	var err error
	select {
	case <-st.exit:
		if !st.wasShutdown() {
			err = ErrExitWithoutShutdown
		}
	case <-conn.Done():
		if !st.wasShutdown() {
			err = fmt.Errorf("sdk: connection to Vigie lost: %w", conn.Err())
		}
	case <-ctx.Done():
		err = ctx.Err()
	}

	p.setState(nil)
	st.closeWatches(ErrNotServing)
	closed := make(chan struct{})
	go func() {
		_ = conn.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(closeGrace):
	}
	p.mu.Lock()
	p.serving = false
	p.mu.Unlock()
	return err
}

func (p *Plugin) setState(st *session) {
	p.mu.Lock()
	p.state = st
	p.mu.Unlock()
}

func (p *Plugin) currentState() *session {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state
}

// session is the state of one connection to Vigie.
type session struct {
	p       *Plugin
	conn    *protocol.Conn
	connSet chan struct{}

	mu          sync.Mutex
	init        *protocol.InitializeParams
	sess        protocol.SessionInfo
	shutdown    bool
	exitOnce    sync.Once
	exit        chan struct{}
	watches     map[string]*Watch
	earlyEvt    map[string][]protocol.K8sChangedParams
	earlyEvents int
}

func (s *session) sessionInfo() protocol.SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sess
}

func (s *session) wasShutdown() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shutdown
}

func (s *session) timeout(method string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.init != nil {
		if m, ok := protocol.Lookup(method); ok && m.Direction == protocol.HostToPlugin && !m.Notification {
			return s.init.Limits.Timeout(method)
		}
		return 0
	}
	return protocol.DefaultTimeout(method)
}

func (s *session) handle(ctx context.Context, req *protocol.Request) (any, error) {
	<-s.connSet
	switch req.Method {
	case protocol.MethodInitialize:
		return s.initialize(req)
	case protocol.MethodInitialized:
		return nil, nil
	case protocol.MethodShutdown:
		s.mu.Lock()
		s.shutdown = true
		s.mu.Unlock()
		return nil, nil
	case protocol.MethodExit:
		s.exitOnce.Do(func() { close(s.exit) })
		return nil, nil
	}
	s.mu.Lock()
	ready, down := s.init != nil, s.shutdown
	s.mu.Unlock()
	if !ready || down {
		if req.IsNotification() {
			return nil, nil
		}
		if down {
			return nil, protocol.NewError(protocol.CodeNotInitialized, "shutting down")
		}
		return nil, protocol.NewError(protocol.CodeNotInitialized, "initialize first")
	}
	return s.dispatch(ctx, req)
}

func (s *session) settings() json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.init == nil {
		return nil
	}
	return s.init.Settings
}

func (s *session) initialize(req *protocol.Request) (any, error) {
	var params protocol.InitializeParams
	if err := req.DecodeParams(&params); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.init != nil {
		return nil, protocol.NewError(protocol.CodeInvalidRequest, "already initialized")
	}
	version := negotiate(params)
	if version == 0 {
		return nil, protocol.Errorf(protocol.CodeUnsupportedProtocol,
			"host speaks protocol %v, plugin speaks %v", hostVersions(params), protocol.SupportedVersions())
	}
	if params.Plugin.Name != "" && params.Plugin.Name != s.p.name {
		s.p.log.Warn("host knows this plugin under another name", "manifest", params.Plugin.Name)
	}
	s.init = &params
	s.sess = params.Session
	return protocol.InitializeResult{
		Protocol:     version,
		Plugin:       protocol.PluginInfo{Name: s.p.name, Version: s.p.version},
		Capabilities: s.p.capabilities(),
	}, nil
}

func hostVersions(params protocol.InitializeParams) []int {
	if len(params.SupportedProtocols) > 0 {
		return params.SupportedProtocols
	}
	return []int{params.Protocol}
}

// negotiate picks the highest version both sides speak, 0 if none.
func negotiate(params protocol.InitializeParams) int {
	best := 0
	for _, v := range hostVersions(params) {
		if slices.Contains(protocol.SupportedVersions(), v) && v > best {
			best = v
		}
	}
	return best
}

func (s *session) dispatch(ctx context.Context, req *protocol.Request) (any, error) {
	p := s.p
	switch req.Method {
	case protocol.MethodContextChanged:
		var params protocol.ContextChangedParams
		if err := req.DecodeParams(&params); err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.sess = params.Session
		s.mu.Unlock()
		hctx := p.newContext(ctx, req.Method, params.Session.Context, "")
		for _, fn := range p.onContext {
			fn(hctx, params.Session)
		}
		return nil, nil

	case protocol.MethodK8sChanged:
		var params protocol.K8sChangedParams
		if err := req.DecodeParams(&params); err != nil {
			return nil, err
		}
		s.deliver(params)
		return nil, nil

	case protocol.MethodColumnsCompute:
		var params protocol.ColumnsComputeParams
		if err := req.DecodeParams(&params); err != nil {
			return nil, err
		}
		reg, ok := p.columns[params.Column]
		if !ok {
			return nil, notFound("column", params.Column)
		}
		cells, err := reg.fn(p.newContext(ctx, req.Method, params.Context, ""), fromWireList(params.Objects))
		if err != nil {
			return nil, err
		}
		if cells == nil {
			cells = map[string]Cell{}
		}
		for uid, c := range cells {
			if err := c.Validate(); err != nil {
				return nil, invalidOutput("column %q, uid %q: %v", params.Column, uid, err)
			}
		}
		return protocol.ColumnsComputeResult{Values: cells, MaxAgeSeconds: int(math.Ceil(reg.maxAge.Seconds()))}, nil

	case protocol.MethodDetailsRender:
		var params protocol.DetailsRenderParams
		if err := req.DecodeParams(&params); err != nil {
			return nil, err
		}
		hctx := p.newContext(ctx, req.Method, params.Context, "")
		var d Details
		var err error
		if params.Row != nil {
			fn, ok := p.rowTabs[params.Tab]
			if !ok {
				return nil, notFound("row tab", params.Tab)
			}
			row := ViewRow{View: params.View, Row: *params.Row}
			if params.Object.Name != "" {
				row.Object = FromWire(params.Object)
			}
			d, err = fn(hctx, row)
		} else {
			fn, ok := p.tabs[params.Tab]
			if !ok {
				return nil, notFound("detail tab", params.Tab)
			}
			d, err = fn(hctx, FromWire(params.Object))
		}
		if err != nil {
			return nil, err
		}
		if err := d.Validate(); err != nil {
			return nil, invalidOutput("detail tab %q: %v", params.Tab, err)
		}
		return d, nil

	case protocol.MethodActionPreview, protocol.MethodActionRun:
		return s.action(ctx, req)

	case protocol.MethodCommandRun:
		var params protocol.CommandRunParams
		if err := req.DecodeParams(&params); err != nil {
			return nil, err
		}
		fn, ok := p.commands[params.Command]
		if !ok {
			return nil, notFound("command", params.Command)
		}
		res, err := fn(p.newContext(ctx, req.Method, params.Context, params.RunToken), Invocation{
			Namespace: params.Namespace, Kind: params.Kind, Selection: fromWireList(params.Selection),
		})
		if err != nil {
			return nil, err
		}
		if err := res.Validate(); err != nil {
			return nil, invalidOutput("command %q: %v", params.Command, err)
		}
		return res, nil

	case protocol.MethodSecurityCheck:
		var params protocol.SecurityCheckParams
		if err := req.DecodeParams(&params); err != nil {
			return nil, err
		}
		fn, ok := p.rules[params.Rule]
		if !ok {
			return nil, notFound("rule", params.Rule)
		}
		fs, err := fn(p.newContext(ctx, req.Method, params.Context, ""), fromWireList(params.Objects))
		if err != nil {
			return nil, err
		}
		return findingsResult("rule", params.Rule, fs)

	case protocol.MethodSecurityFindings:
		var params protocol.SecurityFindingsParams
		if err := req.DecodeParams(&params); err != nil {
			return nil, err
		}
		fn, ok := p.providers[params.Provider]
		if !ok {
			return nil, notFound("findings provider", params.Provider)
		}
		fs, err := fn(p.newContext(ctx, req.Method, params.Context, ""), FindingsRequest{Namespace: params.Namespace})
		if err != nil {
			return nil, err
		}
		return findingsResult("findings provider", "", fs)

	case protocol.MethodProblemsDetect:
		var params protocol.ProblemsDetectParams
		if err := req.DecodeParams(&params); err != nil {
			return nil, err
		}
		fn, ok := p.detectors[params.Detector]
		if !ok {
			return nil, notFound("problem detector", params.Detector)
		}
		ps, err := fn(p.newContext(ctx, req.Method, params.Context, ""), ProblemsRequest{Namespace: params.Namespace})
		if err != nil {
			return nil, err
		}
		if ps == nil {
			ps = []Problem{}
		}
		for i, pb := range ps {
			if err := pb.Validate(); err != nil {
				return nil, invalidOutput("problem detector %q, problem %d: %v", params.Detector, i, err)
			}
		}
		return protocol.ProblemsDetectResult{Problems: ps}, nil

	case protocol.MethodViewRows:
		var params protocol.ViewRowsParams
		if err := req.DecodeParams(&params); err != nil {
			return nil, err
		}
		fn, ok := p.views[params.View]
		if !ok {
			return nil, notFound("view", params.View)
		}
		rows, err := fn(p.newContext(ctx, req.Method, params.Context, ""), ViewRequest{Namespace: params.Namespace})
		if err != nil {
			return nil, err
		}
		if rows == nil {
			rows = []Row{}
		}
		for i, r := range rows {
			if err := r.Validate(); err != nil {
				return nil, invalidOutput("view %q, row %d: %v", params.View, i, err)
			}
		}
		return protocol.ViewRowsResult{Rows: rows}, nil

	case protocol.MethodStatusRender:
		var params protocol.StatusRenderParams
		if err := req.DecodeParams(&params); err != nil {
			return nil, err
		}
		fn, ok := p.segments[params.Segment]
		if !ok {
			return nil, notFound("status segment", params.Segment)
		}
		c, err := fn(p.newContext(ctx, req.Method, params.Context, ""))
		if err != nil {
			return nil, err
		}
		if err := c.Validate(); err != nil {
			return nil, invalidOutput("status segment %q: %v", params.Segment, err)
		}
		return protocol.StatusRenderResult{Cell: c}, nil
	}
	if req.IsNotification() {
		return nil, nil
	}
	return nil, protocol.Errorf(protocol.CodeMethodNotFound, "method %q not supported", req.Method)
}

func (s *session) action(ctx context.Context, req *protocol.Request) (any, error) {
	p := s.p
	var params protocol.ActionParams
	if err := req.DecodeParams(&params); err != nil {
		return nil, err
	}
	fns, ok := p.actions[params.Action]
	if !ok {
		return nil, notFound("action", params.Action)
	}
	t := Target{
		Kind: params.Kind, Objects: fromWireList(params.Targets), Params: params.Params,
		View: params.View, Rows: params.Rows,
	}
	if t.Params == nil {
		t.Params = map[string]string{}
	}
	if req.Method == protocol.MethodActionPreview {
		if fns.Preview == nil {
			return Preview{Summary: defaultSummary(params.Action, t)}, nil
		}
		pv, err := fns.Preview(p.newContext(ctx, req.Method, params.Context, ""), t)
		if err != nil {
			return nil, err
		}
		if err := pv.Validate(); err != nil {
			return nil, invalidOutput("action %q preview: %v", params.Action, err)
		}
		return pv, nil
	}
	res, err := fns.Run(p.newContext(ctx, req.Method, params.Context, params.RunToken), t)
	if err != nil {
		return nil, err
	}
	if err := res.Validate(); err != nil {
		return nil, invalidOutput("action %q result: %v", params.Action, err)
	}
	return res, nil
}

func defaultSummary(action string, t Target) string {
	switch len(t.Rows) {
	case 0:
	case 1:
		return fmt.Sprintf("%s on %s", action, t.Rows[0].ID)
	default:
		return fmt.Sprintf("%s on %d rows of %s", action, len(t.Rows), t.View)
	}
	if len(t.Objects) == 1 {
		return fmt.Sprintf("%s on %s", action, t.Objects[0].Ref())
	}
	return fmt.Sprintf("%s on %d %s", action, len(t.Objects), t.Kind)
}

func findingsResult(what, ruleID string, fs []Finding) (any, error) {
	out := make([]Finding, len(fs))
	for i, f := range fs {
		if f.RuleID == "" {
			f.RuleID = ruleID
		}
		if err := f.Validate(); err != nil {
			return nil, invalidOutput("%s %q, finding %d: %v", what, ruleID, i, err)
		}
		out[i] = f
	}
	return protocol.FindingsResult{Findings: out}, nil
}

func notFound(what, id string) error {
	return protocol.Errorf(protocol.CodeMethodNotFound, "no %s %q registered", what, id)
}

// invalidOutput reports a handler result that breaks the rendering rules
// (control characters, unknown health…): a plugin bug, surfaced instead of
// sent.
func invalidOutput(format string, args ...any) error {
	return protocol.Errorf(protocol.CodeInternalError, "invalid output: "+format, args...)
}
