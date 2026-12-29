package cluster

import "strings"

// Impersonation configures Kubernetes API impersonation for a session.
type Impersonation struct {
	User   string
	Groups []string
}

// Active reports whether impersonation is enabled.
func (i Impersonation) Active() bool {
	return strings.TrimSpace(i.User) != "" || len(i.Groups) > 0
}

// Label returns a compact human-readable label for the impersonated identity.
func (i Impersonation) Label() string {
	u := strings.TrimSpace(i.User)
	if u != "" {
		if rest, ok := strings.CutPrefix(u, "system:serviceaccount:"); ok {
			if ns, name, ok := strings.Cut(rest, ":"); ok {
				return "sa:" + ns + "/" + name
			}
		}
		return u
	}
	if len(i.Groups) > 0 {
		return "group:" + strings.Join(i.Groups, ",")
	}
	return ""
}
