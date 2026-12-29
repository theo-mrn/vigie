// Package config loads, validates and watches Vigie's user configuration,
// $XDG_CONFIG_HOME/vigie/config.yaml (ARCHITECTURE.md §8).
//
// Decoding is strict: an unknown key is an error, and every problem is
// reported with its line and its key path. A missing file means defaults.
// The package has no global state and never writes to stdout or stderr.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/adrg/xdg"
)

// Accepted values of the enumerated settings.
const (
	ThemeDark         = "dark"
	ThemeLight        = "light"
	ThemeHighContrast = "high-contrast"

	IconsAuto  = "auto"
	IconsNerd  = "nerd"
	IconsASCII = "ascii"

	TrivyAuto     = "auto"
	TrivyEnabled  = "true"
	TrivyDisabled = "false"

	ModeForeground = "foreground"
	ModeBackground = "background"
	ModeOutput     = "output"
)

// Bounds enforced by validation.
const (
	MinRefreshMs = 10
	MaxRefreshMs = 5000
	// MinMetricsInterval and MaxMetricsInterval bound ui.metricsInterval.
	MinMetricsInterval = 5 * time.Second
	MaxMetricsInterval = 5 * time.Minute
	MaxBufferLines     = 1_000_000
	// MaxFileSize is the largest config file Load accepts.
	MaxFileSize = 1 << 20
)

// Config is the whole user configuration. Obtain one with Default or Load;
// treat it as immutable once loaded (hot reload produces a new value).
type Config struct {
	UI       UI                       `yaml:"ui"`
	Contexts map[string]ContextConfig `yaml:"contexts"`
	// Kubeconfig selects the kubeconfig files besides the main one.
	Kubeconfig Kubeconfig  `yaml:"kubeconfig"`
	Cache      Cache       `yaml:"cache"`
	Logs       Logs        `yaml:"logs"`
	Debug      DebugConfig `yaml:"debug"`
	Security   Security    `yaml:"security"`
	// Keys maps an action name ("delete") to the keys bound to it.
	Keys map[string][]string `yaml:"keys"`
	// Aliases maps a palette alias ("dp") to a kind ("deployments").
	Aliases map[string]string `yaml:"aliases"`
	Plugins Plugins           `yaml:"plugins"`
}

// UI holds display settings.
type UI struct {
	// Theme is dark, light, high-contrast, or the path of a theme file.
	// After Load, a file path is absolute (relative paths are resolved
	// against the config file's directory, "~/" against the home directory).
	Theme string `yaml:"theme"`
	// Icons is auto, nerd or ascii.
	Icons     string `yaml:"icons"`
	RefreshMs int    `yaml:"refreshMs"`
	Wide      bool   `yaml:"wide"`
	// MetricsInterval is how often metrics-server is polled while CPU/MEM
	// columns or metrics are displayed (read at startup).
	MetricsInterval time.Duration `yaml:"metricsInterval"`
	// PinnedContexts lists up to 5 contexts watched live by the Watchdog.
	PinnedContexts []string `yaml:"pinnedContexts"`
}

// IsBuiltinTheme reports whether Theme names a theme shipped with Vigie
// rather than a theme file.
func (u UI) IsBuiltinTheme() bool { return isBuiltinTheme(u.Theme) }

// Refresh returns RefreshMs as a duration.
func (u UI) Refresh() time.Duration { return time.Duration(u.RefreshMs) * time.Millisecond }

// PortForwardEntry describes one tunnel inside a context port-forward profile.
// RemotePort is stored as a string so both numeric ports (8080) and named
// container/service ports ("http") are accepted in YAML.
type PortForwardEntry struct {
	Namespace  string `yaml:"namespace"`
	Kind       string `yaml:"kind"` // service | svc | pod | po (default: service)
	Name       string `yaml:"name"`
	LocalPort  int    `yaml:"localPort"`
	RemotePort string `yaml:"remotePort"`
}

// ContextConfig is the policy attached to a kubeconfig context name or to a
// glob pattern ("kind-*"). Nil booleans are unset, so that a more specific
// entry can override a broader one in either direction.
type ContextConfig struct {
	Protected           *bool                         `yaml:"protected"`
	ReadOnly            *bool                         `yaml:"readonly"`
	Labels              map[string]string             `yaml:"labels"`
	PortForwardProfiles map[string][]PortForwardEntry `yaml:"portForwardProfiles"`
}

// Kubeconfig configures the discovery of kubeconfig files besides the main
// one ($KUBECONFIG or ~/.kube/config), read at startup. Each discovered file
// is kept apart (its contexts never share users or clusters with another
// file); a context whose name is taken is listed as "<name>@<file>".
type Kubeconfig struct {
	// Discover turns the discovery on (default true). With $KUBECONFIG set
	// and no Paths, nothing is discovered: the user chose the files.
	Discover bool `yaml:"discover"`
	// Paths are glob patterns of kubeconfig files ("~/" is the home
	// directory). Empty means the usual ~/.kube layouts
	// (cluster.DefaultKubeconfigGlobs). Set, they apply even with $KUBECONFIG.
	Paths []string `yaml:"paths"`
}

// DiscoverGlobs returns the discovery patterns for cluster.LoadOptions:
// an empty slice (off), nil (the defaults) or the configured paths.
func (k Kubeconfig) DiscoverGlobs() []string {
	switch {
	case !k.Discover:
		return []string{}
	case len(k.Paths) > 0:
		return k.Paths
	}
	return nil
}

// Cache holds the informer cache lifetimes (ARCHITECTURE.md §5.3).
type Cache struct {
	IdleTTL        time.Duration `yaml:"idleTTL"`
	SessionIdleTTL time.Duration `yaml:"sessionIdleTTL"`
}

// Logs holds log viewer settings.
type Logs struct {
	BufferLines int `yaml:"bufferLines"`
}

// DebugConfig configures ephemeral and node debug actions.
type DebugConfig struct {
	DefaultImage  string `yaml:"defaultImage"`
	NodeImage     string `yaml:"nodeImage"`
	TargetProfile string `yaml:"targetProfile"`
	NodeNamespace string `yaml:"nodeNamespace"`
}

// Security holds the security layer settings (ARCHITECTURE.md §7).
type Security struct {
	AllowedRegistries []string `yaml:"allowedRegistries"`
	// ExcludeNamespaces are skipped by the posture rules (e.g. kube-system).
	ExcludeNamespaces []string `yaml:"excludeNamespaces"`
	// DisabledRules lists rule IDs to turn off ("VIG-POD-009").
	DisabledRules []string `yaml:"disabledRules"`
	// CustomRules declares team posture rules written in CEL.
	CustomRules []CustomRule `yaml:"customRules"`
	// RuleFiles lists YAML files, directories or globs containing CustomRule specs.
	RuleFiles []string `yaml:"ruleFiles"`
	Trivy     Trivy    `yaml:"trivy"`
}

// CustomRule declares a user-defined posture rule written in CEL (same
// semantics as Kubernetes ValidatingAdmissionPolicy: true passes, false fails).
type CustomRule struct {
	ID         string   `yaml:"id"`
	Title      string   `yaml:"title"`
	Severity   string   `yaml:"severity"`
	Kinds      []string `yaml:"kinds"`
	Expression string   `yaml:"expression"`
	Message    string   `yaml:"message"`
	Fix        string   `yaml:"fix"`
}

// Trivy configures the image scanner integration.
type Trivy struct {
	// Enabled is auto (use trivy when found in PATH), true or false.
	Enabled  string        `yaml:"enabled"`
	CacheTTL time.Duration `yaml:"cacheTTL"`
}

// Plugins holds the plugin settings (ARCHITECTURE.md §9).
type Plugins struct {
	// RequireSigned refuses unsigned T2/T3 plugins.
	RequireSigned bool `yaml:"requireSigned"`
	// Commands are the T1 command plugins (§9.8).
	Commands []CommandPlugin `yaml:"commands"`
	// Disabled lists installed plugins that must not be loaded.
	Disabled []string `yaml:"disabled"`
	// Settings are the plugins' own settings, by plugin name. Vigie only
	// passes them on: each plugin documents and checks its own.
	Settings map[string]map[string]any `yaml:"settings"`
	// Index is the team's plugin index `vigie plugin search` reads instead
	// of GitHub: an https:// URL or a file (relative to the config file).
	Index string `yaml:"index"`
}

// SettingsJSON returns Settings as what plugins receive: a JSON object each.
func (p Plugins) SettingsJSON() map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(p.Settings))
	for name, s := range p.Settings {
		if raw, err := json.Marshal(s); err == nil && len(s) > 0 { // validated: it encodes
			out[name] = raw
		}
	}
	return out
}

// CommandPlugin is a T1 plugin: an external command run on the selection,
// declared directly in config.yaml (ARCHITECTURE.md §9.8). Args are
// text/template strings rendered with TemplateData and passed as an argv
// array, never through a shell.
type CommandPlugin struct {
	ID    string `yaml:"id"`
	Title string `yaml:"title"`
	// AppliesTo lists kinds (IDs or aliases such as "pods"); "*" means all.
	AppliesTo []string `yaml:"appliesTo"`
	Key       string   `yaml:"key"`
	Command   string   `yaml:"command"`
	Args      []string `yaml:"args"`
	// Mode is foreground (suspend the TUI), background or output (panel).
	// Empty means foreground.
	Mode        string `yaml:"mode"`
	Confirm     bool   `yaml:"confirm"`
	Destructive bool   `yaml:"destructive"`
}

// EffectiveMode returns Mode, or foreground when it is empty.
func (c CommandPlugin) EffectiveMode() string {
	if c.Mode == "" {
		return ModeForeground
	}
	return c.Mode
}

// Audited reports whether running the command goes through the audit log
// (§9.8: when confirm is true or the command is destructive).
func (c CommandPlugin) Audited() bool { return c.Confirm || c.Destructive }

// Default returns the built-in configuration.
func Default() *Config {
	return &Config{
		UI: UI{
			Theme:           ThemeDark,
			Icons:           IconsAuto,
			RefreshMs:       100,
			MetricsInterval: 15 * time.Second,
		},
		Contexts:   map[string]ContextConfig{},
		Kubeconfig: Kubeconfig{Discover: true},
		Cache: Cache{
			IdleTTL:        5 * time.Minute,
			SessionIdleTTL: 30 * time.Minute,
		},
		Logs: Logs{BufferLines: 10000},
		Debug: DebugConfig{
			DefaultImage:  "nicolaka/netshoot:latest",
			NodeImage:     "",
			TargetProfile: "general",
			NodeNamespace: "default",
		},
		Security: Security{
			Trivy: Trivy{Enabled: TrivyAuto, CacheTTL: 24 * time.Hour},
		},
		Keys:    map[string][]string{},
		Aliases: map[string]string{},
		Plugins: Plugins{Settings: map[string]map[string]any{}},
	}
}

// Path returns the default location of the config file,
// $XDG_CONFIG_HOME/vigie/config.yaml (as resolved by github.com/adrg/xdg).
func Path() string { return filepath.Join(xdg.ConfigHome, "vigie", "config.yaml") }

// Load reads, decodes and validates the config file at path ("" = Path()).
// A missing file yields Default(). Settings absent from the file keep their
// default value. Problems are returned together as an ErrorList.
func Load(path string) (*Config, error) {
	if path == "" {
		path = Path()
	}
	data, err := readFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Default(), nil
	}
	if err != nil {
		return nil, err
	}
	return parseConfig(data, path)
}

// Parse decodes and validates config data. name is used in error messages
// and relative theme paths are resolved against its directory.
func Parse(data []byte, name string) (*Config, error) { return parseConfig(data, name) }

func parseConfig(data []byte, name string) (*Config, error) {
	cfg := Default()
	d := &decoder{file: name, pos: map[string]position{}}
	d.decodeDocument(data, cfg)
	if len(d.errs) > 0 {
		return nil, d.errs.sorted()
	}
	if errs := validate(cfg, name, d.pos); len(errs) > 0 {
		return nil, errs.sorted()
	}
	return cfg, nil
}

func readFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open config: %w", err)
	}
	defer f.Close()
	var buf bytes.Buffer
	n, err := io.Copy(&buf, io.LimitReader(f, MaxFileSize+1))
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	if n > MaxFileSize {
		return nil, fmt.Errorf("config %s: file larger than %d bytes", path, MaxFileSize)
	}
	return buf.Bytes(), nil
}
