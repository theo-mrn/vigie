package render

import (
	"slices"
	"strings"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

func createdAtColumn() Column { return column("created-at", "CREATED AT", 20, 0) }

func createdAtCell(m metav1.Object) Cell {
	return Cell{Text: formatTime(m.GetCreationTimestamp().Time)}
}

// --- Roles / ClusterRoles ----------------------------------------------------

// roleRenderer renders Roles and ClusterRoles (NAME, CREATED AT like kubectl).
type roleRenderer struct{ cluster bool }

// Columns implements Renderer.
func (roleRenderer) Columns() []Column { return roleColumns() }

func roleColumns() []Column { return []Column{nameColumn(), createdAtColumn()} }

// Row implements Renderer.
func (r roleRenderer) Row(obj runtime.Object, now time.Time) Row {
	var m *metav1.ObjectMeta
	if r.cluster {
		cr, ok := asTyped[rbacv1.ClusterRole](obj)
		if !ok {
			return fallbackRow(obj, roleColumns(), now)
		}
		m = &cr.ObjectMeta
	} else {
		role, ok := asTyped[rbacv1.Role](obj)
		if !ok {
			return fallbackRow(obj, roleColumns(), now)
		}
		m = &role.ObjectMeta
	}
	row := baseRow(m, 2)
	row.Cells = append(row.Cells, Text(m.Name), createdAtCell(m))
	return row
}

// Details implements Renderer.
func (r roleRenderer) Details(obj runtime.Object) Details {
	var b detailsBuilder
	if r.cluster {
		cr, ok := asTyped[rbacv1.ClusterRole](obj)
		if !ok {
			return genericDetails(obj)
		}
		b.add(metadataSections(&cr.ObjectMeta)...)
		if ar := cr.AggregationRule; ar != nil {
			var f fields
			for _, s := range ar.ClusterRoleSelectors {
				f.addAttr("Selector", metav1.FormatLabelSelector(&s), AttrCode)
			}
			b.section("Aggregation", f)
		}
		b.section("Rules", ruleFields(cr.Rules))
		return b.details()
	}
	role, ok := asTyped[rbacv1.Role](obj)
	if !ok {
		return genericDetails(obj)
	}
	b.add(metadataSections(&role.ObjectMeta)...)
	b.section("Rules", ruleFields(role.Rules))
	return b.details()
}

// ruleFields lists policy rules: key = verbs, value = what they apply to.
// Wildcards are flagged (Warn, Bad for verbs and resources both "*").
func ruleFields(rules []rbacv1.PolicyRule) fields {
	f := make(fields, 0, len(rules))
	for _, r := range rules {
		verbs := strings.Join(r.Verbs, ",")
		var target []string
		if len(r.Resources) > 0 {
			groups := make([]string, len(r.APIGroups))
			for i, g := range r.APIGroups {
				if g == "" {
					g = "core"
				}
				groups[i] = g
			}
			t := strings.Join(r.Resources, ",")
			if len(groups) > 0 {
				t += " [" + strings.Join(groups, ",") + "]"
			}
			target = append(target, t)
		}
		if len(r.ResourceNames) > 0 {
			target = append(target, "names: "+strings.Join(r.ResourceNames, ","))
		}
		if len(r.NonResourceURLs) > 0 {
			target = append(target, "urls: "+strings.Join(r.NonResourceURLs, ","))
		}
		h := HealthUnknown
		wildVerb := slices.Contains(r.Verbs, "*")
		wildRes := slices.Contains(r.Resources, "*")
		switch {
		case wildVerb && wildRes:
			h = HealthBad
		case wildVerb || wildRes || slices.Contains(r.Verbs, "escalate") || slices.Contains(r.Verbs, "bind") || slices.Contains(r.Verbs, "impersonate"):
			h = HealthWarn
		}
		f.addField(Field{Key: verbs, Value: strings.Join(target, " "), Health: h, Attr: AttrCode})
	}
	return f
}

// --- RoleBindings / ClusterRoleBindings -----------------------------------

// bindingRenderer renders RoleBindings and ClusterRoleBindings.
type bindingRenderer struct{ cluster bool }

// Columns implements Renderer.
func (bindingRenderer) Columns() []Column { return bindingColumns() }

func bindingColumns() []Column {
	return []Column{
		nameColumn(),
		column("role", "ROLE", 15, 2),
		ageColumn(),
		wideColumn(column("users", "USERS", 8, 1)),
		wideColumn(column("groups", "GROUPS", 8, 1)),
		wideColumn(column("serviceaccounts", "SERVICEACCOUNTS", 15, 1)),
	}
}

// subjectsStrings splits subjects like kubectl (service accounts as ns/name).
func subjectsStrings(subjects []rbacv1.Subject) (users, groups, sas []string) {
	for _, s := range subjects {
		switch s.Kind {
		case rbacv1.ServiceAccountKind:
			sas = append(sas, s.Namespace+"/"+s.Name)
		case rbacv1.UserKind:
			users = append(users, s.Name)
		case rbacv1.GroupKind:
			groups = append(groups, s.Name)
		}
	}
	return users, groups, sas
}

func (r bindingRenderer) binding(obj runtime.Object) (*metav1.ObjectMeta, rbacv1.RoleRef, []rbacv1.Subject, bool) {
	if r.cluster {
		b, ok := asTyped[rbacv1.ClusterRoleBinding](obj)
		if !ok {
			return nil, rbacv1.RoleRef{}, nil, false
		}
		return &b.ObjectMeta, b.RoleRef, b.Subjects, true
	}
	b, ok := asTyped[rbacv1.RoleBinding](obj)
	if !ok {
		return nil, rbacv1.RoleRef{}, nil, false
	}
	return &b.ObjectMeta, b.RoleRef, b.Subjects, true
}

// Row implements Renderer.
func (r bindingRenderer) Row(obj runtime.Object, now time.Time) Row {
	m, roleRef, subjects, ok := r.binding(obj)
	if !ok {
		return fallbackRow(obj, bindingColumns(), now)
	}
	users, groups, sas := subjectsStrings(subjects)
	row := baseRow(m, 6)
	row.Cells = append(row.Cells,
		Text(m.Name),
		Text(roleRef.Kind+"/"+roleRef.Name),
		ageCell(row.Created, now),
		Text(strings.Join(users, ", ")),
		Text(strings.Join(groups, ", ")),
		Text(strings.Join(sas, ", ")),
	)
	return row
}

// Details implements Renderer.
func (r bindingRenderer) Details(obj runtime.Object) Details {
	m, roleRef, subjects, ok := r.binding(obj)
	if !ok {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(m)...)
	var role fields
	roleKind, roleNS := resource.Roles.ID(), m.Namespace
	if roleRef.Kind == "ClusterRole" {
		roleKind, roleNS = resource.ClusterRoles.ID(), ""
	}
	h := HealthUnknown
	if roleRef.Kind == "ClusterRole" && roleRef.Name == "cluster-admin" {
		h = HealthWarn
	}
	role.addField(Field{Key: "Role", Value: roleRef.Kind + "/" + roleRef.Name, Health: h, Link: ref(roleKind, roleNS, roleRef.Name)})
	b.section("Role", role)
	var subj fields
	for _, s := range subjects {
		subj.addField(subjectField(s, m.Namespace))
	}
	b.section("Subjects", subj)
	return b.details()
}

// subjectField renders one binding subject with a link the UI can follow:
// ServiceAccounts link to the serviceaccounts object (an empty subject
// namespace defaults to the binding's namespace, as the API server does
// for RoleBindings; a ClusterRoleBinding subject without namespace is
// invalid and gets no link), Users and Groups to the resource.SubjectUser
// and resource.SubjectGroup pseudo-kinds (cluster-wide, no namespace).
func subjectField(s rbacv1.Subject, bindingNS string) Field {
	switch s.Kind {
	case rbacv1.ServiceAccountKind:
		ns := s.Namespace
		if ns == "" {
			ns = bindingNS
		}
		if ns == "" {
			return Field{Key: s.Kind, Value: s.Name}
		}
		return Field{Key: s.Kind, Value: ns + "/" + s.Name, Link: ref(resource.ServiceAccounts.ID(), ns, s.Name)}
	case rbacv1.UserKind:
		return Field{Key: s.Kind, Value: s.Name, Link: ref(resource.SubjectUser, "", s.Name)}
	case rbacv1.GroupKind:
		return Field{Key: s.Kind, Value: s.Name, Link: ref(resource.SubjectGroup, "", s.Name)}
	default:
		return Field{Key: s.Kind, Value: s.Name}
	}
}
