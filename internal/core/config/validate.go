package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/theo-mrn/vigie/internal/core/security/celrule"
)

type validator struct {
	file string
	pos  map[string]position
	errs ErrorList
}

// add records a problem on key; its position is the first of locate (or of
// key itself) found in the file.
func (v *validator) add(key, msg string, locate ...string) {
	e := &Error{File: v.file, Key: key, Msg: msg}
	for _, k := range append([]string{key}, locate...) {
		if p, ok := v.pos[k]; ok {
			e.Line, e.Column = p.line, p.col
			break
		}
	}
	v.errs = append(v.errs, e)
}

func validate(cfg *Config, file string, pos map[string]position) ErrorList {
	v := &validator{file: file, pos: pos}
	v.ui(&cfg.UI)
	v.contexts(cfg.Contexts)
	for i, g := range cfg.Kubeconfig.Paths {
		if _, err := filepath.Match(g, ""); err != nil || strings.TrimSpace(g) == "" {
			v.add(joinIndex("kubeconfig.paths", i), fmt.Sprintf("invalid glob pattern %q", g))
		}
	}
	v.nonNegative("cache.idleTTL", cfg.Cache.IdleTTL)
	v.nonNegative("cache.sessionIdleTTL", cfg.Cache.SessionIdleTTL)
	if n := cfg.Logs.BufferLines; n < 1 || n > MaxBufferLines {
		v.add("logs.bufferLines", fmt.Sprintf("must be between 1 and %d, got %d", MaxBufferLines, n))
	}
	v.debug(&cfg.Debug)
	v.security(&cfg.Security)
	v.keys(cfg.Keys)
	v.aliases(cfg.Aliases)
	v.plugins(&cfg.Plugins)
	return v.errs
}

func isBuiltinTheme(s string) bool {
	return s == ThemeDark || s == ThemeLight || s == ThemeHighContrast
}

func (v *validator) ui(u *UI) {
	v.theme(u)
	if !oneOf(u.Icons, IconsAuto, IconsNerd, IconsASCII) {
		v.add("ui.icons", fmt.Sprintf("must be auto, nerd or ascii, got %q", u.Icons))
	}
	if u.RefreshMs < MinRefreshMs || u.RefreshMs > MaxRefreshMs {
		v.add("ui.refreshMs", fmt.Sprintf("must be between %d and %d, got %d", MinRefreshMs, MaxRefreshMs, u.RefreshMs))
	}
	if u.MetricsInterval < MinMetricsInterval || u.MetricsInterval > MaxMetricsInterval {
		v.add("ui.metricsInterval", fmt.Sprintf("must be between %s and %s, got %s", MinMetricsInterval, MaxMetricsInterval, u.MetricsInterval))
	}
	if len(u.PinnedContexts) > 5 {
		v.add("ui.pinnedContexts", fmt.Sprintf("at most 5 pinned contexts are allowed, got %d", len(u.PinnedContexts)))
	}
	seenPin := map[string]bool{}
	for i, c := range u.PinnedContexts {
		name := strings.TrimSpace(c)
		switch {
		case name == "":
			v.add(joinIndex("ui.pinnedContexts", i), "context name must not be empty")
		case seenPin[name]:
			v.add(joinIndex("ui.pinnedContexts", i), fmt.Sprintf("duplicate pinned context %q", name))
		default:
			seenPin[name] = true
		}
	}
}

// theme accepts a built-in name or an existing file, which it makes absolute.
func (v *validator) theme(u *UI) {
	if isBuiltinTheme(u.Theme) {
		return
	}
	if strings.TrimSpace(u.Theme) == "" {
		v.add("ui.theme", "must be dark, light, high-contrast or the path of a theme file")
		return
	}
	p := u.Theme
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			v.add("ui.theme", fmt.Sprintf("cannot expand %q: %v", u.Theme, err))
			return
		}
		p = filepath.Join(home, rest)
	} else if !filepath.IsAbs(p) && v.file != "" {
		p = filepath.Join(filepath.Dir(v.file), p)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		v.add("ui.theme", fmt.Sprintf("invalid theme path %q: %v", u.Theme, err))
		return
	}
	info, err := os.Stat(abs)
	switch {
	case err != nil:
		v.add("ui.theme", fmt.Sprintf("%q is neither a built-in theme (dark, light, high-contrast) nor a readable file", u.Theme))
	case info.IsDir():
		v.add("ui.theme", fmt.Sprintf("theme file %q is a directory", u.Theme))
	default:
		u.Theme = abs
	}
}

func (v *validator) contexts(m map[string]ContextConfig) {
	for _, name := range sortedKeys(m) {
		key := joinMapKey("contexts", name)
		if strings.TrimSpace(name) == "" {
			v.add(key, "context name or pattern must not be empty")
			continue
		}
		if isGlob(name) {
			if _, err := path.Match(name, ""); err != nil {
				v.add(key, fmt.Sprintf("invalid glob pattern %q: %v", name, err))
			}
		}
		for _, l := range sortedKeys(m[name].Labels) {
			if strings.TrimSpace(l) == "" {
				v.add(joinField(key, "labels"), "label keys must not be empty")
			}
		}
		v.portForwardProfiles(joinField(key, "portForwardProfiles"), m[name].PortForwardProfiles)
	}
}

func (v *validator) portForwardProfiles(prefix string, profiles map[string][]PortForwardEntry) {
	for _, prof := range sortedKeys(profiles) {
		pkey := joinMapKey(prefix, prof)
		if !validID(prof) {
			v.add(pkey, fmt.Sprintf("invalid profile name %q (use lower-case letters, digits and '-')", prof))
		}
		entries := profiles[prof]
		if len(entries) == 0 {
			v.add(pkey, "profile must contain at least one entry")
			continue
		}
		seenLocal := map[int]bool{}
		for i, e := range entries {
			ekey := joinIndex(pkey, i)
			if strings.TrimSpace(e.Name) == "" {
				v.add(joinField(ekey, "name"), "must not be empty")
			}
			switch strings.ToLower(strings.TrimSpace(e.Kind)) {
			case "", "service", "svc", "pod", "po":
			default:
				v.add(joinField(ekey, "kind"), fmt.Sprintf("invalid kind %q (want service, svc, pod or po)", e.Kind))
			}
			if e.LocalPort < 0 || e.LocalPort > 65535 {
				v.add(joinField(ekey, "localPort"), fmt.Sprintf("must be between 0 and 65535, got %d", e.LocalPort))
			} else if e.LocalPort > 0 {
				if seenLocal[e.LocalPort] {
					v.add(joinField(ekey, "localPort"), fmt.Sprintf("duplicate local port %d in profile %q", e.LocalPort, prof))
				}
				seenLocal[e.LocalPort] = true
			}
			rp := strings.TrimSpace(e.RemotePort)
			if rp == "" || strings.ContainsAny(e.RemotePort, " \t\n\r") {
				v.add(joinField(ekey, "remotePort"), "must be a non-empty port number or name without whitespace")
			}
		}
	}
}

func (v *validator) nonNegative(key string, d time.Duration) {
	if d < 0 {
		v.add(key, fmt.Sprintf("must not be negative, got %s", d))
	}
}

func (v *validator) debug(d *DebugConfig) {
	switch {
	case strings.TrimSpace(d.DefaultImage) == "":
		v.add("debug.defaultImage", "defaultImage must not be empty")
	case strings.ContainsFunc(d.DefaultImage, unicode.IsSpace):
		v.add("debug.defaultImage", fmt.Sprintf("defaultImage %q must not contain whitespace", d.DefaultImage))
	}
	if d.NodeImage != "" && strings.ContainsFunc(d.NodeImage, unicode.IsSpace) {
		v.add("debug.nodeImage", fmt.Sprintf("nodeImage %q must not contain whitespace", d.NodeImage))
	}
	if !oneOf(d.TargetProfile, "", "legacy", "general", "baseline", "netadmin", "restricted", "sysadmin") {
		v.add("debug.targetProfile", fmt.Sprintf("must be legacy, general, baseline, netadmin, restricted or sysadmin, got %q", d.TargetProfile))
	}
	switch {
	case strings.TrimSpace(d.NodeNamespace) == "":
		v.add("debug.nodeNamespace", "nodeNamespace must not be empty")
	case strings.ContainsFunc(d.NodeNamespace, unicode.IsSpace):
		v.add("debug.nodeNamespace", fmt.Sprintf("nodeNamespace %q must not contain whitespace", d.NodeNamespace))
	}
}

func (v *validator) security(s *Security) {
	for i, r := range s.AllowedRegistries {
		if strings.TrimSpace(r) == "" {
			v.add(joinIndex("security.allowedRegistries", i), "registry must not be empty")
		}
	}
	for i, ns := range s.ExcludeNamespaces {
		if strings.TrimSpace(ns) == "" {
			v.add(joinIndex("security.excludeNamespaces", i), "namespace must not be empty")
		}
	}
	for i, id := range s.DisabledRules {
		if strings.TrimSpace(id) == "" || strings.ContainsAny(id, " \t") {
			v.add(joinIndex("security.disabledRules", i), fmt.Sprintf("invalid rule ID %q", id))
		}
	}
	seenRule := map[string]int{}
	for i := range s.CustomRules {
		r := &s.CustomRules[i]
		key := joinIndex("security.customRules", i)
		id := strings.TrimSpace(r.ID)
		switch {
		case id == "" || strings.ContainsFunc(id, unicode.IsSpace):
			v.add(joinField(key, "id"), fmt.Sprintf("invalid rule ID %q", r.ID), key)
		default:
			if prev, dup := seenRule[id]; dup {
				v.add(joinField(key, "id"), fmt.Sprintf("duplicate rule ID %q (already defined at index %d)", id, prev), key)
			}
			seenRule[id] = i
		}
		if strings.TrimSpace(r.Title) == "" {
			v.add(joinField(key, "title"), "title must not be empty", key)
		}
		if !oneOf(strings.ToLower(strings.TrimSpace(r.Severity)), "", "info", "low", "medium", "high", "critical") {
			v.add(joinField(key, "severity"), fmt.Sprintf("must be info, low, medium, high or critical, got %q", r.Severity), key)
		}
		if len(r.Kinds) == 0 {
			v.add(joinField(key, "kinds"), "at least one kind is required", key)
		} else {
			for j, k := range r.Kinds {
				if strings.TrimSpace(k) == "" {
					v.add(joinIndex(joinField(key, "kinds"), j), "kind must not be empty", key)
				}
			}
		}
		if strings.TrimSpace(r.Expression) == "" {
			v.add(joinField(key, "expression"), "CEL expression must not be empty", key)
		} else if err := celrule.ValidateExpression(r.Expression); err != nil {
			v.add(joinField(key, "expression"), err.Error(), key)
		}
	}
	for i, p := range s.RuleFiles {
		p = strings.TrimSpace(p)
		switch {
		case p == "":
			v.add(joinIndex("security.ruleFiles", i), "rule file path must not be empty")
		case !filepath.IsAbs(p) && !strings.HasPrefix(p, "~/") && v.file != "":
			// Relative to the config file, like ui.theme: not to the
			// directory vigie happens to start from.
			s.RuleFiles[i] = filepath.Join(filepath.Dir(v.file), p)
		}
	}
	if !oneOf(s.Trivy.Enabled, TrivyAuto, TrivyEnabled, TrivyDisabled) {
		v.add("security.trivy.enabled", fmt.Sprintf("must be auto, true or false, got %q", s.Trivy.Enabled))
	}
	v.nonNegative("security.trivy.cacheTTL", s.Trivy.CacheTTL)
}

func (v *validator) keys(m map[string][]string) {
	for _, name := range sortedKeys(m) {
		key := joinMapKey("keys", name)
		if strings.TrimSpace(name) == "" {
			v.add(key, "action name must not be empty")
		}
		for i, k := range m[name] {
			if strings.TrimSpace(k) == "" {
				v.add(joinIndex(key, i), "key must not be empty")
			}
		}
	}
}

func (v *validator) aliases(m map[string]string) {
	for _, alias := range sortedKeys(m) {
		key := joinMapKey("aliases", alias)
		switch {
		case strings.TrimSpace(alias) == "":
			v.add(key, "alias must not be empty")
		case strings.ContainsFunc(alias, unicode.IsSpace):
			v.add(key, fmt.Sprintf("alias %q must not contain spaces", alias))
		}
		if strings.TrimSpace(m[alias]) == "" {
			v.add(key, "target kind must not be empty")
		}
	}
}

func (v *validator) plugins(p *Plugins) {
	seen := map[string]int{}
	for i := range p.Commands {
		v.command(&p.Commands[i], joinIndex("plugins.commands", i), seen, i)
	}
	for i, name := range p.Disabled {
		if strings.TrimSpace(name) == "" {
			v.add(joinIndex("plugins.disabled", i), "plugin name must not be empty")
		}
	}
	for name, s := range p.Settings {
		key := joinField("plugins.settings", name)
		if strings.TrimSpace(name) == "" {
			v.add("plugins.settings", "plugin name must not be empty")
		} else if _, err := json.Marshal(s); err != nil {
			v.add(key, "keys must be strings")
		}
	}
	switch idx := strings.TrimSpace(p.Index); {
	case idx == "" || strings.HasPrefix(idx, "https://") || strings.HasPrefix(idx, "~/") || filepath.IsAbs(idx):
		p.Index = idx
	case strings.Contains(idx, "://"):
		v.add("plugins.index", fmt.Sprintf("must be an https:// URL or a file, got %q", idx))
	case v.file != "":
		p.Index = filepath.Join(filepath.Dir(v.file), idx) // relative to the config file
	}
}

func (v *validator) command(c *CommandPlugin, key string, seen map[string]int, i int) {
	idKey := joinField(key, "id")
	switch {
	case c.ID == "":
		v.add(idKey, "id is required", key)
	case !validID(c.ID):
		v.add(idKey, fmt.Sprintf("invalid id %q: use lower-case letters, digits, '-' and '.'", c.ID), key)
	default:
		if first, dup := seen[c.ID]; dup {
			v.add(idKey, fmt.Sprintf("duplicate id %q (already used by plugins.commands[%d])", c.ID, first), key)
		} else {
			seen[c.ID] = i
		}
	}
	if strings.TrimSpace(c.Command) == "" {
		v.add(joinField(key, "command"), "command is required", key)
	}
	if !oneOf(c.Mode, "", ModeForeground, ModeBackground, ModeOutput) {
		v.add(joinField(key, "mode"), fmt.Sprintf("must be foreground, background or output, got %q", c.Mode), key)
	}
	if len(c.AppliesTo) == 0 {
		v.add(joinField(key, "appliesTo"), `at least one kind is required ("*" for all kinds)`, key)
	}
	for j, k := range c.AppliesTo {
		if strings.TrimSpace(k) == "" {
			v.add(joinIndex(joinField(key, "appliesTo"), j), "kind must not be empty", key)
		}
	}
	for j, arg := range c.Args {
		if _, err := parseArgTemplate(arg); err != nil {
			v.add(joinIndex(joinField(key, "args"), j), err.Error(), key)
		}
	}
}

func validID(id string) bool {
	for _, r := range id {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '.' {
			return false
		}
	}
	return id != ""
}

func oneOf(s string, values ...string) bool { return slices.Contains(values, s) }

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
