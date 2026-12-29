package store

import (
	"slices"
	"strings"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// Risk grades a permission for the consent screen (ARCHITECTURE.md §9.5).
// It is protocol.Permission.Risk, made stricter for file writes: any
// fs:write is dangerous at install time (writing a shell profile or a
// kubeconfig is enough to escalate). Unparsable permissions are dangerous.
func Risk(perm string) protocol.Risk {
	p, err := protocol.ParsePermission(perm)
	if err != nil {
		return protocol.RiskDangerous
	}
	if p.Kind == protocol.PermFSWrite {
		return protocol.RiskDangerous
	}
	return p.Risk()
}

// Describe explains a permission in one line for the consent screen.
func Describe(perm string) string {
	p, err := protocol.ParsePermission(perm)
	if err != nil {
		return "unknown permission"
	}
	switch p.Kind {
	case protocol.PermK8sRead:
		if p.Resource == "*" {
			return "read every resource type through Vigie (Secret values stay masked)"
		}
		return "read " + p.Resource + " through Vigie"
	case protocol.PermK8sWrite:
		if p.Resource == "*" {
			return "create, change and delete ANY resource through Vigie (preview, confirmation, audit)"
		}
		return "create, change and delete " + p.Resource + " through Vigie (preview, confirmation, audit)"
	case protocol.PermK8sExec:
		return "run commands inside pods"
	case protocol.PermK8sLogs:
		return "read the logs of your containers"
	case protocol.PermK8sProxy:
		kind, port, _ := strings.Cut(p.Resource, ":")
		return "send GET requests to port " + port + " of any of your " + kind + " through the API server"
	case protocol.PermK8sSecrets:
		if p.SecretType != "" {
			return "read the VALUES of Secrets of type " + p.SecretType + " unmasked"
		}
		return "read the VALUES of every Secret unmasked"
	case protocol.PermNetwork:
		return "send requests to " + p.URL + " through Vigie and open its URLs (a native plugin can reach any address on its own)"
	case protocol.PermFSRead:
		return "read files under " + p.Path + " (a native plugin can read any file of yours)"
	case protocol.PermFSWrite:
		return "write files under " + p.Path + " (a native plugin can write any file of yours)"
	case protocol.PermKubeconfig:
		return "receive KUBECONFIG and talk to the API server directly, bypassing Vigie's checks"
	case protocol.PermClipboard:
		return "write to the clipboard"
	case protocol.PermUINotify:
		return "show notifications"
	case protocol.PermUIConfirm:
		return "ask you for confirmations"
	default:
		return "unknown permission"
	}
}

// RiskGroup is the permissions of one risk level.
type RiskGroup struct {
	Risk        protocol.Risk
	Permissions []string
}

// GroupByRisk groups permissions from the most to the least dangerous;
// permissions are sorted within a group and empty groups are omitted.
func GroupByRisk(perms []string) []RiskGroup {
	by := map[protocol.Risk][]string{}
	for _, p := range sortedUnique(perms) {
		r := Risk(p)
		by[r] = append(by[r], p)
	}
	var out []RiskGroup
	for _, r := range []protocol.Risk{protocol.RiskDangerous, protocol.RiskHigh, protocol.RiskMedium, protocol.RiskLow} {
		if len(by[r]) > 0 {
			out = append(out, RiskGroup{Risk: r, Permissions: by[r]})
		}
	}
	return out
}

// canonicalPerms returns the canonical string form of the manifest's
// permissions, sorted and deduplicated (invalid entries kept verbatim: the
// manifest validation already refused them).
func canonicalPerms(perms []string) []string {
	out := make([]string, 0, len(perms))
	for _, s := range perms {
		if p, err := protocol.ParsePermission(s); err == nil {
			s = p.String()
		}
		out = append(out, strings.TrimSpace(s))
	}
	return sortedUnique(out)
}

// missing returns the permissions of want absent from granted (exact
// canonical strings: a broader grant does not silently cover a new
// request, the user is asked).
func missing(want, granted []string) []string {
	g := canonicalPerms(granted)
	var out []string
	for _, p := range canonicalPerms(want) {
		if !slices.Contains(g, p) {
			out = append(out, p)
		}
	}
	return out
}
