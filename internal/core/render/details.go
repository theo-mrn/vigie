package render

import (
	"slices"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// fields accumulates the fields of a section. Empty values are skipped so
// sections only show what the object actually sets.
type fields []Field

func (f *fields) add(key, value string) {
	if value != "" {
		*f = append(*f, Field{Key: key, Value: value})
	}
}

func (f *fields) addAttr(key, value string, attr Attr) {
	if value != "" {
		*f = append(*f, Field{Key: key, Value: value, Attr: attr})
	}
}

func (f *fields) addHealth(key, value string, h Health) {
	if value != "" {
		*f = append(*f, Field{Key: key, Value: value, Health: h})
	}
}

func (f *fields) addLink(key, value string, link *resource.Ref) {
	if value != "" {
		*f = append(*f, Field{Key: key, Value: value, Link: link})
	}
}

func (f *fields) addField(field Field) { *f = append(*f, field) }

// detailsBuilder collects non-empty sections.
type detailsBuilder struct {
	sections []Section
}

func (b *detailsBuilder) section(title string, f fields) {
	if len(f) > 0 {
		b.sections = append(b.sections, Section{Title: title, Fields: f})
	}
}

func (b *detailsBuilder) add(s ...Section) {
	for _, sec := range s {
		if len(sec.Fields) > 0 {
			b.sections = append(b.sections, sec)
		}
	}
}

func (b *detailsBuilder) details() Details { return Details{Sections: b.sections} }

// metadataSections returns the Metadata, Labels and Annotations sections
// common to every object.
func metadataSections(m metav1.Object) []Section {
	var meta fields
	meta.addAttr("Name", m.GetName(), AttrEmphasis)
	if ns := m.GetNamespace(); ns != "" {
		meta.addLink("Namespace", ns, ref(resource.Namespaces.ID(), "", ns))
	}
	meta.addAttr("UID", string(m.GetUID()), AttrCode|AttrMuted)
	meta.add("Created", formatTime(m.GetCreationTimestamp().Time))
	if dt := m.GetDeletionTimestamp(); dt != nil {
		meta.addHealth("Terminating since", formatTime(dt.Time), HealthWarn)
	}
	if g := m.GetGeneration(); g > 0 {
		meta.addAttr("Generation", strconv.FormatInt(g, 10), AttrMuted)
	}
	meta.addAttr("Resource version", m.GetResourceVersion(), AttrMuted)
	for _, o := range m.GetOwnerReferences() {
		key := "Owner"
		if o.Controller != nil && *o.Controller {
			key = "Controlled by"
		}
		ns := m.GetNamespace()
		meta.addLink(key, o.Kind+"/"+o.Name, ref(kindIDFor(o.APIVersion, o.Kind), ns, o.Name))
	}
	if fin := m.GetFinalizers(); len(fin) > 0 {
		meta.addAttr("Finalizers", strings.Join(fin, ", "), AttrCode)
	}
	out := []Section{{Title: "Metadata", Fields: meta}}
	if s := mapSection("Labels", m.GetLabels(), nil); len(s.Fields) > 0 {
		out = append(out, s)
	}
	if s := mapSection("Annotations", m.GetAnnotations(), func(k string) bool { return k == lastApplied }); len(s.Fields) > 0 {
		out = append(out, s)
	}
	return out
}

// mapSection lists a string map sorted by key, skipping keys for which skip
// returns true.
func mapSection(title string, m map[string]string, skip func(string) bool) Section {
	keys := sortedKeys(m)
	f := make(fields, 0, len(keys))
	for _, k := range keys {
		if skip != nil && skip(k) {
			continue
		}
		f.addField(Field{Key: k, Value: m[k], Attr: AttrCode})
	}
	return Section{Title: title, Fields: f}
}

func sortedKeys[K ~string, V any](m map[K]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, string(k))
	}
	slices.Sort(keys)
	return keys
}

// formatMap renders "k=v,k2=v2" sorted by key ("<none>" when empty).
func formatMap(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	keys := sortedKeys(m)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(m[k])
	}
	return b.String()
}

// cond is a condition of any API type, reduced to what the panel shows.
type cond struct {
	Type, Status, Reason, Message string
}

// conditionsSection renders conditions with their health.
func conditionsSection(conds []cond) Section {
	f := make(fields, 0, len(conds))
	for _, c := range conds {
		v := c.Status
		if c.Reason != "" {
			v += " (" + c.Reason + ")"
		}
		if c.Message != "" {
			v += ": " + c.Message
		}
		f.addField(Field{Key: c.Type, Value: v, Health: conditionHealth(c.Type, c.Status)})
	}
	return Section{Title: "Conditions", Fields: f}
}

// negativeCondition reports whether True means a problem for this
// condition type (node pressures, ReplicaFailure, Failed…).
func negativeCondition(t string) bool {
	switch t {
	case "MemoryPressure", "DiskPressure", "PIDPressure", "NetworkUnavailable",
		"ReplicaFailure", "Failed", "FailureTarget", "Stalled", "Degraded",
		"KernelDeadlock", "ReadonlyFilesystem", "FrequentKubeletRestart",
		"FrequentDockerRestart", "FrequentContainerdRestart", "CorruptDockerOverlay2",
		"DisruptionTarget", "Error",
		"NoPodsMatched", "ConfigUnsupported", "ConfigDeprecated", "LowConfidence":
		return true
	}
	return strings.HasPrefix(t, "Namespace") // NamespaceDeletion*Failure, Namespace*Remaining
}

// conditionHealth maps a condition to a health: True is good for positive
// types (Ready, Available) and bad for negative ones (DiskPressure).
func conditionHealth(t, status string) Health {
	switch t {
	case "Complete", "SuccessCriteriaMet":
		if status == "True" {
			return HealthDone
		}
		return HealthUnknown
	case "Suspended", "ScalingLimited", "FetchingHistory":
		if status == "True" {
			return HealthWarn
		}
		return HealthUnknown
	}
	neg := negativeCondition(t)
	switch status {
	case "True":
		if neg {
			return HealthBad
		}
		return HealthOK
	case "False":
		if neg {
			return HealthOK
		}
		return HealthBad
	case "Unknown":
		return HealthWarn
	}
	return HealthUnknown
}
