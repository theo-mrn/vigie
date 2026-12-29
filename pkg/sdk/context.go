package sdk

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
)

// Context is the context of a hook call. It is cancelled when Vigie
// cancels the request (user navigated away, context switch, shutdown) or
// when the method's deadline expires: long work must watch ctx.Done().
//
// Pass it (or a context derived from it) to the host API: calls then target
// the hook's Kubernetes context and, inside an action run, are attributed to
// that run.
type Context interface {
	context.Context
	// Host returns the host API.
	Host() *Host
	// KubeContext returns the kubeconfig context the hook is about.
	KubeContext() string
	// Session returns the active session as last reported by Vigie.
	Session() Session
	// Settings decodes what the user wrote under plugins.settings.<name> in
	// config.yaml into v, which keeps its values for what is absent. Unknown
	// names are an error: return it from the hook, the user reads it.
	Settings(v any) error
	// Logger returns a logger annotated with the method being served.
	Logger() *slog.Logger
}

type ctxKey struct{}

// callScope is what host calls inherit from the hook that triggered them.
type callScope struct {
	kubeContext string
	runToken    string
}

type hookContext struct {
	context.Context
	p     *Plugin
	scope callScope
	log   *slog.Logger
}

func (c *hookContext) Host() *Host          { return c.p.host }
func (c *hookContext) KubeContext() string  { return c.scope.kubeContext }
func (c *hookContext) Logger() *slog.Logger { return c.log }
func (c *hookContext) Session() Session {
	if st := c.p.currentState(); st != nil {
		return st.sessionInfo()
	}
	return Session{}
}

func (c *hookContext) Settings(v any) error {
	st := c.p.currentState()
	if st == nil {
		return nil
	}
	raw := st.settings()
	if len(raw) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("plugins.settings.%s in config.yaml: %s", c.p.name, strings.TrimPrefix(err.Error(), "json: "))
	}
	return nil
}

func (p *Plugin) newContext(parent context.Context, method, kubeContext, runToken string) Context {
	scope := callScope{kubeContext: kubeContext, runToken: runToken}
	return &hookContext{
		Context: context.WithValue(parent, ctxKey{}, scope),
		p:       p,
		scope:   scope,
		log:     p.log.With("method", method),
	}
}

func scopeFrom(ctx context.Context) callScope {
	s, _ := ctx.Value(ctxKey{}).(callScope)
	return s
}

// defaultLogger writes JSON lines to stderr, which Vigie collects into its
// log file with the plugin's name. VIGIE_PLUGIN_LOG_LEVEL selects the level
// (debug, info, warn, error; default info).
func defaultLogger() *slog.Logger {
	level := slog.LevelInfo
	switch strings.ToLower(os.Getenv("VIGIE_PLUGIN_LOG_LEVEL")) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
}

func sortedKeys[V any](m map[string]V) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
