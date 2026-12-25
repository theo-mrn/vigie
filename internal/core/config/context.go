package config

import (
	"cmp"
	"maps"
	"path"
	"slices"
	"strings"
	"sync/atomic"
)

// ContextSettings is the effective policy for one kubeconfig context.
type ContextSettings struct {
	Labels map[string]string
	// Protected is true when a matching entry sets protected: true or when
	// the effective labels carry env=prod or env=production (§7.5).
	Protected           bool
	ReadOnly            bool
	PortForwardProfiles map[string][]PortForwardEntry
}

// globSlash stands for '/' while matching, so that '*' also spans the
// slashes found in context names such as EKS ARNs
// ("arn:aws:eks:eu-west-1:123:cluster/prod"). It cannot appear in a context
// name read from a kubeconfig.
const globSlash = "\x00"

func isGlob(s string) bool { return strings.ContainsAny(s, `*?[\`) }

func globMatch(pattern, name string) bool {
	ok, err := path.Match(strings.ReplaceAll(pattern, "/", globSlash), strings.ReplaceAll(name, "/", globSlash))
	return err == nil && ok
}

// Context returns the effective settings of a context. Every matching glob
// pattern applies, from the least to the most specific (longer pattern;
// ties broken by lexical order), then the exact-name entry, which wins over
// all of them. Later entries override earlier ones key by key: labels are
// merged and an explicit protected/readonly (true or false) replaces the
// value inherited so far. A nil Config yields zero settings.
func (c *Config) Context(name string) ContextSettings {
	s := ContextSettings{Labels: map[string]string{}}
	if c == nil {
		return s
	}
	var globs []string
	for pattern := range c.Contexts {
		if pattern != name && isGlob(pattern) && globMatch(pattern, name) {
			globs = append(globs, pattern)
		}
	}
	slices.SortFunc(globs, func(a, b string) int {
		if n := cmp.Compare(len(a), len(b)); n != 0 {
			return n
		}
		return cmp.Compare(a, b)
	})
	var protected, readOnly bool
	apply := func(cc ContextConfig) {
		maps.Copy(s.Labels, cc.Labels)
		if cc.Protected != nil {
			protected = *cc.Protected
		}
		if cc.ReadOnly != nil {
			readOnly = *cc.ReadOnly
		}
		if len(cc.PortForwardProfiles) > 0 {
			if s.PortForwardProfiles == nil {
				s.PortForwardProfiles = map[string][]PortForwardEntry{}
			}
			for prof, entries := range cc.PortForwardProfiles {
				s.PortForwardProfiles[prof] = slices.Clone(entries)
			}
		}
	}
	for _, g := range globs {
		apply(c.Contexts[g])
	}
	if exact, ok := c.Contexts[name]; ok {
		apply(exact)
	}
	s.ReadOnly = readOnly
	s.Protected = protected || IsProductionLabels(s.Labels)
	return s
}

// IsProductionLabels reports whether labels mark a production context
// (env=prod or env=production, case-insensitive).
func IsProductionLabels(labels map[string]string) bool {
	env := strings.ToLower(strings.TrimSpace(labels["env"]))
	return env == "prod" || env == "production"
}

// ContextPolicy returns the context policy in the shape the engine expects
// (engine.Options.ContextPolicy). It reads this Config only; use
// Live.ContextPolicy to follow hot reloads.
func (c *Config) ContextPolicy() func(contextName string) (labels map[string]string, protected, readOnly bool) {
	return func(contextName string) (map[string]string, bool, bool) {
		s := c.Context(contextName)
		return s.Labels, s.Protected, s.ReadOnly
	}
}

// Live holds the current Config and swaps it atomically on hot reload, so
// that long-lived consumers (the engine, the executor) always read the
// latest valid configuration. The zero value holds Default().
type Live struct {
	cur atomic.Pointer[Config]
}

// NewLive returns a Live holding cfg (Default() when nil).
func NewLive(cfg *Config) *Live {
	l := &Live{}
	l.Set(cfg)
	return l
}

// Get returns the current Config. Callers must not modify it.
func (l *Live) Get() *Config {
	if c := l.cur.Load(); c != nil {
		return c
	}
	return Default()
}

// Set replaces the current Config (Default() when nil).
func (l *Live) Set(cfg *Config) {
	if cfg == nil {
		cfg = Default()
	}
	l.cur.Store(cfg)
}

// Context returns the effective settings of a context in the current Config.
func (l *Live) Context(name string) ContextSettings { return l.Get().Context(name) }

// ContextPolicy returns a policy that always consults the current Config;
// pass it to engine.Options.ContextPolicy.
func (l *Live) ContextPolicy() func(contextName string) (labels map[string]string, protected, readOnly bool) {
	return func(contextName string) (map[string]string, bool, bool) {
		s := l.Context(contextName)
		return s.Labels, s.Protected, s.ReadOnly
	}
}
