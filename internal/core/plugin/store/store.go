// Package store owns the on-disk plugin installation and plugins.lock
// (ARCHITECTURE.md §9.5 consent, §9.9 installation):
//
//	$XDG_DATA_HOME/vigie/plugins/<name>/<version>/   installed files
//	$XDG_DATA_HOME/vigie/plugins/<name>/state/       private storage (storage/*)
//	$XDG_CONFIG_HOME/vigie/plugins.lock              versions, hashes, grants
//
// The lock records, per plugin, the SHA-256 of the manifest and of the
// entrypoint binary at the time the user granted its permissions. A hash
// change without an official update disables the plugin until re-granted;
// an update adding permissions asks again (§9.5).
package store

import (
	"context"
	"time"

	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
)

// LockVersion is the current plugins.lock format version.
const LockVersion = 1

// Lock is the content of plugins.lock (YAML, committable in a team repo).
type Lock struct {
	Version int                  `yaml:"version"`
	Plugins map[string]LockEntry `yaml:"plugins"`
}

// LockEntry is one plugin in plugins.lock.
type LockEntry struct {
	Version        string `yaml:"version"`
	Source         string `yaml:"source"` // github.com/x/y@v1.2.0 | oci://… | dir:/abs/path
	ManifestSHA256 string `yaml:"manifestSha256"`
	BinarySHA256   string `yaml:"binarySha256,omitempty"`
	// Platform is the os/arch BinarySHA256 was computed for; empty for a
	// WebAssembly module, the same file everywhere.
	Platform string `yaml:"platform,omitempty"`
	// ReleaseSHA256 identifies the release on every platform (see
	// install.Package.Digest): it lets a lock written on one platform be
	// checked on another.
	ReleaseSHA256 string    `yaml:"releaseSha256,omitempty"`
	Granted       []string  `yaml:"granted"` // permissions the user consented to
	Enabled       bool      `yaml:"enabled"`
	Signed        bool      `yaml:"signed"`
	SignedBy      string    `yaml:"signedBy,omitempty"` // cosign certificate identity
	Dev           bool      `yaml:"dev,omitempty"`      // --dev: local dir, hot reload
	InstalledAt   time.Time `yaml:"installedAt"`
}

// Status is the result of checking an installed plugin against the lock.
type Status int

const (
	StatusOK            Status = iota // hashes match, every permission granted
	StatusNeedsGrant                  // never granted, or the manifest asks for new permissions
	StatusHashMismatch                // files changed without an official update: disabled
	StatusInvalid                     // manifest missing/invalid or incompatible with this Vigie
	StatusMissingBinary               // no entrypoint for this OS/arch
)

// Installed is one installed plugin as discovered on disk.
type Installed struct {
	Name       string
	Dir        string // version directory (working directory of the process)
	Manifest   *manifest.Manifest
	Entrypoint string // absolute path for this OS/arch ("" for wasm/command tiers if n/a)
	Lock       LockEntry
	Status     Status
	Detail     string   // human explanation of Status
	NewPerms   []string // permissions requested but not granted
}

// InstallOptions configures Install.
type InstallOptions struct {
	// Source: "github.com/owner/repo@v1.2.0", "oci://registry/repo:tag" or a local directory.
	Source string
	// Dev installs a local directory by reference (hot reload), unsigned.
	Dev bool
	// RequireSigned refuses unsigned plugins (config plugins.requireSigned).
	RequireSigned bool
	// Signer overrides the GitHub repository whose release workflow must
	// have signed the plugin ("github.com/owner/repo"). By default it is
	// derived from the source (the repository, or ghcr.io/<owner>/<repo>).
	Signer string
	// Pin, when set, is the entry of a shared plugins.lock this install must
	// reproduce: same version, same files, and a signature by the same
	// repository when the pin is signed.
	Pin *LockEntry
	// Replace allows replacing an installed version, by an older one too.
	// The plugin's state and whether it is enabled are kept.
	Replace bool
	// Consent is called with the parsed manifest and verification result
	// before anything is written; returning false aborts the install.
	Consent func(m *manifest.Manifest, v Verification) (bool, error)
}

// Verification is the outcome of signature verification.
type Verification struct {
	Signed   bool
	Identity string // expected and verified certificate identity
	Issuer   string
	Err      error // verification failure (signature present but invalid)
}

// Store manages installed plugins and plugins.lock. Implementations must be
// safe for concurrent use and write files atomically (0600 files, 0700 dirs).
type Store interface {
	// Root returns the plugins data directory.
	Root() string
	// Installed lists installed plugins with their status, sorted by name.
	Installed() ([]Installed, error)
	// Get returns one installed plugin.
	Get(name string) (Installed, error)
	// Lock returns the current lock content.
	Lock() (Lock, error)
	// Grant records consent to the plugin's current manifest permissions and
	// files (recomputes hashes).
	Grant(name string) error
	// SetEnabled enables or disables a plugin.
	SetEnabled(name string, enabled bool) error
	// Install downloads (or links), verifies, asks consent and installs.
	Install(ctx context.Context, opts InstallOptions) (Installed, error)
	// Update installs the latest (or given) version of an installed plugin,
	// asking consent again when permissions grow.
	Update(ctx context.Context, name, version string, consent func(*manifest.Manifest, Verification) (bool, error)) (Installed, error)
	// Remove uninstalls a plugin (files, state and lock entry).
	Remove(name string) error
	// StateDir returns the private storage directory of a plugin.
	StateDir(name string) string
}
