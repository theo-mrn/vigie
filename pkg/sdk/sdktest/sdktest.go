// Package sdktest runs a plugin against a fake Vigie host, in process, to
// unit-test it without Vigie or a cluster.
//
// The fake host speaks the real protocol over in-memory pipes and applies
// the same rules as Vigie: permission checks with the same grammar
// (protocol.PermissionSet), Secret masking, read-only sessions, and the
// write flow (preview, confirmation, run tokens covering the confirmed
// targets, audit). Its Kubernetes API is an in-memory object store the test
// fills; any host method can be scripted with [Host.Handle]. Every call is
// recorded for assertions.
//
//	func TestSyncColumn(t *testing.T) {
//		h := sdktest.New(t, newPlugin(), sdktest.Options{Manifest: sdktest.LoadManifest(t, "vigie-plugin.yaml")})
//		app := sdktest.MustObject(t, "applications.argoproj.io", `{"metadata":{"name":"a","uid":"u1"},"status":{"sync":{"status":"Synced"}}}`)
//		cells, err := h.ComputeColumn("argo.sync", "applications.argoproj.io", app)
//		...
//	}
package sdktest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/pkg/sdk"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// Options configure the fake host.
type Options struct {
	// Manifest, when set, is the plugin's manifest: the host checks that
	// the plugin serves what it declares, refuses hooks for undeclared
	// contributions, and takes actions' write flags from it.
	Manifest *manifest.Manifest
	// Permissions are the granted permissions. nil means the manifest's
	// permissions (all granted), or none without a manifest. Use an empty
	// non-nil slice to grant nothing despite the manifest.
	Permissions []string
	// Session is the active session (default context "test", namespace
	// "default").
	Session protocol.SessionInfo
	// Theme is sent in "initialize".
	Theme protocol.ThemeInfo
	// Limits override protocol.DefaultLimits().
	Limits *protocol.Limits
	// Settings is what the user wrote under plugins.settings.<name>: any
	// value that encodes to a JSON object.
	Settings any
	// VigieVersion is sent in "initialize" (default "0.6.0").
	VigieVersion string
	// Confirm answers every prompt (action and write confirmations,
	// ui/confirm, exec on protected contexts). nil approves everything.
	Confirm func(Prompt) bool
	// Timeout bounds every hook call (default 10s: generous, tests are not
	// about latency).
	Timeout time.Duration
}

// Prompt kinds.
const (
	PromptAction  = "action"  // confirmation before action/run or command/run
	PromptWrite   = "write"   // confirmation of a plugin write outside a covered run
	PromptConfirm = "confirm" // ui/confirm
	PromptExec    = "exec"    // k8s/exec on a protected context
)

// Prompt is a question the host asked the user.
type Prompt struct {
	Kind        string
	Title       string
	Message     string
	Method      string
	Target      *protocol.Ref
	Diff        string
	Destructive bool
	// Answer is what Options.Confirm answered.
	Answer bool
}

// Call is one host API call made by the plugin.
type Call struct {
	Method string
	Params json.RawMessage
	// Err is the error returned to the plugin, nil on success.
	Err error
}

// Notification is a toast the plugin showed.
type Notification struct {
	Level   string
	Message string
}

// Write is a write the host performed (dry runs excluded): its audit
// record.
type Write struct {
	Method string
	Target protocol.Ref
	Reason string
	Diff   string
	// Prompted is true when the user was asked; false when the write was
	// covered by a confirmed action.
	Prompted bool
	// Outcome is "applied", "deleted" or "unchanged".
	Outcome string
}

// HandlerFunc scripts a host method: it receives the raw params (already
// permission-checked) and returns the result or an error.
type HandlerFunc func(params json.RawMessage) (any, error)

// Host is a fake Vigie host running one plugin.
type Host struct {
	t        testing.TB
	opts     Options
	conn     *protocol.Conn
	perms    protocol.PermissionSet
	caps     protocol.Capabilities
	limits   protocol.Limits
	serveErr chan error
	ctx      context.Context
	cancel   context.CancelFunc

	mu            sync.Mutex
	ready         bool
	session       protocol.SessionInfo
	store         *store
	storage       map[string]json.RawMessage
	calls         []Call
	notifications []Notification
	urls          []string
	clipboard     []string
	prompts       []Prompt
	writes        []Write
	handlers      map[string]HandlerFunc
	web           http.Handler
	sigstore      func(context.Context, protocol.SigstoreVerifyParams) (protocol.SigstoreVerifyResult, error)
	watches       map[string]*watchSub
	nextWatch     int
	runs          map[string]runScope
	previewing    *dryWrites // the "action/preview" in flight, if any
	closed        bool
}

type runScope struct {
	targets     []protocol.Ref
	writes      bool
	destructive bool
	previewed   []string // fingerprints of the writes the preview showed
}

// dryWrites are the dry-run writes made during one preview.
type dryWrites struct {
	fingerprints []string
	diffs        []string
}

// New starts p against a fake host, performs the handshake and registers
// cleanup (shutdown, exit, and a check that Serve returned nil).
func New(t testing.TB, p *sdk.Plugin, opts Options) *Host {
	t.Helper()
	if opts.Session.Context == "" {
		opts.Session.Context = "test"
		if opts.Session.Namespace == "" {
			opts.Session.Namespace = "default"
		}
	}
	if opts.VigieVersion == "" {
		opts.VigieVersion = "0.6.0"
	}
	if opts.Timeout == 0 {
		opts.Timeout = 10 * time.Second
	}
	limits := protocol.DefaultLimits()
	if opts.Limits != nil {
		limits = *opts.Limits
	}
	granted := opts.Permissions
	if granted == nil && opts.Manifest != nil {
		granted = opts.Manifest.Permissions
	}
	perms, err := protocol.ParsePermissions(granted)
	if err != nil {
		t.Fatalf("sdktest: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &Host{
		t: t, opts: opts, perms: perms, limits: limits, serveErr: make(chan error, 1),
		ctx: ctx, cancel: cancel, session: opts.Session, store: newStore(),
		storage: map[string]json.RawMessage{}, handlers: map[string]HandlerFunc{},
		watches: map[string]*watchSub{}, runs: map[string]runScope{},
	}

	hostEnd, pluginEnd := pipes()
	go func() { h.serveErr <- p.ServeConn(ctx, pluginEnd) }()
	h.conn = protocol.NewConn(hostEnd, protocol.ConnOptions{
		Handler:        protocol.HandlerFunc(h.handle),
		MaxMessageSize: limits.MaxMessageBytes,
	})
	t.Cleanup(h.Close)

	var settings json.RawMessage
	if opts.Settings != nil {
		if settings, err = json.Marshal(opts.Settings); err != nil {
			t.Fatalf("sdktest: settings: %v", err)
		}
	}
	var res protocol.InitializeResult
	err = h.conn.Call(ctx, protocol.MethodInitialize, protocol.InitializeParams{
		Protocol: protocol.ProtocolVersion, SupportedProtocols: protocol.SupportedVersions(),
		VigieVersion:       opts.VigieVersion,
		Plugin:             protocol.PluginInfo{Name: p.Name(), Version: manifestVersion(opts.Manifest)},
		GrantedPermissions: perms.Strings(), Session: opts.Session, Theme: opts.Theme, Limits: limits,
		Settings: settings,
	}, &res)
	if err != nil {
		t.Fatalf("sdktest: initialize: %v", err)
	}
	if res.Plugin.Name != p.Name() {
		t.Errorf("sdktest: plugin reports name %q, want %q", res.Plugin.Name, p.Name())
	}
	h.caps = res.Capabilities
	if opts.Manifest != nil {
		if opts.Manifest.Name != p.Name() {
			t.Errorf("sdktest: manifest name %q, plugin name %q", opts.Manifest.Name, p.Name())
		}
		h.checkCapabilities(opts.Manifest)
	}
	if err := h.conn.Notify(ctx, protocol.MethodInitialized, struct{}{}); err != nil {
		t.Fatalf("sdktest: initialized: %v", err)
	}
	h.mu.Lock()
	h.ready = true
	h.mu.Unlock()
	return h
}

func manifestVersion(m *manifest.Manifest) string {
	if m == nil {
		return "0.0.0"
	}
	return m.Version
}

func (h *Host) checkCapabilities(m *manifest.Manifest) {
	effective, undeclared := m.Capabilities().Intersect(h.caps)
	for _, u := range undeclared {
		h.t.Errorf("sdktest: plugin serves %s, which the manifest does not declare", u)
	}
	declared := m.Capabilities()
	missing := func(section string, decl, served []string) {
		for _, id := range decl {
			if !slices.Contains(served, id) {
				h.t.Errorf("sdktest: manifest declares %s/%s but the plugin does not serve it", section, id)
			}
		}
	}
	missing("columns", declared.Columns, effective.Columns)
	missing("actions", declared.Actions, effective.Actions)
	missing("detailTabs", declared.DetailTabs, effective.DetailTabs)
	missing("rules", declared.Rules, effective.Rules)
	missing("findingsProviders", declared.FindingsProviders, effective.FindingsProviders)
	missing("problemDetectors", declared.ProblemDetectors, effective.ProblemDetectors)
	missing("commands", declared.Commands, effective.Commands)
	missing("views", declared.Views, effective.Views)
	missing("statusSegments", declared.StatusSegments, effective.StatusSegments)
}

// Capabilities returns what the plugin reported in "initialize".
func (h *Host) Capabilities() protocol.Capabilities { return h.caps }

// Close shuts the plugin down ("shutdown" then "exit") and fails the test
// if Serve did not return nil. It is called automatically at cleanup.
func (h *Host) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	h.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.conn.Call(ctx, protocol.MethodShutdown, nil, nil); err != nil {
		h.t.Errorf("sdktest: shutdown: %v", err)
	}
	if err := h.conn.Notify(ctx, protocol.MethodExit, nil); err != nil {
		h.t.Errorf("sdktest: exit: %v", err)
	}
	select {
	case err := <-h.serveErr:
		if err != nil {
			h.t.Errorf("sdktest: Serve returned %v", err)
		}
	case <-ctx.Done():
		h.t.Errorf("sdktest: plugin did not exit")
	}
	h.cancel()
	_ = h.conn.Close()
}

// Handle scripts a host method, replacing the fake's default behavior.
// Permission checks still apply first, exactly as in Vigie.
func (h *Host) Handle(method string, fn HandlerFunc) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.handlers[method] = fn
}

// SetHTTP makes web answer the plugin's HTTP requests (net/fetch), whatever
// their host: look at the request's Host and URL. Without it they fail as
// if the network were down. Nothing ever leaves the test.
func (h *Host) SetHTTP(web http.Handler) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.web = web
}

// SetSigstore makes verify answer "sigstore/verify". Without it the
// method fails with Unavailable, as when Vigie cannot read the trusted root.
// A test that needs real verification passes a function built with
// sigstore-go: only the test depends on it, not the plugin.
func (h *Host) SetSigstore(verify func(context.Context, protocol.SigstoreVerifyParams) (protocol.SigstoreVerifyResult, error)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sigstore = verify
}

// SetConfirm replaces the prompt answerer.
func (h *Host) SetConfirm(fn func(Prompt) bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.opts.Confirm = fn
}

// Session returns the current session.
func (h *Host) Session() protocol.SessionInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.session
}

// Calls returns every host API call made so far.
func (h *Host) Calls() []Call {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.calls)
}

// CallsTo returns the calls to one method.
func (h *Host) CallsTo(method string) []Call {
	var out []Call
	for _, c := range h.Calls() {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

// Notifications returns the toasts shown.
func (h *Host) Notifications() []Notification {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.notifications)
}

// OpenedURLs returns the URLs opened.
func (h *Host) OpenedURLs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.urls)
}

// Clipboard returns the texts written to the clipboard.
func (h *Host) Clipboard() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.clipboard)
}

// Prompts returns the prompts shown, with their answers.
func (h *Host) Prompts() []Prompt {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.prompts)
}

// Writes returns the audit records of the writes performed.
func (h *Host) Writes() []Write {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.writes)
}

// Stored returns a value of the plugin's storage.
func (h *Host) Stored(key string) (json.RawMessage, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	v, ok := h.storage[key]
	return v, ok
}

// ask records and answers a prompt.
func (h *Host) ask(p Prompt) bool {
	h.mu.Lock()
	confirm := h.opts.Confirm
	h.mu.Unlock()
	p.Answer = confirm == nil || confirm(p)
	h.mu.Lock()
	h.prompts = append(h.prompts, p)
	h.mu.Unlock()
	return p.Answer
}

func pipes() (hostEnd, pluginEnd io.ReadWriteCloser) {
	hr, pw := io.Pipe()
	pr, hw := io.Pipe()
	return duplex{r: hr, w: hw}, duplex{r: pr, w: pw}
}

type duplex struct {
	r *io.PipeReader
	w *io.PipeWriter
}

func (d duplex) Read(p []byte) (int, error)  { return d.r.Read(p) }
func (d duplex) Write(p []byte) (int, error) { return d.w.Write(p) }
func (d duplex) Close() error {
	_ = d.r.Close()
	return d.w.Close()
}

func newToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// LoadManifest loads and validates a manifest, failing the test on error.
func LoadManifest(t testing.TB, path string) *manifest.Manifest {
	t.Helper()
	m, err := manifest.Load(path)
	if err != nil {
		t.Fatalf("sdktest: %v", err)
	}
	return m
}

// MustObject builds an object from JSON, failing the test on error.
func MustObject(t testing.TB, kind, content string) sdk.Object {
	t.Helper()
	o, err := sdk.NewObject(kind, []byte(content))
	if err != nil {
		t.Fatalf("sdktest: %v", err)
	}
	return o
}

// Eventually polls cond until it holds or 2 seconds pass, for effects of
// notifications (which have no response).
func Eventually(t testing.TB, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("sdktest: condition not met within 2s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

var errHookFailed = errors.New("sdktest: invalid plugin output")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errHookFailed, fmt.Sprintf(format, args...))
}
