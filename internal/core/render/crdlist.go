package render

import (
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// crdListRenderer renders the CustomResourceDefinition list itself. CRDs are
// read as unstructured objects (the apiextensions types are not a
// dependency); typed objects are converted.
type crdListRenderer struct{}

// Columns implements Renderer.
func (crdListRenderer) Columns() []Column { return crdListColumns() }

func crdListColumns() []Column {
	return []Column{
		nameColumn(),
		column("group", "GROUP", 10, 1),
		column("version", "VERSION", 7, 0),
		column("scope", "SCOPE", 10, 0),
		createdAtColumn(),
		wideColumn(column("kind", "KIND", 10, 1)),
		wideColumn(column("versions", "VERSIONS", 10, 1)),
		wideColumn(ageColumn()),
	}
}

// crdInfo is what the list shows of a CRD.
type crdInfo struct {
	group, kind, scope string
	storage            string   // storage version
	served             []string // served versions
	established        Health
}

func readCRD(obj map[string]any) crdInfo {
	var c crdInfo
	c.group, _, _ = unstructured.NestedString(obj, "spec", "group")
	c.kind, _, _ = unstructured.NestedString(obj, "spec", "names", "kind")
	c.scope, _, _ = unstructured.NestedString(obj, "spec", "scope")
	versions, _, _ := unstructured.NestedSlice(obj, "spec", "versions")
	for _, v := range versions {
		vm, ok := v.(map[string]any)
		if !ok {
			continue
		}
		name, _ := vm["name"].(string)
		if served, _ := vm["served"].(bool); served {
			c.served = append(c.served, name)
		}
		if storage, _ := vm["storage"].(bool); storage {
			c.storage = name
		}
	}
	c.established = HealthWarn
	conds, _, _ := unstructured.NestedSlice(obj, "status", "conditions")
	for _, x := range conds {
		cm, ok := x.(map[string]any)
		if !ok {
			continue
		}
		switch {
		case cm["type"] == "NamesAccepted" && cm["status"] == "False":
			c.established = HealthBad
		case cm["type"] == "Established" && cm["status"] == "True" && c.established != HealthBad:
			c.established = HealthOK
		}
	}
	return c
}

// Row implements Renderer.
func (crdListRenderer) Row(obj runtime.Object, now time.Time) Row {
	content, ok := unstructuredContent(obj)
	m, okm := accessor(obj)
	if !ok || !okm {
		return fallbackRow(obj, crdListColumns(), now)
	}
	c := readCRD(content)
	row := baseRow(m, 8)
	row.Cells = append(row.Cells,
		Text(m.GetName()),
		Text(c.group),
		Text(c.storage),
		Text(c.scope),
		createdAtCell(m),
		Text(c.kind),
		Text(strings.Join(c.served, ",")),
		ageCell(row.Created, now),
	)
	row.Health = c.established
	return row
}

// Details implements Renderer.
func (crdListRenderer) Details(obj runtime.Object) Details {
	content, ok := unstructuredContent(obj)
	m, okm := accessor(obj)
	if !ok || !okm {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(m)...)
	c := readCRD(content)
	var spec fields
	spec.add("Group", c.group)
	spec.add("Kind", c.kind)
	plural, _, _ := unstructured.NestedString(content, "spec", "names", "plural")
	singular, _, _ := unstructured.NestedString(content, "spec", "names", "singular")
	spec.add("Plural", plural)
	spec.add("Singular", singular)
	short, _, _ := unstructured.NestedStringSlice(content, "spec", "names", "shortNames")
	spec.add("Short names", strings.Join(short, ", "))
	cats, _, _ := unstructured.NestedStringSlice(content, "spec", "names", "categories")
	spec.add("Categories", strings.Join(cats, ", "))
	spec.add("Scope", c.scope)
	if strategy, _, _ := unstructured.NestedString(content, "spec", "conversion", "strategy"); strategy != "" {
		spec.add("Conversion", strategy)
	}
	b.section("Spec", spec)

	var vf fields
	versions, _, _ := unstructured.NestedSlice(content, "spec", "versions")
	for _, v := range versions {
		vm, ok := v.(map[string]any)
		if !ok {
			continue
		}
		name, _ := vm["name"].(string)
		served, _ := vm["served"].(bool)
		storage, _ := vm["storage"].(bool)
		deprecated, _ := vm["deprecated"].(bool)
		cols, _ := vm["additionalPrinterColumns"].([]any)
		val := "served=" + strconv.FormatBool(served) + " storage=" + strconv.FormatBool(storage)
		if len(cols) > 0 {
			val += " columns=" + strconv.Itoa(len(cols))
		}
		h := HealthUnknown
		if deprecated {
			val += " (deprecated)"
			h = HealthWarn
		}
		vf.addField(Field{Key: name, Value: val, Health: h})
	}
	b.section("Versions", vf)
	b.add(unstructuredStatusSections(map[string]any{"status": content["status"]})...)
	return b.details()
}
