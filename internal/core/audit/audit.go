// Package audit records every write performed through Vigie in a local,
// append-only JSONL log, $XDG_STATE_HOME/vigie/audit.log (ARCHITECTURE.md
// §7.5). One line per entry; secret values never reach the log.
package audit

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/adrg/xdg"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Result is the outcome of an audited action.
type Result string

// Possible results.
const (
	ResultOK        Result = "ok"
	ResultError     Result = "error"
	ResultBlocked   Result = "blocked"   // refused by guard rails or validation
	ResultCancelled Result = "cancelled" // context cancelled while running
)

// Phase tells the main run of an action from its continuation
// (Result.Then, called after a terminal command such as $EDITOR or a shell).
type Phase string

// Possible phases.
const (
	PhaseRun  Phase = ""     // the action's Run
	PhaseThen Phase = "then" // the continuation called after a terminal command
)

// Entry is one audit record. Time is written in UTC (RFC 3339, nanoseconds).
type Entry struct {
	Time     time.Time      `json:"time"`
	OSUser   string         `json:"osUser,omitempty"`
	K8sUser  string         `json:"k8sUser,omitempty"`
	Context  string         `json:"context"`
	Cluster  string         `json:"cluster,omitempty"`
	ActionID string         `json:"actionID"`
	Title    string         `json:"title,omitempty"`
	Source   contrib.Source `json:"source"` // "builtin" or "plugin:<name>"
	Phase    Phase          `json:"phase,omitempty"`
	Targets  []resource.Ref `json:"targets"`
	// Params are the action inputs, with secret-looking names redacted.
	Params     map[string]string `json:"params,omitempty"`
	Result     Result            `json:"result"`
	Error      string            `json:"error,omitempty"`
	DurationMS int64             `json:"durationMs"`
	Version    string            `json:"version,omitempty"`
}

// Logger records audit entries. Implementations must be safe for
// concurrent use and must redact parameters (see RedactParams).
type Logger interface {
	Record(ctx context.Context, e Entry) error
}

// Reader reads back the most recent entries, newest first, for the in-app
// audit view.
type Reader interface {
	Recent(n int) ([]Entry, error)
}

// DefaultPath returns $XDG_STATE_HOME/vigie/audit.log.
func DefaultPath() string { return filepath.Join(xdg.StateHome, "vigie", "audit.log") }

// Redacted replaces the value of a parameter whose name looks secret.
const Redacted = "[REDACTED]"

// secretExact are parameter names redacted when they match exactly
// (case-insensitively); secretParts when they contain the fragment.
var (
	secretExact = []string{"value", "data", "stringdata", "key", "cert", "auth", "literal", "content", "env"}
	secretParts = []string{"password", "passwd", "secret", "token", "credential", "apikey", "api-key", "api_key",
		"privatekey", "private-key", "private_key", "passphrase", "bearer", "cookie", "session"}
)

// IsSecretParam reports whether a parameter name is on the built-in
// denylist (value, data, password, token, secret, …).
func IsSecretParam(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	for _, s := range secretExact {
		if n == s {
			return true
		}
	}
	for _, s := range secretParts {
		if strings.Contains(n, s) {
			return true
		}
	}
	return false
}

// RedactParams returns a copy of params where the value of every parameter
// matched by IsSecretParam or by extra (optional) is replaced by Redacted.
func RedactParams(params map[string]string, extra func(name string) bool) map[string]string {
	if len(params) == 0 {
		return nil
	}
	out := make(map[string]string, len(params))
	for k, v := range params {
		if IsSecretParam(k) || (extra != nil && extra(k)) {
			v = Redacted
		}
		out[k] = v
	}
	return out
}

// Log is a Logger that can also read its entries back.
type Log interface {
	Logger
	Reader
}

// Nop returns a Log that discards everything and reads back nothing.
func Nop() Log { return nop{} }

type nop struct{}

func (nop) Record(context.Context, Entry) error { return nil }
func (nop) Recent(int) ([]Entry, error)         { return nil, nil }
