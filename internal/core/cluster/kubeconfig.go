package cluster

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// ErrNoContext is returned when the kubeconfig defines no usable context.
var ErrNoContext = errors.New("no kubeconfig context")

// DefaultKubeconfigGlobs are the files searched for more kubeconfigs when
// the config does not list its own (config.yaml kubeconfig.paths): the
// usual one-file-per-cluster layouts of ~/.kube. Backups such as
// "config.backup-2026" or "config.bak" match none of them.
var DefaultKubeconfigGlobs = []string{
	"~/.kube/*config",
	"~/.kube/*.yaml",
	"~/.kube/*.yml",
	"~/.kube/*.kubeconfig",
	"~/.kube/configs/*",
	"~/.kube/config.d/*",
}

// maxKubeconfigSize skips files too large to be a kubeconfig (logs, dumps)
// found by the discovery globs.
const maxKubeconfigSize = 4 << 20

// LoadOptions selects the kubeconfig and the initial context, like kubectl's
// --kubeconfig, --context and --namespace flags.
type LoadOptions struct {
	// Kubeconfig is an explicit kubeconfig path. "" honors $KUBECONFIG
	// (several paths merged, as kubectl does) then ~/.kube/config.
	Kubeconfig string
	// Discover are glob patterns of more kubeconfig files ("~/" is the home
	// directory). nil means DefaultKubeconfigGlobs, unless $KUBECONFIG is
	// set (the user chose the files, as with kubectl); an empty slice turns
	// discovery off. Ignored with an explicit Kubeconfig. Each file found is
	// kept apart: it is never merged with the others, so two files that both
	// name their user "default" (k3s) cannot mix credentials.
	Discover []string
	// Context overrides the current-context of the kubeconfig.
	Context string
	// Namespace overrides the default namespace of the initial context.
	// Other contexts keep their own namespace when switched to.
	Namespace string
}

// Endpoint is everything needed to connect to one context.
type Endpoint struct {
	Context   string
	Cluster   string
	User      string
	Namespace string // effective default namespace ("default" if unset)
	Server    string
	// REST is the client configuration, already tuned (user agent, QPS…).
	REST *rest.Config
}

// Kubeconfig loads kubeconfig files with clientcmd. The files are re-read on
// every call so contexts (and discovered files) added while Vigie runs show
// up.
//
// The main kubeconfig ($KUBECONFIG, several files merged as kubectl does,
// else ~/.kube/config) gives the current-context. Discovered files add
// their contexts; a context whose name is already taken is listed as
// "<name>@<file>" (e.g. "default@wl-config").
type Kubeconfig struct {
	opts LoadOptions
}

// NewKubeconfig returns a loader for the given options.
func NewKubeconfig(opts LoadOptions) *Kubeconfig { return &Kubeconfig{opts: opts} }

func (k *Kubeconfig) rules() *clientcmd.ClientConfigLoadingRules {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	// Vigie only reads kubeconfigs: never let clientcmd copy legacy files
	// into the home it fixed at process start (on Windows it migrates
	// $HOME/.kube/config to %USERPROFILE%).
	rules.MigrationRules = nil
	if k.opts.Kubeconfig != "" {
		rules.ExplicitPath = k.opts.Kubeconfig
	}
	if os.Getenv(clientcmd.RecommendedConfigPathEnvVar) == "" {
		// clientcmd fixes ~/.kube/config when the process starts; resolve
		// it now so the main file and the discovered ones share one home.
		rules.Precedence = []string{expandHome("~/.kube/config")}
	}
	return rules
}

// kubeSource is one loaded kubeconfig: the main (merged) one, or a
// discovered file.
type kubeSource struct {
	// path is the file ("" for the main kubeconfig, which may be several).
	path  string
	cfg   *clientcmdapi.Config
	rules *clientcmd.ClientConfigLoadingRules
}

// contextRef locates a listed context in its source.
type contextRef struct {
	src  *kubeSource
	name string // the context's name in its own file
}

// kubeView is the result of one load: every listed context by its Vigie
// name, and the current one.
type kubeView struct {
	main     *kubeSource
	contexts map[string]contextRef
	current  string // "" when none (initialContext reports it)
}

// Load reads and merges the main kubeconfig files (discovered files are
// kept apart; see Contexts and Endpoint).
func (k *Kubeconfig) Load() (*clientcmdapi.Config, error) {
	v, err := k.load()
	if err != nil {
		return nil, err
	}
	return v.main.cfg, nil
}

// load reads the main kubeconfig and the discovered files.
func (k *Kubeconfig) load() (*kubeView, error) {
	rules := k.rules()
	cfg, err := rules.Load()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}
	v := &kubeView{
		main:     &kubeSource{cfg: cfg, rules: rules},
		contexts: map[string]contextRef{},
		current:  cfg.CurrentContext,
	}
	for name, c := range cfg.Contexts {
		if c != nil {
			v.contexts[name] = contextRef{src: v.main, name: name}
		}
	}
	globs := k.opts.Discover
	if globs == nil && os.Getenv(clientcmd.RecommendedConfigPathEnvVar) == "" {
		globs = DefaultKubeconfigGlobs
	}
	if k.opts.Kubeconfig != "" || len(globs) == 0 {
		return v, nil
	}
	seen := map[string]bool{}
	for _, p := range rules.GetLoadingPrecedence() {
		seen[canonicalPath(p)] = true
	}
	for _, path := range discoverFiles(globs, seen) {
		src, ok := loadDiscovered(path)
		if !ok {
			continue
		}
		for _, name := range sortedContextNames(src.cfg) {
			listed := name
			if _, taken := v.contexts[listed]; taken {
				listed = name + "@" + filepath.Base(path)
			}
			if _, taken := v.contexts[listed]; taken {
				continue // same name in two files with the same base name
			}
			v.contexts[listed] = contextRef{src: src, name: name}
			if v.current == "" && name == src.cfg.CurrentContext && len(cfg.Contexts) == 0 {
				// No main kubeconfig: the first file's current-context.
				v.current = listed
			}
		}
	}
	return v, nil
}

// discoverFiles expands the discovery globs into regular files, sorted and
// without the files of the main kubeconfig (seen, canonical paths).
func discoverFiles(globs []string, seen map[string]bool) []string {
	var out []string
	for _, g := range globs {
		matches, err := filepath.Glob(expandHome(g))
		if err != nil {
			slog.Debug("bad kubeconfig glob", "glob", g, "err", err)
			continue
		}
		sort.Strings(matches)
		for _, m := range matches {
			if strings.HasPrefix(filepath.Base(m), ".") {
				continue
			}
			c := canonicalPath(m)
			if seen[c] {
				continue
			}
			fi, err := os.Stat(m)
			if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxKubeconfigSize {
				continue
			}
			seen[c] = true
			out = append(out, m)
		}
	}
	return out
}

// loadDiscovered loads one discovered file on its own. Files that are not
// kubeconfigs, or define no context, are skipped.
func loadDiscovered(path string) (*kubeSource, bool) {
	rules := &clientcmd.ClientConfigLoadingRules{ExplicitPath: path}
	cfg, err := rules.Load()
	if err != nil {
		slog.Debug("skipping kubeconfig candidate", "path", path, "err", err)
		return nil, false
	}
	if len(cfg.Contexts) == 0 {
		return nil, false
	}
	return &kubeSource{path: path, cfg: cfg, rules: rules}, true
}

func sortedContextNames(cfg *clientcmdapi.Config) []string {
	names := make([]string, 0, len(cfg.Contexts))
	for n, c := range cfg.Contexts {
		if c != nil {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names
}

// expandHome replaces a leading "~/" with the home directory.
func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

// canonicalPath is an absolute path with symlinks resolved, for comparing
// files (the path itself when it cannot be resolved).
func canonicalPath(p string) string {
	p = expandHome(p)
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// InitialContext is the context to open at startup: the --context override,
// else the kubeconfig current-context, else the only context if there is one.
func (k *Kubeconfig) InitialContext() (string, error) {
	v, err := k.load()
	if err != nil {
		return "", err
	}
	return v.initialContext(k.opts.Context)
}

func (v *kubeView) initialContext(override string) (string, error) {
	name := override
	if name == "" {
		name = v.current
	}
	if name == "" && len(v.contexts) == 1 {
		for n := range v.contexts {
			name = n
		}
	}
	if name == "" {
		return "", fmt.Errorf("%w: no current-context set, use --context", ErrNoContext)
	}
	if _, ok := v.contexts[name]; !ok {
		return "", fmt.Errorf("%w: context %q not found in kubeconfig", ErrNoContext, name)
	}
	return name, nil
}

// Contexts lists the kubeconfig contexts sorted by name. Current marks the
// initial context (the --context override, or the current-context).
func (k *Kubeconfig) Contexts() ([]ContextInfo, error) {
	v, err := k.load()
	if err != nil {
		return nil, err
	}
	current, _ := v.initialContext(k.opts.Context)
	out := make([]ContextInfo, 0, len(v.contexts))
	for name, ref := range v.contexts {
		c := ref.src.cfg.Contexts[ref.name]
		ns := c.Namespace
		if name == current && k.opts.Namespace != "" {
			ns = k.opts.Namespace
		}
		out = append(out, ContextInfo{
			Name: name, Cluster: c.Cluster, User: c.AuthInfo, Namespace: ns, Current: name == current,
			Source: ref.src.path,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Endpoint resolves a context into a ready-to-use REST configuration. A
// context of a discovered file is resolved from that file alone.
func (k *Kubeconfig) Endpoint(name string) (Endpoint, error) {
	v, err := k.load()
	if err != nil {
		return Endpoint{}, err
	}
	ref, ok := v.contexts[name]
	if !ok {
		return Endpoint{}, fmt.Errorf("%w: context %q not found in kubeconfig", ErrNoContext, name)
	}
	kctx := ref.src.cfg.Contexts[ref.name]
	overrides := &clientcmd.ConfigOverrides{CurrentContext: ref.name}
	if current, _ := v.initialContext(k.opts.Context); current == name && k.opts.Namespace != "" {
		overrides.Context.Namespace = k.opts.Namespace
	}
	cc := clientcmd.NewNonInteractiveClientConfig(*ref.src.cfg, ref.name, overrides, ref.src.rules)
	restCfg, err := cc.ClientConfig()
	if err != nil {
		return Endpoint{}, fmt.Errorf("client config for context %q: %w", name, err)
	}
	ns, _, err := cc.Namespace()
	if err != nil || ns == "" {
		ns = "default"
	}
	tune(restCfg)
	return Endpoint{
		Context: name, Cluster: kctx.Cluster, User: kctx.AuthInfo, Namespace: ns,
		Server: restCfg.Host, REST: restCfg,
	}, nil
}
