package plugin

import (
	"fmt"
	"slices"
	"strings"

	"github.com/theo-mrn/vigie/internal/core/plugin/host"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// State is the runtime state of a plugin, as shown in the Plugins view.
type State int

// Plugin states (engine.PluginState mirrors them).
const (
	StateStopped    State = iota // enabled, not started (lazy)
	StateRunning                 // process alive
	StateDisabled                // disabled by the user or config
	StateCrashed                 // disabled for the session after repeated crashes
	StateNeedsGrant              // new or changed permissions or files: consent needed
	StateInvalid                 // manifest invalid or incompatible, not supported
)

// Info describes a known plugin.
type Info struct {
	Name, Version, Description string
	Tier                       string // command | rpc | wasm
	Builtin                    bool
	State                      State
	StateDetail                string
	Signed                     bool
	SignedBy                   string
	Dev                        bool
	Permissions                []Permission
	Contributions              map[string]int // accepted contributions per type
	Crashes                    int
}

// Permission is one declared permission.
type Permission struct {
	Raw, Risk, Summary string
	Granted            bool
}

// Plugins lists the known plugins (built-in first, then alphabetically).
func (m *Manager) Plugins() []Info {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Info, 0, len(m.entries))
	for _, name := range m.orderLocked() {
		out = append(out, m.infoLocked(m.entries[name]))
	}
	return out
}

func (m *Manager) infoLocked(e *entry) Info {
	info := Info{Name: e.name, Builtin: e.builtin != nil, StateDetail: e.detail}
	if mf := e.manifest; mf != nil {
		info.Version, info.Description, info.Tier = mf.Version, protocol.SanitizeLine(mf.Description, protocol.MaxFieldRunes), mf.Runtime.Type
		for _, raw := range mf.Permissions {
			info.Permissions = append(info.Permissions, describePermission(raw, slices.Contains(e.granted, raw)))
		}
		info.Contributions = declared(mf)
	}
	if e.installed != nil {
		info.Signed, info.SignedBy, info.Dev = e.installed.Lock.Signed, e.installed.Lock.SignedBy, e.installed.Lock.Dev
	}
	switch e.kind {
	case kindDisabled:
		info.State = StateDisabled
	case kindNeedsGrant:
		info.State = StateNeedsGrant
	case kindInvalid:
		info.State = StateInvalid
	default:
		info.State = StateStopped
		info.Contributions = e.counts
		if e.inst != nil {
			st, detail, crashes := e.inst.Status()
			info.Crashes = crashes
			switch st {
			case host.StateRunning, host.StateStarting:
				info.State = StateRunning
			case host.StateCrashed:
				info.State = StateCrashed
			case host.StateFailed:
				info.State = StateInvalid
			}
			if detail != "" {
				info.StateDetail = detail
			}
		}
	}
	if len(e.warnings) > 0 {
		w := strings.Join(e.warnings, "; ")
		if info.StateDetail != "" {
			info.StateDetail += "; " + w
		} else {
			info.StateDetail = w
		}
	}
	return info
}

// declared counts the contributions a manifest declares.
func declared(mf *manifest.Manifest) map[string]int {
	c := mf.Contributes
	out := map[string]int{}
	add := func(k string, n int) {
		if n > 0 {
			out[k] = n
		}
	}
	add(ContribColumns, len(c.Columns))
	add(ContribActions, len(c.Actions))
	add(ContribDetailTabs, len(c.DetailTabs))
	add(ContribRules, len(c.Rules))
	add(ContribFindingsProviders, len(c.FindingsProviders))
	add(ContribProblemDetectors, len(c.ProblemDetectors))
	add(ContribCommands, len(c.Commands))
	add(ContribViews, len(c.Views))
	add(ContribStatusSegments, len(c.StatusSegments))
	return out
}

// describePermission explains a permission for the consent screen.
func describePermission(raw string, granted bool) Permission {
	p := Permission{Raw: raw, Granted: granted}
	perm, err := protocol.ParsePermission(raw)
	if err != nil {
		p.Risk, p.Summary = protocol.RiskDangerous.String(), "invalid permission"
		return p
	}
	p.Risk = perm.Risk().String()
	switch perm.Kind {
	case protocol.PermK8sRead:
		p.Summary = "read " + resourceWord(perm.Resource) + " with your credentials"
		if perm.Resource == protocol.SecretsKind {
			p.Summary += " (values stay masked without k8s:secrets)"
		}
	case protocol.PermK8sWrite:
		p.Summary = "change " + resourceWord(perm.Resource) + " with your credentials (each write is confirmed and audited)"
	case protocol.PermK8sExec:
		p.Summary = "run commands in containers"
	case protocol.PermK8sLogs:
		p.Summary = "read the logs of your containers"
	case protocol.PermK8sProxy:
		kind, port, _ := strings.Cut(perm.Resource, ":")
		p.Summary = fmt.Sprintf("read port %s of any of your %s through the API server", port, kind)
	case protocol.PermK8sSecrets:
		p.Summary = "see the values of every Secret unmasked"
		if perm.SecretType != "" {
			p.Summary = fmt.Sprintf("see the values of Secrets of type %q unmasked", perm.SecretType)
		}
	case protocol.PermNetwork:
		p.Summary = "send requests to " + perm.URL + " through Vigie, and open its URLs"
	case protocol.PermFSRead:
		p.Summary = "read files under " + perm.Path
	case protocol.PermFSWrite:
		p.Summary = "write files under " + perm.Path
	case protocol.PermKubeconfig:
		p.Summary = "receive your kubeconfig: full access to your clusters outside Vigie's control"
	case protocol.PermClipboard:
		p.Summary = "write to the clipboard"
	case protocol.PermUINotify:
		p.Summary = "show notifications"
	case protocol.PermUIConfirm:
		p.Summary = "ask you questions"
	default:
		p.Summary = raw
	}
	return p
}

func resourceWord(r string) string {
	if r == "*" {
		return "every resource"
	}
	return fmt.Sprintf("%q", r)
}
