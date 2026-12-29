package protocol

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Building blocks of the permission grammar. They use the common subset of
// RE2 and ECMA-262 regular expressions so the very same pattern is used by
// ParsePermission and by docs/plugin-manifest.schema.json.
const (
	dnsLabel = `[a-z0-9]([-a-z0-9]*[a-z0-9])?`
	// KindIDPattern matches a resource kind ID as Vigie spells it:
	// "pods", "deployments.apps", "applications.argoproj.io".
	KindIDPattern = dnsLabel + `(\.` + dnsLabel + `)*`
	urlPathChars  = `[A-Za-z0-9._~!$&'()*+,;=:@%/-]`
	segChar       = `[^/\s\x00-\x08\x0b\x0e-\x1f\x7f]`
	segFirst      = `[^/.\s\x00-\x08\x0b\x0e-\x1f\x7f]`
	pathSegment   = `(` + segFirst + segChar + `*|\.` + segFirst + segChar + `*|\.\.` + segChar + `+)`
	secretType    = `[A-Za-z0-9]([A-Za-z0-9._/-]{0,251}[A-Za-z0-9])?` //nolint:gosec // G101: a grammar, not a credential
	fsPath        = `(~|(~/|/)(` + pathSegment + `(/` + pathSegment + `)*/?)?)`

	// PermissionPattern is the full grammar of a permission string,
	// anchored. docs/plugin-manifest.schema.json uses the same pattern.
	PermissionPattern = `^(k8s:(read|write):(\*|` + KindIDPattern + `)` +
		`|k8s:exec|k8s:logs|k8s:proxy:(pods|services):[1-9][0-9]{0,4}|k8s:secrets(:type=` + secretType + `)?` +
		`|network:https?://` + dnsLabel + `(\.` + dnsLabel + `)*(:[0-9]{1,5})?(/` + urlPathChars + `*)?` +
		`|fs:(read|write):` + fsPath +
		`|kubeconfig|clipboard|ui:notify|ui:confirm)$`
)

var (
	permissionRE = regexp.MustCompile(PermissionPattern)
	kindIDRE     = regexp.MustCompile(`^` + KindIDPattern + `$`)
)

const secretTypePrefix = "k8s:secrets:type=" //nolint:gosec // G101: a permission name, not a credential

const proxyPrefix = "k8s:proxy:"

// ValidKindID reports whether s is a syntactically valid kind ID.
func ValidKindID(s string) bool { return kindIDRE.MatchString(s) }

// PermissionKind is the family of a permission.
type PermissionKind int

// Permission kinds, in the order of the grammar.
const (
	PermInvalid    PermissionKind = iota
	PermK8sRead                   // k8s:read:<resource>
	PermK8sWrite                  // k8s:write:<resource> (implies read)
	PermK8sExec                   // k8s:exec
	PermK8sLogs                   // k8s:logs
	PermK8sProxy                  // k8s:proxy:<pods|services>:<port>
	PermK8sSecrets                // k8s:secrets[:type=<type>] (unmasked Secret values)
	PermNetwork                   // network:<url-prefix>
	PermFSRead                    // fs:read:<path>
	PermFSWrite                   // fs:write:<path>
	PermKubeconfig                // kubeconfig
	PermClipboard                 // clipboard
	PermUINotify                  // ui:notify
	PermUIConfirm                 // ui:confirm
)

// Risk grades a permission for the consent screen.
type Risk int

// Risk levels, from least to most dangerous.
const (
	// RiskLow: harmless UI or scoped reads.
	RiskLow Risk = iota + 1
	// RiskMedium: reads of sensitive kinds, local file reads, clipboard.
	RiskMedium
	// RiskHigh: writes, broad reads, network, file writes.
	RiskHigh
	// RiskDangerous: bypasses fine-grained control or exposes secrets
	// (kubeconfig, k8s:secrets, k8s:exec, wildcard writes). Shown in red.
	RiskDangerous
)

// String implements fmt.Stringer.
func (r Risk) String() string {
	switch r {
	case RiskLow:
		return "low"
	case RiskMedium:
		return "medium"
	case RiskHigh:
		return "high"
	case RiskDangerous:
		return "dangerous"
	default:
		return "unknown"
	}
}

// Permission is one parsed permission string.
type Permission struct {
	// Kind is the family of the permission.
	Kind PermissionKind
	// Resource is the kind ID or "*" of k8s:read and k8s:write, and
	// "<kind>:<port>" for k8s:proxy.
	Resource string
	// URL is the URL prefix of network permissions.
	URL string
	// Path is the path of fs permissions.
	Path string
	// SecretType restricts k8s:secrets to Secrets of that type ("": all).
	SecretType string
}

// ParsePermission parses a permission string:
//
//	k8s:read:<resource>     resource = "*" or a kind ID ("pods", "deployments.apps")
//	k8s:write:<resource>    implies k8s:read:<resource>
//	k8s:exec
//	k8s:logs                logs of every container
//	k8s:proxy:<kind>:<port> GET requests to that port of any pod or service (kind = "pods" or "services")
//	k8s:secrets             unmasked Secret values (never implied)
//	k8s:secrets:type=<type> the same for Secrets of one type only ("helm.sh/release.v1")
//	network:<url-prefix>    http(s)://host[:port][/path], lower-case host
//	fs:read:<path>          absolute or ~-relative, no "." or ".." segment
//	fs:write:<path>
//	kubeconfig
//	clipboard
//	ui:notify
//	ui:confirm
//
// The grammar is [PermissionPattern].
func ParsePermission(s string) (Permission, error) {
	if !permissionRE.MatchString(s) {
		return Permission{}, fmt.Errorf("protocol: invalid permission %q", clip(s))
	}
	switch {
	case s == "k8s:exec":
		return Permission{Kind: PermK8sExec}, nil
	case s == "k8s:logs":
		return Permission{Kind: PermK8sLogs}, nil
	case strings.HasPrefix(s, proxyPrefix):
		return Permission{Kind: PermK8sProxy, Resource: strings.TrimPrefix(s, proxyPrefix)}, nil
	case s == "k8s:secrets":
		return Permission{Kind: PermK8sSecrets}, nil
	case s == "kubeconfig":
		return Permission{Kind: PermKubeconfig}, nil
	case s == "clipboard":
		return Permission{Kind: PermClipboard}, nil
	case s == "ui:notify":
		return Permission{Kind: PermUINotify}, nil
	case s == "ui:confirm":
		return Permission{Kind: PermUIConfirm}, nil
	case strings.HasPrefix(s, secretTypePrefix):
		return Permission{Kind: PermK8sSecrets, SecretType: strings.TrimPrefix(s, secretTypePrefix)}, nil
	case strings.HasPrefix(s, "k8s:read:"):
		return Permission{Kind: PermK8sRead, Resource: strings.TrimPrefix(s, "k8s:read:")}, nil
	case strings.HasPrefix(s, "k8s:write:"):
		return Permission{Kind: PermK8sWrite, Resource: strings.TrimPrefix(s, "k8s:write:")}, nil
	case strings.HasPrefix(s, "network:"):
		return Permission{Kind: PermNetwork, URL: strings.TrimPrefix(s, "network:")}, nil
	case strings.HasPrefix(s, "fs:read:"):
		return Permission{Kind: PermFSRead, Path: strings.TrimPrefix(s, "fs:read:")}, nil
	default: // fs:write:, guaranteed by the pattern
		return Permission{Kind: PermFSWrite, Path: strings.TrimPrefix(s, "fs:write:")}, nil
	}
}

// String renders the permission in its canonical string form.
func (p Permission) String() string {
	switch p.Kind {
	case PermK8sRead:
		return "k8s:read:" + p.Resource
	case PermK8sWrite:
		return "k8s:write:" + p.Resource
	case PermK8sExec:
		return "k8s:exec"
	case PermK8sLogs:
		return "k8s:logs"
	case PermK8sProxy:
		return proxyPrefix + p.Resource
	case PermK8sSecrets:
		if p.SecretType != "" {
			return secretTypePrefix + p.SecretType
		}
		return "k8s:secrets"
	case PermNetwork:
		return "network:" + p.URL
	case PermFSRead:
		return "fs:read:" + p.Path
	case PermFSWrite:
		return "fs:write:" + p.Path
	case PermKubeconfig:
		return "kubeconfig"
	case PermClipboard:
		return "clipboard"
	case PermUINotify:
		return "ui:notify"
	case PermUIConfirm:
		return "ui:confirm"
	default:
		return ""
	}
}

// Risk grades the permission for the consent screen.
func (p Permission) Risk() Risk {
	switch p.Kind {
	case PermKubeconfig, PermK8sExec:
		return RiskDangerous
	case PermK8sSecrets:
		// Opaque and the built-in types (tokens, TLS keys, registry
		// passwords) are what Secrets are for; other types belong to one tool.
		if p.SecretType == "" || p.SecretType == "Opaque" || strings.Contains(p.SecretType, "kubernetes.io/") {
			return RiskDangerous
		}
		return RiskHigh
	case PermK8sWrite:
		if p.Resource == "*" {
			return RiskDangerous
		}
		return RiskHigh
	case PermK8sRead:
		switch p.Resource {
		case "*":
			return RiskHigh
		case "secrets":
			return RiskMedium
		default:
			return RiskLow
		}
	case PermFSWrite:
		if p.Path == "/" || p.Path == "~" || p.Path == "~/" {
			return RiskDangerous
		}
		return RiskHigh
	case PermNetwork, PermK8sLogs, PermK8sProxy:
		// Logs often hold data of users, and a port may serve anything.
		return RiskHigh
	case PermFSRead:
		return readRisk(p.Path)
	case PermClipboard:
		return RiskMedium
	case PermUINotify, PermUIConfirm:
		return RiskLow
	default:
		return RiskDangerous
	}
}

// credentialDirs are the usual homes of credentials, wherever the home
// directory is.
var credentialDirs = []string{
	".kube", ".ssh", ".aws", ".azure", ".gnupg", ".docker", ".config/gcloud", ".config/gh", ".netrc", ".vault-token",
}

// readRisk grades fs:read: everything is high, and credentials dangerous.
func readRisk(path string) Risk {
	rel := strings.Trim(strings.TrimPrefix(path, "~"), "/")
	if rel == "" {
		return RiskHigh
	}
	for _, dir := range credentialDirs {
		if strings.Contains("/"+rel+"/", "/"+dir+"/") {
			return RiskDangerous
		}
	}
	return RiskMedium
}

// Allows reports whether this single permission authorizes calling method
// on resource. resource is the kind ID for k8s/list, k8s/get, k8s/watch,
// k8s/apply, k8s/patch and k8s/delete, "<kind>:<port>" for k8s/proxy, the
// URL for ui/openURL and net/fetch, and ignored otherwise. Methods that need no permission are not "allowed" by any
// single permission; use [PermissionSet.Allows] for the full rule.
func (p Permission) Allows(method, resource string) bool {
	switch method {
	case MethodK8sList, MethodK8sGet, MethodK8sWatch:
		return (p.Kind == PermK8sRead || p.Kind == PermK8sWrite) && p.matchesResource(resource)
	case MethodK8sApply, MethodK8sPatch, MethodK8sDelete:
		return p.Kind == PermK8sWrite && p.matchesResource(resource)
	case MethodK8sExec:
		return p.Kind == PermK8sExec
	case MethodK8sLogs:
		return p.Kind == PermK8sLogs
	case MethodK8sProxy:
		return p.Kind == PermK8sProxy && p.Resource == resource
	case MethodUIOpenURL, MethodNetFetch:
		return p.Kind == PermNetwork && URLHasPrefix(resource, p.URL)
	case MethodClipboardWrite:
		return p.Kind == PermClipboard
	case MethodUINotify:
		return p.Kind == PermUINotify
	case MethodUIConfirm:
		return p.Kind == PermUIConfirm
	default:
		return false
	}
}

func (p Permission) matchesResource(resource string) bool {
	if resource == "" || resource == "*" {
		// A request always names one kind; "*" is only a grant.
		return false
	}
	return p.Resource == "*" || p.Resource == resource
}

// URLHasPrefix reports whether target is covered by the network permission
// prefix: same scheme, same host and port (case-insensitive host), and a
// path that equals the prefix's path or continues it at a "/" boundary
// ("https://g.example/d" covers "https://g.example/d/abc" and
// "https://g.example/d?x=1", not "https://g.example/dash"). Targets with
// user info, dot segments or encoded slashes and dots in the path, or a
// scheme other than http and https, are never covered.
func URLHasPrefix(target, prefix string) bool {
	t, err := url.Parse(target)
	if err != nil || t.User != nil || t.Opaque != "" || (t.Scheme != "http" && t.Scheme != "https") || t.Host == "" {
		return false
	}
	p, err := url.Parse(prefix)
	if err != nil {
		return false
	}
	if t.Scheme != p.Scheme || !strings.EqualFold(t.Host, p.Host) {
		return false
	}
	raw := t.EscapedPath()
	lower := strings.ToLower(raw)
	if strings.Contains(lower, "%2f") || strings.Contains(lower, "%2e") || strings.Contains(lower, "%5c") ||
		strings.Contains(raw, "\\") || hasDotSegment(t.Path) {
		return false
	}
	pp := strings.TrimSuffix(p.Path, "/")
	if pp == "" {
		return true
	}
	tp := t.Path
	return tp == pp || strings.HasPrefix(tp, pp+"/")
}

func hasDotSegment(path string) bool {
	for seg := range strings.SplitSeq(path, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// PermissionSet is the set of permissions granted to a plugin. The zero
// value grants nothing.
type PermissionSet struct {
	perms []Permission
}

// ParsePermissions parses a list of permission strings. It reports every
// invalid entry; duplicates are kept once.
func ParsePermissions(list []string) (PermissionSet, error) {
	var (
		set  PermissionSet
		errs []string
	)
	for _, s := range list {
		p, err := ParsePermission(s)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%q", clip(s)))
			continue
		}
		if !slices.Contains(set.perms, p) {
			set.perms = append(set.perms, p)
		}
	}
	if len(errs) > 0 {
		return set, fmt.Errorf("protocol: invalid permissions: %s", strings.Join(errs, ", "))
	}
	return set, nil
}

// Permissions returns the permissions of the set, in grant order.
func (s PermissionSet) Permissions() []Permission { return slices.Clone(s.perms) }

// Strings returns the permissions in their string form, in grant order.
func (s PermissionSet) Strings() []string {
	out := make([]string, len(s.perms))
	for i, p := range s.perms {
		out[i] = p.String()
	}
	return out
}

// Has reports whether the set contains at least one permission of the given
// kind, whatever its resource, URL or path.
func (s PermissionSet) Has(kind PermissionKind) bool {
	return slices.ContainsFunc(s.perms, func(p Permission) bool { return p.Kind == kind })
}

// Allows reports whether the set authorizes calling method on resource
// (see [Permission.Allows]). Methods that need no permission (storage/*,
// k8s/unwatch, lifecycle, hooks) are always allowed.
func (s PermissionSet) Allows(method, resource string) bool {
	if RequiredPermission(method, resource) == "" {
		return true
	}
	return slices.ContainsFunc(s.perms, func(p Permission) bool { return p.Allows(method, resource) })
}

// Check is Allows returning an error: nil when allowed, otherwise an
// [*Error] with [CodePermissionDenied] whose data names the missing
// permission. Hosts call it first thing in every host API method.
func (s PermissionSet) Check(method, resource string) error {
	if s.Allows(method, resource) {
		return nil
	}
	need := RequiredPermission(method, resource)
	return Errorf(CodePermissionDenied, "%s requires permission %s", method, need).
		WithData(ErrorData{Permission: need})
}

// CanRead reports whether the plugin may read objects of the kind; hosts
// use it to decide whether hook params carry object content.
func (s PermissionSet) CanRead(kind string) bool { return s.Allows(MethodK8sGet, kind) }

// RevealSecret reports whether the values of Secrets of the given type may
// be sent unmasked (k8s:secrets, or k8s:secrets:type=<type>, granted). Even
// then the plugin needs k8s:read:secrets (or k8s:read:*) to read Secrets at
// all.
func (s PermissionSet) RevealSecret(secretType string) bool {
	return slices.ContainsFunc(s.perms, func(p Permission) bool {
		return p.Kind == PermK8sSecrets && (p.SecretType == "" || p.SecretType == secretType)
	})
}

// RevealsSecrets reports whether the values of at least one type of Secret
// may be sent unmasked.
func (s PermissionSet) RevealsSecrets() bool { return s.Has(PermK8sSecrets) }

// RequiredPermission returns the permission string a call needs, "" when
// none: "k8s:read:pods" for k8s/list on pods, "network:<url>" for
// ui/openURL and net/fetch (any network permission whose prefix covers the URL).
func RequiredPermission(method, resource string) string {
	switch method {
	case MethodK8sList, MethodK8sGet, MethodK8sWatch:
		return "k8s:read:" + resource
	case MethodK8sApply, MethodK8sPatch, MethodK8sDelete:
		return "k8s:write:" + resource
	case MethodK8sExec:
		return "k8s:exec"
	case MethodK8sLogs:
		return "k8s:logs"
	case MethodK8sProxy:
		return proxyPrefix + resource
	case MethodUIOpenURL, MethodNetFetch:
		return "network:" + resource
	case MethodClipboardWrite:
		return "clipboard"
	case MethodUINotify:
		return "ui:notify"
	case MethodUIConfirm:
		return "ui:confirm"
	default:
		return ""
	}
}
