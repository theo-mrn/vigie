// Package resource describes the resource types Vigie can display:
// built-in kinds and CRDs, all registered in a single Registry fed by the
// discovery API (ARCHITECTURE.md §5.2).
package resource

import (
	"context"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// Kind is a displayable resource type (built-in or CRD).
type Kind struct {
	GVR        schema.GroupVersionResource
	GVK        schema.GroupVersionKind
	Namespaced bool
	// Aliases are the short names usable in the palette and with ":xxx"
	// (k9s compatibility): "po", "deploy", "svc"…
	Aliases []string
	// Verbs come from discovery: list, watch, get, delete, patch…
	Verbs []string
	// Singular is the lower-case singular name ("pod"). Optional.
	Singular string
	// CRD is true for custom resources (rendered from additionalPrinterColumns).
	CRD bool
}

// ID is the stable identifier of the kind, as kubectl spells it:
// "pods" for the core group, "deployments.apps", "applications.argoproj.io".
// The version is deliberately left out: it is what plugins and config refer to.
func (k Kind) ID() string {
	if k.GVR.Group == "" {
		return k.GVR.Resource
	}
	return k.GVR.Resource + "." + k.GVR.Group
}

// Title is the display name: the Kind in plural form ("Pods", "Deployments").
func (k Kind) Title() string {
	if k.GVK.Kind == "" {
		return k.GVR.Resource
	}
	return Pluralize(k.GVK.Kind)
}

// Can reports whether discovery lists the verb for this kind.
// A kind with no verb information is assumed to support everything.
func (k Kind) Can(verb string) bool {
	if len(k.Verbs) == 0 {
		return true
	}
	return slices.Contains(k.Verbs, verb)
}

// Matches reports whether s names this kind (ID, resource, singular, kind or alias),
// case-insensitively.
func (k Kind) Matches(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return false
	}
	if strings.EqualFold(s, k.ID()) || s == k.GVR.Resource || strings.EqualFold(s, k.Singular) ||
		strings.EqualFold(s, k.GVK.Kind) {
		return true
	}
	for _, a := range k.Aliases {
		if strings.EqualFold(s, a) {
			return true
		}
	}
	return false
}

// Pluralize turns a Kind name into its display plural ("Ingress" → "Ingresses").
func Pluralize(kind string) string {
	switch {
	case kind == "":
		return ""
	case strings.HasSuffix(kind, "s"), strings.HasSuffix(kind, "x"), strings.HasSuffix(kind, "ch"),
		strings.HasSuffix(kind, "sh"):
		return kind + "es"
	case strings.HasSuffix(kind, "y") && len(kind) > 1 && !strings.ContainsRune("aeiou", rune(kind[len(kind)-2])):
		return kind[:len(kind)-1] + "ies"
	default:
		return kind + "s"
	}
}

// Pseudo-kinds of Ref for RBAC subjects that are not API objects.
const (
	SubjectUser  = "subject.user"
	SubjectGroup = "subject.group"
)

// Ref points at one object. It is serializable (the kind is its ID) so it can
// travel to plugins and to the audit log unchanged.
type Ref struct {
	Kind      string    `json:"kind"` // Kind.ID(): "pods", "deployments.apps"…
	Namespace string    `json:"namespace,omitempty"`
	Name      string    `json:"name"`
	UID       types.UID `json:"uid,omitempty"`
}

// String renders the ref as kind/namespace/name.
func (r Ref) String() string {
	if r.Namespace == "" {
		return r.Kind + "/" + r.Name
	}
	return r.Kind + "/" + r.Namespace + "/" + r.Name
}

// Registry is the single source of displayable kinds for a session.
type Registry interface {
	// All returns every known kind, sorted by Title.
	All() []Kind
	// Lookup resolves an alias, resource name, kind name or ID.
	Lookup(aliasOrName string) (Kind, bool)
	// ByID returns the kind with this exact ID.
	ByID(id string) (Kind, bool)
	// ListOnly returns a kind that can be listed but not watched, by exact
	// ID ("pods.metrics.k8s.io"); no other method returns those.
	ListOnly(id string) (Kind, bool)
	// Refresh re-runs discovery (new CRDs).
	Refresh(ctx context.Context) error
}
