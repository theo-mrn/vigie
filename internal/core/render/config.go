package render

import (
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// --- ConfigMaps ------------------------------------------------------------

type configMapRenderer struct{}

// Columns implements Renderer.
func (configMapRenderer) Columns() []Column { return configMapColumns() }

func configMapColumns() []Column {
	return []Column{nameColumn(), numColumn("data", "DATA", 4), ageColumn()}
}

// Row implements Renderer.
func (configMapRenderer) Row(obj runtime.Object, now time.Time) Row {
	cm, ok := asTyped[corev1.ConfigMap](obj)
	if !ok {
		return fallbackRow(obj, configMapColumns(), now)
	}
	row := baseRow(&cm.ObjectMeta, 3)
	row.Cells = append(row.Cells, Text(cm.Name), intCell(len(cm.Data)+len(cm.BinaryData)), ageCell(row.Created, now))
	return row
}

// Details implements Renderer: keys and sizes (values are in the YAML view).
func (configMapRenderer) Details(obj runtime.Object) Details {
	cm, ok := asTyped[corev1.ConfigMap](obj)
	if !ok {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(&cm.ObjectMeta)...)
	var data fields
	for _, k := range sortedKeys(cm.Data) {
		data.addField(Field{Key: k, Value: byteSize(len(cm.Data[k])), Attr: AttrMuted})
	}
	for _, k := range sortedKeys(cm.BinaryData) {
		data.addField(Field{Key: k, Value: byteSize(len(cm.BinaryData[k])) + " (binary)", Attr: AttrMuted})
	}
	b.section("Data", data)
	if cm.Immutable != nil && *cm.Immutable {
		b.section("Spec", fields{{Key: "Immutable", Value: "True"}})
	}
	return b.details()
}

func byteSize(n int) string {
	if n == 1 {
		return "1 byte"
	}
	return strconv.Itoa(n) + " bytes"
}

// --- Secrets ---------------------------------------------------------------

type secretRenderer struct{}

// Columns implements Renderer.
func (secretRenderer) Columns() []Column { return secretColumns() }

func secretColumns() []Column {
	return []Column{nameColumn(), column("type", "TYPE", 10, 2), numColumn("data", "DATA", 4), ageColumn()}
}

// secretKeyCount counts the keys of a Secret (data and stringData) without
// looking at any value.
func secretKeyCount(s *corev1.Secret) int {
	n := len(s.Data)
	for k := range s.StringData {
		if _, dup := s.Data[k]; !dup {
			n++
		}
	}
	return n
}

// Row implements Renderer.
func (secretRenderer) Row(obj runtime.Object, now time.Time) Row {
	s, ok := asTyped[corev1.Secret](obj)
	if !ok {
		return fallbackRow(obj, secretColumns(), now)
	}
	row := baseRow(&s.ObjectMeta, 4)
	row.Cells = append(row.Cells, Text(s.Name), Text(string(s.Type)), intCell(secretKeyCount(s)), ageCell(row.Created, now))
	return row
}

// Details implements Renderer. Values are never shown: each key is listed
// with MaskedValue and, when the cache still holds it, the value size. Data
// fields are marked SecretKey so the UI may reveal or copy one on explicit
// request (§7.4).
func (secretRenderer) Details(obj runtime.Object) Details {
	s, ok := asTyped[corev1.Secret](obj)
	if !ok {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(&s.ObjectMeta)...)
	var spec fields
	spec.add("Type", string(s.Type))
	if sa := s.Annotations[corev1.ServiceAccountNameKey]; sa != "" {
		spec.addLink("Service account", sa, ref(resource.ServiceAccounts.ID(), s.Namespace, sa))
	}
	if s.Immutable != nil && *s.Immutable {
		spec.add("Immutable", "True")
	}
	b.section("Spec", spec)

	data := make(fields, 0, secretKeyCount(s))
	for _, k := range sortedKeys(s.Data) {
		data.addField(Field{Key: k, Value: maskedSize(len(s.Data[k])), Attr: AttrMuted, SecretKey: true})
	}
	for _, k := range sortedKeys(s.StringData) {
		if _, dup := s.Data[k]; dup {
			continue
		}
		data.addField(Field{Key: k, Value: maskedSize(len(s.StringData[k])), Attr: AttrMuted, SecretKey: true})
	}
	b.section("Data", data)
	return b.details()
}

func maskedSize(n int) string {
	if n == 0 {
		return MaskedValue
	}
	return MaskedValue + " (" + byteSize(n) + ")"
}

// --- ServiceAccounts -------------------------------------------------------

type serviceAccountRenderer struct{}

// Columns implements Renderer.
func (serviceAccountRenderer) Columns() []Column { return serviceAccountColumns() }

func serviceAccountColumns() []Column {
	return []Column{nameColumn(), numColumn("secrets", "SECRETS", 7), ageColumn()}
}

// Row implements Renderer.
func (serviceAccountRenderer) Row(obj runtime.Object, now time.Time) Row {
	sa, ok := asTyped[corev1.ServiceAccount](obj)
	if !ok {
		return fallbackRow(obj, serviceAccountColumns(), now)
	}
	row := baseRow(&sa.ObjectMeta, 3)
	row.Cells = append(row.Cells, Text(sa.Name), intCell(len(sa.Secrets)), ageCell(row.Created, now))
	return row
}

// Details implements Renderer.
func (serviceAccountRenderer) Details(obj runtime.Object) Details {
	sa, ok := asTyped[corev1.ServiceAccount](obj)
	if !ok {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(&sa.ObjectMeta)...)
	var spec fields
	if sa.AutomountServiceAccountToken != nil {
		h := HealthUnknown
		if *sa.AutomountServiceAccountToken {
			h = HealthWarn
		}
		spec.addHealth("Automount token", boolText(*sa.AutomountServiceAccountToken), h)
	}
	for _, s := range sa.Secrets {
		ns := s.Namespace
		if ns == "" {
			ns = sa.Namespace
		}
		spec.addLink("Secret", s.Name, ref(resource.Secrets.ID(), ns, s.Name))
	}
	for _, s := range sa.ImagePullSecrets {
		spec.addLink("Image pull secret", s.Name, ref(resource.Secrets.ID(), sa.Namespace, s.Name))
	}
	b.section("Spec", spec)
	return b.details()
}
