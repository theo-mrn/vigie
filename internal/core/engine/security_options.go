package engine

import (
	"errors"
	"path/filepath"
	"time"

	"github.com/adrg/xdg"

	"github.com/theo-mrn/vigie/internal/core/security/celrule"
	"github.com/theo-mrn/vigie/internal/core/security/images"
)

// Security errors.
var (
	// ErrRBACNotSynced is returned by WhoCan and SubjectPermissions while the
	// RBAC objects (roles, bindings) are still loading.
	ErrRBACNotSynced = errors.New("RBAC data is still loading")
	// ErrRBACForbidden is returned by WhoCan and SubjectPermissions when the
	// current user may not list roles and bindings cluster-wide.
	ErrRBACForbidden = errors.New("not allowed to list RBAC objects (roles, clusterroles, rolebindings, clusterrolebindings)")
	// ErrNoScanner is returned by ScanImages when neither the Trivy Operator
	// nor the trivy CLI is available.
	ErrNoScanner = errors.New("no image scanner available")
)

// Security defaults.
const (
	// DefaultRBACDebounce delays the rebuild of the RBAC analysis after a
	// change of roles or bindings (bursts are coalesced).
	DefaultRBACDebounce = 500 * time.Millisecond
	// DefaultSecurityWorkers is the number of background goroutines
	// evaluating the SEC column. Posture rules share a one-object memo, so
	// one worker is usually the fastest.
	DefaultSecurityWorkers = 1
)

// SecurityOptions configures the security layer (ARCHITECTURE.md §7).
// Zero values mean defaults.
type SecurityOptions struct {
	// AllowedRegistries lists the image prefixes allowed in the cluster
	// (rule VIG-IMG-003, disabled when empty).
	AllowedRegistries []string
	// ExcludeNamespaces lists namespaces whose objects are never checked by
	// the posture rules (e.g. "kube-system").
	ExcludeNamespaces []string
	// DisabledRules lists posture rule IDs to leave out ("VIG-POD-019").
	DisabledRules []string
	// CustomRules declares team posture rules written in CEL.
	CustomRules []celrule.RuleSpec
	// RuleFiles lists YAML files, directories or globs containing custom CEL rules.
	RuleFiles []string
	// Trivy configures the image scanner.
	Trivy TrivyOptions

	// RBACDebounce delays the RBAC analysis rebuild after a change (default 500ms).
	RBACDebounce time.Duration
	// Workers bounds the background evaluations of the SEC column (default 1).
	Workers int
}

// TrivyOptions configures the trivy CLI integration (§7.3). It is ignored
// when the Trivy Operator is installed: its reports are read instead.
type TrivyOptions struct {
	// Enabled is "auto" (default: use trivy when found in PATH), "true" or "false".
	Enabled string
	// CacheTTL is how long a scan result is reused (default 24h).
	CacheTTL time.Duration
	// CacheDir holds results cached by digest (default $XDG_CACHE_HOME/vigie/trivy).
	CacheDir string
	// Binary is an explicit trivy path ("" = look "trivy" up in PATH).
	Binary string
	// Timeout bounds one image scan (default 5m).
	Timeout time.Duration
	// Concurrency bounds parallel scans (default and maximum 2).
	Concurrency int
}

func (o *SecurityOptions) withDefaults() {
	if o.RBACDebounce <= 0 {
		o.RBACDebounce = DefaultRBACDebounce
	}
	if o.Workers <= 0 {
		o.Workers = DefaultSecurityWorkers
	}
	if o.Trivy.Enabled == "" {
		o.Trivy.Enabled = images.TrivyAuto
	}
	if o.Trivy.CacheDir == "" {
		o.Trivy.CacheDir = filepath.Join(xdg.CacheHome, "vigie", "trivy")
	}
}

func (o *SecurityOptions) cliOptions(now func() time.Time) images.CLIOptions {
	return images.CLIOptions{
		Enabled: o.Trivy.Enabled, Binary: o.Trivy.Binary, CacheDir: o.Trivy.CacheDir, CacheTTL: o.Trivy.CacheTTL,
		Timeout: o.Trivy.Timeout, Concurrency: o.Trivy.Concurrency, Now: now,
	}
}
