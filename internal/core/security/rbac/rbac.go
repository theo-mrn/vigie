// Package rbac is Vigie's local RBAC analysis (ARCHITECTURE.md §7.1): who
// can do what, everything a subject can do, and dangerous permissions
// reported as security findings. It is pure: it works on Roles,
// ClusterRoles and their bindings handed over by the engine (a Snapshot),
// and converts SelfSubjectRulesReview results the engine fetched itself.
package rbac

import (
	"fmt"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Snapshot is the RBAC state of a cluster at one point in time. Nil entries
// are ignored.
type Snapshot struct {
	Roles               []*rbacv1.Role
	ClusterRoles        []*rbacv1.ClusterRole
	RoleBindings        []*rbacv1.RoleBinding
	ClusterRoleBindings []*rbacv1.ClusterRoleBinding
}

// Lister gives access to the RBAC objects of the engine cache (all
// namespaces). Implementations must not block on the network.
type Lister interface {
	Roles() ([]*rbacv1.Role, error)
	ClusterRoles() ([]*rbacv1.ClusterRole, error)
	RoleBindings() ([]*rbacv1.RoleBinding, error)
	ClusterRoleBindings() ([]*rbacv1.ClusterRoleBinding, error)
}

// SnapshotFrom reads every RBAC object from l.
func SnapshotFrom(l Lister) (Snapshot, error) {
	var s Snapshot
	var err error
	if s.Roles, err = l.Roles(); err != nil {
		return Snapshot{}, fmt.Errorf("list roles: %w", err)
	}
	if s.ClusterRoles, err = l.ClusterRoles(); err != nil {
		return Snapshot{}, fmt.Errorf("list clusterroles: %w", err)
	}
	if s.RoleBindings, err = l.RoleBindings(); err != nil {
		return Snapshot{}, fmt.Errorf("list rolebindings: %w", err)
	}
	if s.ClusterRoleBindings, err = l.ClusterRoleBindings(); err != nil {
		return Snapshot{}, fmt.Errorf("list clusterrolebindings: %w", err)
	}
	return s, nil
}

// SnapshotFromObjects sorts RBAC objects (typed or *unstructured.Unstructured
// with an RBAC kind) into a Snapshot. Other objects are ignored.
func SnapshotFromObjects(objs ...runtime.Object) (Snapshot, error) {
	var s Snapshot
	for i, o := range objs {
		if u, ok := o.(*unstructured.Unstructured); ok {
			typed, err := fromUnstructured(u)
			if err != nil {
				return Snapshot{}, fmt.Errorf("object #%d (%s %s): %w", i, u.GetKind(), u.GetName(), err)
			}
			o = typed
		}
		switch t := o.(type) {
		case *rbacv1.Role:
			s.Roles = append(s.Roles, t)
		case *rbacv1.ClusterRole:
			s.ClusterRoles = append(s.ClusterRoles, t)
		case *rbacv1.RoleBinding:
			s.RoleBindings = append(s.RoleBindings, t)
		case *rbacv1.ClusterRoleBinding:
			s.ClusterRoleBindings = append(s.ClusterRoleBindings, t)
		}
	}
	return s, nil
}

func fromUnstructured(u *unstructured.Unstructured) (runtime.Object, error) {
	if u.GroupVersionKind().Group != rbacv1.GroupName {
		return u, nil
	}
	var typed runtime.Object
	switch u.GetKind() {
	case "Role":
		typed = &rbacv1.Role{}
	case "ClusterRole":
		typed = &rbacv1.ClusterRole{}
	case "RoleBinding":
		typed = &rbacv1.RoleBinding{}
	case "ClusterRoleBinding":
		typed = &rbacv1.ClusterRoleBinding{}
	default:
		return u, nil
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.UnstructuredContent(), typed); err != nil {
		return nil, fmt.Errorf("convert to %s: %w", u.GetKind(), err)
	}
	return typed, nil
}

// Well-known groups every identity of a category belongs to.
const (
	GroupAuthenticated   = "system:authenticated"
	GroupUnauthenticated = "system:unauthenticated"
	GroupServiceAccounts = "system:serviceaccounts"
	// GroupServiceAccountsPrefix + namespace is the group of every
	// ServiceAccount of that namespace.
	GroupServiceAccountsPrefix = "system:serviceaccounts:"
	// UserAnonymous is the user name of unauthenticated requests.
	UserAnonymous = "system:anonymous"
	// ServiceAccountUserPrefix + "<ns>:<name>" is a ServiceAccount's user name.
	ServiceAccountUserPrefix = "system:serviceaccount:"
)

// Subject is a User, Group or ServiceAccount, as found in bindings.
type Subject struct {
	Kind      string `json:"kind"` // rbacv1.UserKind, rbacv1.GroupKind, rbacv1.ServiceAccountKind
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"` // ServiceAccounts only
}

// User returns a User subject.
func User(name string) Subject { return Subject{Kind: rbacv1.UserKind, Name: name} }

// Group returns a Group subject.
func Group(name string) Subject { return Subject{Kind: rbacv1.GroupKind, Name: name} }

// ServiceAccount returns a ServiceAccount subject.
func ServiceAccount(namespace, name string) Subject {
	return Subject{Kind: rbacv1.ServiceAccountKind, Namespace: namespace, Name: name}
}

// String renders "ServiceAccount tooling/deployer", "User alice", "Group devs".
func (s Subject) String() string {
	if s.Kind == rbacv1.ServiceAccountKind {
		return s.Kind + " " + s.Namespace + "/" + s.Name
	}
	return s.Kind + " " + s.Name
}

// Username is the name the API server authenticates the subject as
// ("system:serviceaccount:ns:name" for ServiceAccounts); "" for groups.
func (s Subject) Username() string {
	switch s.Kind {
	case rbacv1.ServiceAccountKind:
		return ServiceAccountUserPrefix + s.Namespace + ":" + s.Name
	case rbacv1.UserKind:
		return s.Name
	default:
		return ""
	}
}

// Ref returns the ServiceAccount object reference; ok is false for users and
// groups, which are not API objects.
func (s Subject) Ref() (resource.Ref, bool) {
	if s.Kind != rbacv1.ServiceAccountKind {
		return resource.Ref{}, false
	}
	return resource.Ref{Kind: resource.ServiceAccounts.ID(), Namespace: s.Namespace, Name: s.Name}, true
}

// Description explains who is behind well-known groups ("every
// ServiceAccount in namespace tooling"); "" for ordinary subjects.
func (s Subject) Description() string {
	if s.Kind != rbacv1.GroupKind {
		return ""
	}
	switch {
	case s.Name == GroupAuthenticated:
		return "every authenticated user and ServiceAccount"
	case s.Name == GroupUnauthenticated:
		return "anonymous requests"
	case s.Name == GroupServiceAccounts:
		return "every ServiceAccount in the cluster"
	case strings.HasPrefix(s.Name, GroupServiceAccountsPrefix):
		return "every ServiceAccount in namespace " + strings.TrimPrefix(s.Name, GroupServiceAccountsPrefix)
	case s.Name == "system:masters":
		return "cluster superusers (bypass RBAC)"
	}
	return ""
}

// normalize resolves a User named after a ServiceAccount into that
// ServiceAccount.
func (s Subject) normalize() Subject {
	if s.Kind == rbacv1.UserKind {
		if rest, ok := strings.CutPrefix(s.Name, ServiceAccountUserPrefix); ok {
			if ns, name, ok := strings.Cut(rest, ":"); ok && ns != "" && name != "" {
				return ServiceAccount(ns, name)
			}
		}
	}
	return s
}

func subjectFrom(s rbacv1.Subject, bindingNamespace string) Subject {
	out := Subject{Kind: s.Kind, Name: s.Name, Namespace: s.Namespace}
	if s.Kind == rbacv1.ServiceAccountKind && out.Namespace == "" {
		// The authorizer defaults a ServiceAccount subject to the binding's namespace.
		out.Namespace = bindingNamespace
	}
	if s.Kind != rbacv1.ServiceAccountKind {
		out.Namespace = ""
	}
	return out
}

func compareSubjects(a, b Subject) int {
	if c := strings.Compare(kindOrder(a.Kind), kindOrder(b.Kind)); c != 0 {
		return c
	}
	if c := strings.Compare(a.Namespace, b.Namespace); c != 0 {
		return c
	}
	return strings.Compare(a.Name, b.Name)
}

func kindOrder(k string) string {
	switch k {
	case rbacv1.ServiceAccountKind:
		return "0"
	case rbacv1.UserKind:
		return "1"
	case rbacv1.GroupKind:
		return "2"
	}
	return "3" + k
}
