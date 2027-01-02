package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// Supervision defaults (protocol §6.4, §15).
const (
	// DefaultIdleTimeout stops a plugin that received no hook call for
	// this long and holds no watch.
	DefaultIdleTimeout = 10 * time.Minute
	// onDemandKeep, onDemandList and onDemandRest replace it for the plugins
	// that start on demand (activation.onDemand): the time without a call
	// made for what the user opened, without a call for the cells of a list
	// (asked again every minute or so, whatever the list), and without any
	// message (see background).
	onDemandKeep = 2 * time.Minute
	onDemandList = 10 * time.Second
	onDemandRest = time.Second
	// CrashWindow and MaxCrashes: a plugin crashing MaxCrashes times
	// within CrashWindow is disabled for the session.
	CrashWindow = 5 * time.Minute
	MaxCrashes  = 3
	// MaxConsecutiveTimeouts hook timeouts in a row, without a message from
	// the plugin meanwhile, make the host kill and restart it (counted as a
	// crash).
	MaxConsecutiveTimeouts = 5
	// maxBackoff caps the restart delay (1 s, 2 s, 4 s… 30 s).
	maxBackoff = 30 * time.Second
	// maxErrorRunes truncates plugin error messages (protocol §10.5).
	maxErrorRunes = 512
)

// State is the runtime state of an Instance.
type State int

// Instance states.
const (
	// StateStopped: not running; started on next need (after the backoff
	// delay when it crashed).
	StateStopped State = iota
	// StateStarting: process started, handshake in progress.
	StateStarting
	// StateRunning: the process is alive and initialized.
	StateRunning
	// StateCrashed: disabled for the session after repeated crashes.
	StateCrashed
	// StateFailed: cannot run (incompatible protocol, failed initialize,
	// missing executable): not restarted.
	StateFailed
	// StateClosed: the instance was closed.
	StateClosed
)

// Config configures an Instance.
type Config struct {
	// Manifest is the plugin's validated manifest (required).
	Manifest *manifest.Manifest
	// Granted are the permissions the user granted: the host enforces
	// exactly these.
	Granted []string
	// Launcher starts the process (required).
	Launcher Launcher
	// Env is the (already filtered) environment of the process.
	Env []string
	// Settings is the plugin's part of config.yaml (a JSON object, may be
	// empty), sent in initialize.
	Settings json.RawMessage
	// StateDir holds the plugin's private storage ("" = storage disabled).
	StateDir string
	// IdleTimeout stops an idle plugin (default DefaultIdleTimeout; < 0
	// never).
	IdleTimeout time.Duration
	// LogLines is the size of the stderr ring (default DefaultLogLines).
	LogLines int
	// Shared is the state shared by the instances of a manager (required).
	Shared *Shared
	// OnChange is called (in its own goroutine) when the state changes.
	OnChange func()
}

// Instance supervises one plugin: it starts the process on first need,
// performs the handshake, serves its host API calls, restarts it after a
// crash with exponential backoff, disables it after repeated crashes, and
// stops it when idle. It is safe for concurrent use.
type Instance struct {
	cfg     Config
	name    string
	perms   protocol.PermissionSet
	limits  protocol.Limits
	shared  *Shared
	log     *slog.Logger
	logs    *logCapture
	storage *storage

	mu         sync.Mutex
	state      State
	detail     string
	run        *proc
	starting   chan struct{}
	crashes    []time.Time
	crashTotal int
	retryAt    time.Time
	timeouts   int
	lastHook   time.Time
	keepUntil  time.Time // when it starts on demand
	timers     map[*workTimer]struct{}
	previews   []*previewCollector
	session    protocol.SessionInfo // last session sent to the plugin

	wg sync.WaitGroup
}

// proc is one running process of an Instance.
type proc struct {
	p        Process
	conn     *protocol.Conn
	api      *api
	caps     protocol.Capabilities
	stopping atomic.Bool
	// calls is the number of hook calls that hold the process, guarded by
	// Instance.mu. The connection only counts a call once it is sent.
	calls  int
	exited chan struct{}
	done   chan struct{}
	// stderrDone closes once stderr is read to the end (or at once when
	// the process has none), so a crash is recorded after its trace.
	stderrDone chan struct{}
}

// NewInstance returns a stopped instance. Nothing is started until the
// first hook call.
func NewInstance(cfg Config) (*Instance, error) {
	if cfg.Manifest == nil || cfg.Launcher == nil || cfg.Shared == nil {
		return nil, errors.New("plugin instance: manifest, launcher and shared state are required")
	}
	perms, err := protocol.ParsePermissions(cfg.Granted)
	if err != nil {
		return nil, fmt.Errorf("plugin %s: %w", cfg.Manifest.Name, err)
	}
	if cfg.IdleTimeout == 0 {
		cfg.IdleTimeout = DefaultIdleTimeout
	}
	name := cfg.Manifest.Name
	log := cfg.Shared.log.With("plugin", name)
	in := &Instance{
		cfg: cfg, name: name, perms: perms, limits: cfg.Shared.limits, shared: cfg.Shared,
		log: log, logs: newLogCapture(name, cfg.Shared.log, cfg.LogLines),
		timers: map[*workTimer]struct{}{},
	}
	in.storage = newStorage(cfg.StateDir, in.limits)
	return in, nil
}

// Name returns the plugin name.
func (in *Instance) Name() string { return in.name }

// Permissions returns the granted permissions.
func (in *Instance) Permissions() protocol.PermissionSet { return in.perms }

// Manifest returns the plugin's manifest.
func (in *Instance) Manifest() *manifest.Manifest { return in.cfg.Manifest }

// Status returns the state, a human detail (crash reason…) and the number
// of crashes this session.
func (in *Instance) Status() (state State, detail string, crashes int) {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.state, in.detail, in.crashTotal
}

// Capabilities returns the effective capabilities of the running process
// (manifest ∩ plugin), ok=false when it is not running.
func (in *Instance) Capabilities() (protocol.Capabilities, bool) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.run == nil || in.state != StateRunning {
		return protocol.Capabilities{}, false
	}
	return in.run.caps, true
}

// Logs returns the last n stderr lines (and host notes), oldest first.
func (in *Instance) Logs(n int) []string { return in.logs.lines(n) }

// Reset re-enables a plugin disabled after repeated crashes (or failed):
// it is started again on next need.
func (in *Instance) Reset() {
	in.mu.Lock()
	if in.state == StateCrashed || in.state == StateFailed {
		in.state, in.detail = StateStopped, ""
	}
	in.crashes, in.retryAt, in.timeouts = nil, time.Time{}, 0
	in.mu.Unlock()
	in.changed()
}

func (in *Instance) changed() {
	if f := in.cfg.OnChange; f != nil {
		go f()
	}
}

// errUnavailable builds the error returned while the plugin cannot run.
func (in *Instance) errUnavailable(format string, args ...any) *protocol.Error {
	return protocol.Errorf(protocol.CodeUnavailable, "plugin %s "+format, append([]any{in.name}, args...)...)
}

// ensure returns the running process, starting it if needed. It counts as in
// use until the caller calls release: retire leaves it alone.
func (in *Instance) ensure(ctx context.Context) (*proc, error) {
	for {
		in.mu.Lock()
		switch in.state {
		case StateClosed:
			in.mu.Unlock()
			return nil, in.errUnavailable("is stopped")
		case StateRunning:
			r := in.run
			r.calls++
			in.lastHook = time.Now()
			in.mu.Unlock()
			return r, nil
		case StateCrashed:
			d := in.detail
			in.mu.Unlock()
			return nil, in.errUnavailable("is disabled for this session: %s", d)
		case StateFailed:
			d := in.detail
			in.mu.Unlock()
			return nil, in.errUnavailable("cannot run: %s", d)
		case StateStarting:
			ch := in.starting
			in.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return nil, fmt.Errorf("plugin %s: %w", in.name, ctx.Err())
			}
		default: // StateStopped
			if wait := time.Until(in.retryAt); wait > 0 {
				in.mu.Unlock()
				return nil, in.errUnavailable("stopped; restarting in %s", wait.Round(time.Second)).
					WithData(protocol.ErrorData{RetryAfterMs: wait.Milliseconds()})
			}
			ch := make(chan struct{})
			in.state, in.starting = StateStarting, ch
			in.mu.Unlock()
			r, err := in.start()
			close(ch)
			if err != nil {
				return nil, err
			}
			return r, nil
		}
	}
}

// release gives back a process returned by ensure.
func (in *Instance) release(r *proc) {
	in.mu.Lock()
	r.calls--
	in.mu.Unlock()
}

// errFatalStart marks start failures that must not be retried.
type errFatalStart struct{ err error }

func (e errFatalStart) Error() string { return e.err.Error() }
func (e errFatalStart) Unwrap() error { return e.err }

// start launches the process and performs the handshake. The caller set
// StateStarting; start leaves StateRunning, StateStopped (crash, with
// backoff) or StateFailed. The process returned is held, as by ensure.
func (in *Instance) start() (*proc, error) {
	r, err := in.launch()
	if err != nil {
		var fatal errFatalStart
		in.mu.Lock()
		if errors.As(err, &fatal) {
			in.state, in.detail = StateFailed, protocol.SanitizeLine(err.Error(), maxErrorRunes)
			in.mu.Unlock()
			in.logs.note("cannot start: " + err.Error())
			in.log.Warn("plugin cannot run", "err", err)
			in.shared.Notify(in.name, protocol.LevelError, fmt.Sprintf("plugin %s cannot run: %v", in.name, err))
			in.changed()
		} else {
			in.state = StateStopped
			in.mu.Unlock()
			in.recordCrash("start failed: " + err.Error())
		}
		return nil, in.errUnavailable("failed to start: %s", protocol.SanitizeLine(err.Error(), maxErrorRunes))
	}
	in.mu.Lock()
	if in.state == StateClosed {
		in.mu.Unlock()
		in.stop(r)
		<-r.done
		return nil, in.errUnavailable("is stopped")
	}
	in.state, in.detail, in.run, in.timeouts = StateRunning, "", r, 0
	r.calls++
	in.lastHook = time.Now()
	in.mu.Unlock()
	if in.cfg.Manifest.Activation.OnDemand {
		in.log.Debug("plugin started") // often
	} else {
		in.logs.note("started")
		in.log.Info("plugin started")
	}
	in.changed()
	return r, nil
}

// launch starts the process, initializes it and starts its monitor.
func (in *Instance) launch() (*proc, error) {
	p, err := in.cfg.Launcher.Launch(in.cfg.Env)
	if err != nil {
		return nil, errFatalStart{err}
	}
	r := &proc{p: p, exited: make(chan struct{}), done: make(chan struct{}), stderrDone: make(chan struct{})}
	if se := p.Stderr(); se != nil {
		in.wg.Go(func() {
			defer close(r.stderrDone)
			in.logs.consume(se)
		})
	} else {
		close(r.stderrDone)
	}
	r.api = newAPI(in, r)
	r.conn = protocol.NewConn(p.Stream(), protocol.ConnOptions{
		Handler:               r.api,
		MaxMessageSize:        in.limits.MaxMessageBytes,
		MaxConcurrentRequests: in.limits.MaxConcurrentRequests,
		HandlerTimeout:        protocol.DefaultTimeout,
		Logger:                in.log,
	})
	in.wg.Go(func() {
		_ = p.Wait()
		close(r.exited)
	})

	sess, _ := in.shared.backend.Active()
	in.mu.Lock()
	in.session = sess
	in.mu.Unlock()
	params := protocol.InitializeParams{
		Protocol:           protocol.ProtocolVersion,
		SupportedProtocols: protocol.SupportedVersions(),
		VigieVersion:       in.shared.version,
		Plugin:             protocol.PluginInfo{Name: in.name, Version: in.cfg.Manifest.Version},
		GrantedPermissions: in.perms.Strings(),
		Session:            sess,
		Theme:              protocol.ThemeInfo{Name: "vigie", Dark: true},
		Limits:             in.limits,
		Settings:           in.cfg.Settings,
	}
	ictx, cancel := context.WithTimeout(context.Background(), protocol.DefaultTimeout(protocol.MethodInitialize))
	defer cancel()
	var res protocol.InitializeResult
	if err := r.conn.Call(ictx, protocol.MethodInitialize, params, &res); err != nil {
		in.abort(r)
		var perr *protocol.Error
		if errors.As(err, &perr) && r.conn.Err() == nil {
			// The plugin answered with an error (UnsupportedProtocol…):
			// not restarted (protocol §15).
			return nil, errFatalStart{fmt.Errorf("initialize: %s", protocol.SanitizeLine(perr.Error(), maxErrorRunes))}
		}
		return nil, fmt.Errorf("initialize: %w", err)
	}
	if !slices.Contains(protocol.SupportedVersions(), res.Protocol) {
		in.abort(r)
		return nil, errFatalStart{fmt.Errorf("plugin chose protocol %d, host speaks %v", res.Protocol, protocol.SupportedVersions())}
	}
	if res.Plugin.Name != "" && res.Plugin.Name != in.name {
		in.log.Warn("plugin reports another name than its manifest", "reported", protocol.SanitizeLine(res.Plugin.Name, 64))
	}
	declared := in.cfg.Manifest.Capabilities()
	eff, undeclared := declared.Intersect(res.Capabilities)
	if len(undeclared) > 0 {
		in.log.Warn("plugin serves contributions its manifest does not declare: ignored", "ids", undeclared)
	}
	if missing := notServed(protocol.Capabilities(declared), eff); len(missing) > 0 {
		in.log.Warn("manifest contributions not served by the plugin: hidden", "ids", missing)
		in.logs.note(fmt.Sprintf("not served (hidden): %v", missing))
	}
	r.caps = eff
	r.api.ready.Store(true)
	nctx, ncancel := context.WithTimeout(context.Background(), protocol.ShutdownGrace)
	defer ncancel()
	if err := r.conn.Notify(nctx, protocol.MethodInitialized, nil); err != nil {
		in.abort(r)
		return nil, fmt.Errorf("initialized: %w", err)
	}
	in.wg.Go(func() { in.monitor(r) })
	return r, nil
}

// abort tears down a process that failed its handshake.
func (in *Instance) abort(r *proc) {
	r.stopping.Store(true)
	_ = r.conn.Close()
	r.p.Kill()
	<-r.exited
}

func notServed(declared, eff protocol.Capabilities) []string {
	var out []string
	add := func(section string, all, served []string) {
		for _, id := range all {
			if !slices.Contains(served, id) {
				out = append(out, section+"/"+id)
			}
		}
	}
	add("columns", declared.Columns, eff.Columns)
	add("actions", declared.Actions, eff.Actions)
	add("detailTabs", declared.DetailTabs, eff.DetailTabs)
	add("rules", declared.Rules, eff.Rules)
	add("findingsProviders", declared.FindingsProviders, eff.FindingsProviders)
	add("problemDetectors", declared.ProblemDetectors, eff.ProblemDetectors)
	add("commands", declared.Commands, eff.Commands)
	add("views", declared.Views, eff.Views)
	add("statusSegments", declared.StatusSegments, eff.StatusSegments)
	return out
}

// monitor waits for the end of a process (crash, stop) and stops it when
// idle.
func (in *Instance) monitor(r *proc) {
	defer close(r.done)
	var tick <-chan time.Time
	if idle := in.cfg.IdleTimeout; idle > 0 {
		every := min(max(idle/4, time.Second), 30*time.Second)
		if in.cfg.Manifest.Activation.OnDemand {
			every = min(idle, onDemandRest)
		}
		t := time.NewTicker(every)
		defer t.Stop()
		tick = t.C
	}
	reason := ""
loop:
	for {
		select {
		case <-r.conn.Done():
			if err := r.conn.Err(); err != nil {
				reason = err.Error()
			}
			break loop
		case <-r.exited:
			reason = "process exited"
			if err := r.p.Wait(); err != nil {
				reason = "process exited: " + err.Error()
			}
			break loop
		case <-tick:
			if in.retire(r) {
				if in.cfg.Manifest.Activation.OnDemand {
					in.log.Debug("plugin not needed anymore: stopping")
				} else {
					in.log.Info("plugin idle: stopping")
					in.logs.note("idle: stopped")
				}
				in.wg.Go(func() { in.stop(r) })
			}
		}
	}
	crashed := !r.stopping.Load()
	r.api.closeWatches(protocol.NewError(protocol.CodeCancelled, "plugin stopped"))
	_ = r.conn.Close()
	select {
	case <-r.exited:
	case <-time.After(protocol.ShutdownGrace):
		r.p.Kill()
		<-r.exited
	}
	in.mu.Lock()
	if in.run == r {
		in.run = nil
		if in.state == StateRunning {
			in.state = StateStopped
		}
	}
	in.mu.Unlock()
	if crashed {
		// The panic or error is on stderr: let it reach the logs first.
		select {
		case <-r.stderrDone:
		case <-time.After(time.Second):
		}
		in.recordCrash(reason)
	} else {
		in.changed()
	}
}

// background reports whether Vigie calls a hook by itself from time to
// time, whatever the user looks at.
func background(method string) bool {
	return method == protocol.MethodProblemsDetect || method == protocol.MethodSecurityFindings || method == protocol.MethodStatusRender
}

// Rest waits for a plugin that starts on demand to stop after a background
// call. It returns at once when the plugin stays for the user, and after
// most in any case.
func (in *Instance) Rest(ctx context.Context, most time.Duration) {
	in.mu.Lock()
	r, stays := in.run, !in.cfg.Manifest.Activation.OnDemand || time.Now().Before(in.keepUntil)
	in.mu.Unlock()
	if r == nil || stays {
		return
	}
	t := time.NewTimer(most)
	defer t.Stop()
	select {
	case <-r.done:
	case <-t.C:
	case <-ctx.Done():
	}
}

// retire reports whether a process is idle: it received no hook call for
// IdleTimeout (much less when it starts on demand), holds no watch and has
// nothing in flight. The next hook call then starts another one, without
// waiting for the end of this one.
func (in *Instance) retire(r *proc) bool {
	if r.api.watchCount() > 0 {
		return false
	}
	st := r.conn.Stats()
	if st.IncomingInFlight > 0 || st.OutgoingInFlight > 0 {
		return false
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.run != r || in.state != StateRunning || r.calls > 0 {
		return false
	}
	idle := in.cfg.IdleTimeout
	if in.cfg.Manifest.Activation.OnDemand {
		if time.Now().Before(in.keepUntil) {
			return false
		}
		idle = min(idle, onDemandRest)
		if time.Since(st.LastActivity) < idle {
			return false // it works between two calls to the host
		}
	}
	if time.Since(in.lastHook) < idle {
		return false
	}
	in.run, in.state = nil, StateStopped
	return true
}

// recordCrash counts a crash: toast, backoff, and disable for the session
// after MaxCrashes within CrashWindow.
func (in *Instance) recordCrash(reason string) {
	reason = protocol.SanitizeLine(reason, maxErrorRunes)
	now := time.Now()
	in.mu.Lock()
	if in.state == StateClosed {
		in.mu.Unlock()
		return
	}
	in.crashes = slices.DeleteFunc(in.crashes, func(t time.Time) bool { return now.Sub(t) >= CrashWindow })
	in.crashes = append(in.crashes, now)
	in.crashTotal++
	n := len(in.crashes)
	var msg, level string
	if n >= MaxCrashes {
		in.state = StateCrashed
		in.detail = fmt.Sprintf("crashed %d times in %s (last: %s)", n, CrashWindow, reason)
		msg, level = fmt.Sprintf("plugin %s stopped and was disabled for this session: %s", in.name, reason), protocol.LevelError
	} else {
		in.state = StateStopped
		in.detail = "stopped: " + reason
		backoff := min(time.Second<<(n-1), maxBackoff)
		in.retryAt = now.Add(backoff)
		msg, level = fmt.Sprintf("plugin %s stopped: %s", in.name, reason), protocol.LevelWarn
	}
	in.mu.Unlock()
	in.logs.note(msg)
	in.log.Warn("plugin crashed", "reason", reason, "crashes", n)
	in.shared.Notify(in.name, level, msg)
	in.changed()
}

// stop shuts a process down: shutdown, exit, close stdin, kill after
// protocol.ShutdownGrace. It does not wait for the monitor.
func (in *Instance) stop(r *proc) {
	if !r.stopping.CompareAndSwap(false, true) {
		return
	}
	deadline := time.Now().Add(protocol.ShutdownGrace)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	r.api.closeWatches(protocol.NewError(protocol.CodeCancelled, "plugin stopping"))
	if err := r.conn.Call(ctx, protocol.MethodShutdown, nil, nil); err == nil {
		_ = r.conn.Notify(ctx, protocol.MethodExit, nil)
	}
	_ = r.conn.Close()
	select {
	case <-r.exited:
	case <-time.After(time.Until(deadline)):
		r.p.Kill()
	}
}

// Stop stops the running process, if any, and waits for it. The instance
// can be started again.
func (in *Instance) Stop() {
	in.mu.Lock()
	r := in.run
	in.mu.Unlock()
	if r == nil {
		return
	}
	in.stop(r)
	<-r.done
}

// Close stops the process for good and waits for every goroutine.
func (in *Instance) Close() {
	in.mu.Lock()
	in.state = StateClosed
	r := in.run
	in.mu.Unlock()
	if r != nil {
		in.stop(r)
		<-r.done
	}
	in.wg.Wait()
}

// Call calls a hook. id is the contribution ID the hook serves: the call
// is refused (MethodNotFound) when the running plugin does not serve it.
// The deadline is the method's (protocol §16); action/run and command/run
// get a work deadline paused while a confirmation is displayed (ADR 0007
// #3). Errors are *protocol.Error values with sanitized messages.
func (in *Instance) Call(ctx context.Context, method, id string, params, result any) error {
	info, ok := protocol.Lookup(method)
	if !ok || info.Direction != protocol.HostToPlugin || info.Notification {
		return protocol.Errorf(protocol.CodeMethodNotFound, "%s is not a hook", method)
	}
	r, err := in.ensure(ctx)
	if err != nil {
		return err
	}
	defer in.release(r)
	if info.Contribution != "" && !serves(r.caps, info.Contribution, id) {
		return protocol.Errorf(protocol.CodeMethodNotFound, "plugin %s does not serve %s %q", in.name, info.Contribution, id)
	}
	in.mu.Lock()
	began := time.Now()
	in.lastHook = began
	if !background(method) {
		keep := min(in.cfg.IdleTimeout, onDemandKeep)
		switch method {
		case protocol.MethodActionPreview:
			keep = in.cfg.IdleTimeout // the run the user confirms may need what it noted
		case protocol.MethodColumnsCompute:
			keep = min(keep, onDemandList)
		}
		if until := began.Add(keep); until.After(in.keepUntil) {
			in.keepUntil = until
		}
	}
	in.mu.Unlock()

	var cctx context.Context
	if info.UserWait > 0 {
		c, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		wt := newWorkTimer(info.Timeout, func() { cancel(errWorkDeadline) })
		in.mu.Lock()
		in.timers[wt] = struct{}{}
		in.mu.Unlock()
		defer func() {
			wt.stop()
			in.mu.Lock()
			delete(in.timers, wt)
			in.mu.Unlock()
		}()
		cctx = c
	} else {
		c, cancel := context.WithTimeoutCause(ctx, in.limits.Timeout(method), errWorkDeadline)
		defer cancel()
		cctx = c
	}
	err = r.conn.Call(cctx, method, params, result)
	if err == nil {
		in.mu.Lock()
		in.timeouts = 0
		in.mu.Unlock()
		return nil
	}
	if ctx.Err() == nil && errors.Is(context.Cause(cctx), errWorkDeadline) {
		if silent(r.conn.Stats().LastReceived, began) { // else it is busy, not stuck
			in.noteTimeout(r)
		}
		return protocol.Errorf(protocol.CodeTimeout, "plugin %s did not answer %s in time", in.name, method)
	}
	if ctx.Err() != nil {
		return protocol.Errorf(protocol.CodeCancelled, "%s cancelled", method)
	}
	var perr *protocol.Error
	if errors.As(err, &perr) {
		return protocol.Errorf(perr.Code, "%s", protocol.SanitizeLine(perr.Message, maxErrorRunes))
	}
	if errors.Is(err, protocol.ErrClosed) {
		return in.errUnavailable("stopped during %s", method)
	}
	return protocol.Errorf(protocol.CodeInternalError, "%s: %s", method, protocol.SanitizeLine(err.Error(), maxErrorRunes))
}

func serves(c protocol.Capabilities, contribution, id string) bool {
	var ids []string
	switch contribution {
	case "columns":
		ids = c.Columns
	case "actions":
		ids = c.Actions
	case "detailTabs":
		ids = c.DetailTabs
	case "rules":
		ids = c.Rules
	case "findingsProviders":
		ids = c.FindingsProviders
	case "problemDetectors":
		ids = c.ProblemDetectors
	case "commands":
		ids = c.Commands
	case "views":
		ids = c.Views
	case "statusSegments":
		ids = c.StatusSegments
	}
	return slices.Contains(ids, id)
}

// silent reports whether a plugin sent nothing since a call began. Both times
// may be equal: the clock of Windows advances in steps, and the answer to
// initialize comes right before the first call.
func silent(lastReceived, began time.Time) bool { return !lastReceived.After(began) }

// noteTimeout counts consecutive hook timeouts during which the plugin sent
// nothing at all; MaxConsecutiveTimeouts
// make the host kill the process (a crash).
func (in *Instance) noteTimeout(r *proc) {
	in.mu.Lock()
	in.timeouts++
	n := in.timeouts
	if n >= MaxConsecutiveTimeouts {
		in.timeouts = 0
	}
	in.mu.Unlock()
	if n >= MaxConsecutiveTimeouts {
		in.log.Warn("plugin unresponsive: killing it", "timeouts", n)
		in.logs.note(fmt.Sprintf("unresponsive (%d timeouts in a row): killed", n))
		r.p.Kill()
	}
}

// ask displays a confirmation for the plugin, pausing the work deadline of
// its in-flight runs meanwhile.
func (in *Instance) ask(ctx context.Context, ev Event) (bool, error) {
	in.mu.Lock()
	timers := make([]*workTimer, 0, len(in.timers))
	for t := range in.timers {
		timers = append(timers, t)
	}
	in.mu.Unlock()
	for _, t := range timers {
		t.pause()
	}
	defer func() {
		for _, t := range timers {
			t.resume()
		}
	}()
	ev.Plugin = in.name
	return in.shared.confirm.Ask(ctx, ev)
}

// previewCollector gathers the diffs of the dry-run writes a plugin makes
// while handling action/preview (protocol §13.1 step 3).
type previewCollector struct {
	mu     sync.Mutex
	diffs  []string
	size   int
	writes []string
}

// addPreviewDiff records a dry-run write for the preview being computed.
// A write whose diff does not fit in what the user is shown is listed but
// not covered: it will be confirmed on its own. A deletion is fully
// described by its target: the content of large objects is left out.
func (in *Instance) addPreviewDiff(target protocol.Ref, diff, fingerprint string, isDelete bool) {
	if isDelete && len(diff) > maxDeletedBytes {
		diff = fmt.Sprintf("deleted (%d lines not shown)\n", strings.Count(diff, "\n"))
	}
	in.mu.Lock()
	cols := slices.Clone(in.previews)
	in.mu.Unlock()
	for _, c := range cols {
		c.mu.Lock()
		text := "# " + target.String() + "\n" + diff
		if c.size+len(text)+1 > maxPreviewBytes {
			text = "# " + target.String() + ": too large to show here, confirmed separately\n"
		} else if fingerprint != "" {
			c.writes = append(c.writes, fingerprint)
		}
		c.size += len(text) + 1
		c.diffs = append(c.diffs, text)
		c.mu.Unlock()
	}
}

// maxPreviewBytes bounds the diffs shown in one confirmation, leaving room
// for the writes listed without their diff.
const maxPreviewBytes = protocol.MaxBlockBytes * 3 / 4

// maxDeletedBytes bounds the content shown for one deleted object.
const maxDeletedBytes = 8 << 10

// Previewed is the outcome of action/preview.
type Previewed struct {
	// Preview is what the plugin says.
	Preview protocol.Preview
	// Diffs are what Vigie computed for the plugin's dry-run writes.
	Diffs []string
	// Writes are the fingerprints of the writes shown in Diffs, to put in
	// the RunScope of the run the user confirms.
	Writes []string
}

// Preview calls action/preview and returns the plugin's preview with the
// diffs Vigie computed for the dry-run writes made meanwhile.
func (in *Instance) Preview(ctx context.Context, params protocol.ActionParams) (Previewed, error) {
	c := &previewCollector{}
	in.mu.Lock()
	in.previews = append(in.previews, c)
	in.mu.Unlock()
	defer func() {
		in.mu.Lock()
		in.previews = slices.DeleteFunc(in.previews, func(x *previewCollector) bool { return x == c })
		in.mu.Unlock()
	}()
	var p protocol.Preview
	err := in.Call(ctx, protocol.MethodActionPreview, params.Action, params, &p)
	c.mu.Lock()
	out := Previewed{Preview: p, Diffs: slices.Clone(c.diffs), Writes: slices.Clone(c.writes)}
	c.mu.Unlock()
	return out, err
}

// ContextChanged closes the watches of the previous context and, when the
// plugin asked for it, sends context/changed (protocol §11.11).
func (in *Instance) ContextChanged(sess protocol.SessionInfo) {
	in.mu.Lock()
	r := in.run
	prev := in.session
	in.session = sess
	running := in.state == StateRunning
	in.mu.Unlock()
	if r == nil || !running || prev == sess {
		return
	}
	if prev.Context != sess.Context {
		r.api.closeWatchesOf(prev.Context, protocol.NewError(protocol.CodeCancelled, "context switched"))
	}
	if !r.caps.ContextChanged {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), protocol.ShutdownGrace)
	defer cancel()
	if err := r.conn.Notify(ctx, protocol.MethodContextChanged, protocol.ContextChangedParams{Session: sess}); err != nil {
		in.log.Debug("context/changed not delivered", "err", err)
	}
}
