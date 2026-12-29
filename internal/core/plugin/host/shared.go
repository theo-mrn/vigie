package host

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/version"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// SharedOptions configures NewShared.
type SharedOptions struct {
	// Backend gives access to sessions, guard rails and the UI (required).
	Backend Backend
	// Actions is the action registry the internal write actions of
	// plugins are registered in; Executor is the single write path over
	// it (guard rails, audit). Without them plugin writes are refused.
	Actions  action.Registry
	Executor action.Executor
	// VigieVersion is announced in initialize (default version.Version).
	VigieVersion string
	// Limits are announced in initialize and enforced (default
	// protocol.DefaultLimits()).
	Limits *protocol.Limits
	// Exec runs k8s/exec commands (default: SPDY exec with the session's
	// credentials).
	Exec ExecFunc
	// Sigstore serves sigstore/verify (nil: the method answers Unavailable).
	Sigstore SigstoreFunc
	// Logger receives host diagnostics (default slog.Default()).
	Logger *slog.Logger
}

// Shared is what every Instance of a plugin manager shares: the backend,
// the write path, pending confirmations and run tokens. It is safe for
// concurrent use.
type Shared struct {
	backend  Backend
	actions  action.Registry
	executor action.Executor
	version  string
	limits   protocol.Limits
	exec     ExecFunc
	sigstore SigstoreFunc
	fetch    http.RoundTripper
	log      *slog.Logger

	confirm *Confirmer

	mu      sync.Mutex
	tokens  map[string]*RunScope
	pending map[string]*pendingWrite
}

// NewShared returns the shared state of a set of plugin instances.
func NewShared(opts SharedOptions) *Shared {
	s := &Shared{
		backend: opts.Backend, actions: opts.Actions, executor: opts.Executor,
		version: opts.VigieVersion, exec: opts.Exec, sigstore: opts.Sigstore, log: opts.Logger, fetch: newFetcher(),
		tokens: map[string]*RunScope{}, pending: map[string]*pendingWrite{},
	}
	if s.version == "" {
		s.version = version.Version
	}
	if opts.Limits != nil {
		s.limits = *opts.Limits
	} else {
		s.limits = protocol.DefaultLimits()
	}
	if s.exec == nil {
		s.exec = defaultExec
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	s.confirm = newConfirmer(s.emit)
	return s
}

// Limits returns the limits announced to plugins.
func (s *Shared) Limits() protocol.Limits { return s.limits }

// VigieVersion returns the version announced to plugins.
func (s *Shared) VigieVersion() string { return s.version }

// Backend returns the backend.
func (s *Shared) Backend() Backend { return s.backend }

// Respond answers a confirmation event (UI). Unknown or expired IDs are
// ignored.
func (s *Shared) Respond(id string, ok bool) { s.confirm.Respond(id, ok) }

// Notify shows a host message about a plugin (toast).
func (s *Shared) Notify(plugin, level, message string) {
	s.emit(Event{Kind: EventNotify, Plugin: plugin, Level: level, Message: protocol.SanitizeLine(message, maxErrorRunes)})
}

func (s *Shared) emit(ev Event) bool {
	if s.backend == nil {
		return false
	}
	if !s.backend.Emit(ev) {
		s.log.Warn("plugin event dropped: the UI is not keeping up", "plugin", ev.Plugin, "kind", ev.Kind)
		return false
	}
	return true
}

// RunScope is what a run token covers (protocol §13.1 step 4): the
// confirmed targets of an action run, in one context. A command's token
// covers nothing (Writes false) and only ties its writes to it in the
// audit log.
type RunScope struct {
	Plugin      string
	Action      string // action ID ("" for commands)
	Command     string // command ID ("" for actions)
	Context     string
	Targets     []protocol.Ref
	Writes      bool
	Destructive bool
	// Previewed are the fingerprints of the writes whose diff the user saw
	// before confirming (protocol.WriteFingerprint).
	Previewed []string
}

// by is the contribution recorded in the audit log for writes under this
// scope.
func (r *RunScope) by() string {
	if r.Action != "" {
		return r.Action
	}
	return r.Command
}

// covers reports whether a write is covered by the confirmation of this
// scope (protocol §13.1 step 5): it targets a confirmed object, or it is
// exactly one of the previewed writes.
func (r *RunScope) covers(plugin, contextName string, target protocol.Ref, isDelete bool, fingerprint string) bool {
	if r.Plugin != plugin || r.Context != contextName || !r.Writes || (isDelete && !r.Destructive) {
		return false
	}
	if fingerprint != "" && slices.Contains(r.Previewed, fingerprint) {
		return true
	}
	return slices.ContainsFunc(r.Targets, func(t protocol.Ref) bool {
		return t.Kind == target.Kind && t.Namespace == target.Namespace && t.Name == target.Name
	})
}

// NewRunToken creates an unguessable token for scope. Call release when
// the run returns: the token expires then.
func (s *Shared) NewRunToken(scope RunScope) (token string, release func(), err error) {
	token, err = randomToken("rt_")
	if err != nil {
		return "", nil, err
	}
	sc := scope
	sc.Targets = slices.Clone(scope.Targets)
	sc.Previewed = slices.Clone(scope.Previewed)
	s.mu.Lock()
	s.tokens[token] = &sc
	s.mu.Unlock()
	return token, func() {
		s.mu.Lock()
		delete(s.tokens, token)
		s.mu.Unlock()
	}, nil
}

// scope returns the live scope of a token sent by plugin (nil if unknown,
// expired or issued to another plugin).
func (s *Shared) scope(token, plugin string) *RunScope {
	if token == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sc := s.tokens[token]
	if sc == nil || sc.Plugin != plugin {
		return nil
	}
	return sc
}

func randomToken(prefix string) (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("random token: %w", err)
	}
	return prefix + hex.EncodeToString(b), nil
}

// Confirmer shows confirmations to the user through UI events and waits
// for the answer (RespondConfirm), at most protocol.UserDecisionTimeout.
type Confirmer struct {
	emit func(Event) bool

	mu      sync.Mutex
	pending map[string]chan bool
}

func newConfirmer(emit func(Event) bool) *Confirmer {
	return &Confirmer{emit: emit, pending: map[string]chan bool{}}
}

// errNoPrompt reports that no confirmation could be displayed.
var errNoPrompt = protocol.NewError(protocol.CodeBlocked, "no confirmation can be displayed now").
	WithData(protocol.ErrorData{Reason: "no-prompt"})

// Ask displays ev (a confirmation) and waits for the answer. It returns
// false when the user declines or does not answer in time, and an error
// when the prompt cannot be displayed or ctx ends.
func (c *Confirmer) Ask(ctx context.Context, ev Event) (bool, error) {
	id, err := randomToken("cf_")
	if err != nil {
		return false, err
	}
	ch := make(chan bool, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	ev.ID = id
	ev.Kind = EventConfirm
	ev.Deadline = time.Now().Add(protocol.UserDecisionTimeout)
	if !c.emit(ev) {
		return false, errNoPrompt
	}
	timer := time.NewTimer(protocol.UserDecisionTimeout)
	defer timer.Stop()
	select {
	case ok := <-ch:
		return ok, nil
	case <-timer.C:
		return false, nil
	case <-ctx.Done():
		return false, fmt.Errorf("confirmation: %w", ctx.Err())
	}
}

// Respond answers a pending confirmation; unknown IDs are ignored.
func (c *Confirmer) Respond(id string, ok bool) {
	c.mu.Lock()
	ch := c.pending[id]
	delete(c.pending, id)
	c.mu.Unlock()
	if ch != nil {
		ch <- ok
	}
}
