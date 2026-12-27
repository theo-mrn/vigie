package render

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// --- EndpointSlices ----------------------------------------------------------

type endpointSliceRenderer struct{}

// Columns implements Renderer.
func (endpointSliceRenderer) Columns() []Column { return endpointSliceColumns() }

func endpointSliceColumns() []Column {
	return []Column{
		nameColumn(),
		column("addr-type", "ADDRESS TYPE", 12, 0),
		column("ports", "PORTS", 12, 1),
		column("endpoints", "ENDPOINTS", 20, 2),
		ageColumn(),
		wideColumn(column("service", "SERVICE", 16, 1)),
	}
}

// Row implements Renderer.
func (endpointSliceRenderer) Row(obj runtime.Object, now time.Time) Row {
	es, ok := asTyped[discoveryv1.EndpointSlice](obj)
	if !ok {
		return fallbackRow(obj, endpointSliceColumns(), now)
	}
	var ports []string
	for _, p := range es.Ports {
		portStr := ""
		if p.Port != nil {
			portStr = strconv.Itoa(int(*p.Port))
		}
		if p.Name != nil && *p.Name != "" {
			portStr = *p.Name + ":" + portStr
		}
		if p.Protocol != nil && *p.Protocol != "" && *p.Protocol != "TCP" {
			portStr += "/" + string(*p.Protocol)
		}
		if portStr != "" {
			ports = append(ports, portStr)
		}
	}
	ready, total := 0, 0
	var sample []string
	for i := range es.Endpoints {
		ep := &es.Endpoints[i]
		isReady := ep.Conditions.Ready == nil || *ep.Conditions.Ready
		for _, a := range ep.Addresses {
			total++
			if isReady {
				ready++
			}
			if len(sample) < 3 {
				sample = append(sample, a)
			}
		}
	}
	epText := ""
	if total > 0 {
		epText = fmt.Sprintf("%d/%d (%s)", ready, total, strings.Join(sample, ","))
		if total > len(sample) {
			epText = fmt.Sprintf("%d/%d (%s,+%d)", ready, total, strings.Join(sample, ","), total-len(sample))
		}
	}
	epCell := textOrNone(epText)
	health := HealthOK
	if total > 0 && ready == 0 {
		health = HealthWarn
		epCell.Health = HealthWarn
	} else if total == 0 {
		health = HealthUnknown
	}
	svc := es.Labels["kubernetes.io/service-name"]
	row := baseRow(&es.ObjectMeta, 6)
	row.Cells = append(row.Cells,
		Text(es.Name),
		textOrNone(string(es.AddressType)),
		textOrNone(strings.Join(ports, ",")),
		epCell,
		ageCell(row.Created, now),
		textOrNone(svc),
	)
	row.Health = health
	return row
}

// Details implements Renderer.
func (endpointSliceRenderer) Details(obj runtime.Object) Details {
	es, ok := asTyped[discoveryv1.EndpointSlice](obj)
	if !ok {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(&es.ObjectMeta)...)
	var sum fields
	if svc := es.Labels["kubernetes.io/service-name"]; svc != "" {
		sum.addLink("Service", svc, ref(resource.Services.ID(), es.Namespace, svc))
	}
	sum.add("Address type", string(es.AddressType))
	if len(es.Ports) > 0 {
		var ports []string
		for _, p := range es.Ports {
			s := ""
			if p.Port != nil {
				s = strconv.Itoa(int(*p.Port))
			}
			if p.Protocol != nil {
				s += "/" + string(*p.Protocol)
			}
			if p.Name != nil && *p.Name != "" {
				s = *p.Name + " (" + s + ")"
			}
			ports = append(ports, s)
		}
		sum.add("Ports", strings.Join(ports, ", "))
	}
	b.section("Slice", sum)

	var eps fields
	for _, ep := range es.Endpoints {
		state := "ready"
		h := HealthOK
		if ep.Conditions.Terminating != nil && *ep.Conditions.Terminating {
			state = "terminating"
			h = HealthWarn
		} else if ep.Conditions.Ready != nil && !*ep.Conditions.Ready {
			state = "not-ready"
			h = HealthWarn
		}
		label := strings.Join(ep.Addresses, ",") + " (" + state + ")"
		if ep.NodeName != nil && *ep.NodeName != "" {
			label += " @" + *ep.NodeName
		}
		if ep.TargetRef != nil && ep.TargetRef.Kind == "Pod" {
			eps.addLink(ep.TargetRef.Name, label, ref(resource.Pods.ID(), ep.TargetRef.Namespace, ep.TargetRef.Name))
		} else {
			eps.addHealth("Endpoint", label, h)
		}
	}
	b.section("Endpoints", eps)
	return b.details()
}

// --- Gateway API (unstructured CRDs) -----------------------------------------

type gatewayRenderer struct{}

// Columns implements Renderer.
func (gatewayRenderer) Columns() []Column { return gatewayColumns() }

func gatewayColumns() []Column {
	return []Column{
		nameColumn(),
		column("class", "CLASS", 14, 1),
		column("addresses", "ADDRESSES", 18, 2),
		column("listeners", "LISTENERS", 18, 2),
		column("programmed", "PROGRAMMED", 10, 0),
		ageColumn(),
	}
}

func gatewayHealth(conds []cond) (string, Health) {
	for _, wanted := range []string{"Programmed", "Accepted", "Ready"} {
		for _, c := range conds {
			if c.Type == wanted {
				switch c.Status {
				case "True":
					return "True", HealthOK
				case "False":
					return "False", HealthBad
				default:
					return c.Status, HealthWarn
				}
			}
		}
	}
	return "Unknown", HealthUnknown
}

// Row implements Renderer.
func (gatewayRenderer) Row(obj runtime.Object, now time.Time) Row {
	content, ok := unstructuredContent(obj)
	m, okm := accessor(obj)
	if !ok || !okm {
		return fallbackRow(obj, gatewayColumns(), now)
	}
	className, _, _ := unstructured.NestedString(content, "spec", "gatewayClassName")
	addrs := extractGatewayAddresses(content)
	listeners := extractGatewayListeners(content)
	progText, health := gatewayHealth(readConds(content))
	progCell := Text(progText)
	progCell.Health = health
	row := baseRow(m, 6)
	row.Cells = append(row.Cells,
		Text(m.GetName()),
		textOrNone(className),
		codeCell(strings.Join(addrs, ",")),
		textOrNone(listeners),
		progCell,
		ageCell(row.Created, now),
	)
	row.Health = health
	return row
}

// Details implements Renderer.
func (gatewayRenderer) Details(obj runtime.Object) Details {
	content, ok := unstructuredContent(obj)
	m, okm := accessor(obj)
	if !ok || !okm {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(m)...)
	var spec fields
	if className, _, _ := unstructured.NestedString(content, "spec", "gatewayClassName"); className != "" {
		spec.add("Gateway class", className)
	}
	if addrs := extractGatewayAddresses(content); len(addrs) > 0 {
		spec.addAttr("Addresses", strings.Join(addrs, ", "), AttrCode)
	}
	b.section("Gateway", spec)

	var lf fields
	rawListeners, _, _ := unstructured.NestedSlice(content, "spec", "listeners")
	for _, x := range rawListeners {
		lm, ok := x.(map[string]any)
		if !ok {
			continue
		}
		name, _ := lm["name"].(string)
		proto, _ := lm["protocol"].(string)
		port := nestedIntString(lm["port"])
		host, _ := lm["hostname"].(string)
		val := proto + ":" + port
		if host != "" {
			val += " (" + host + ")"
		}
		lf.add(name, val)
	}
	b.section("Listeners", lf)
	b.add(conditionsSection(readConds(content)))
	return b.details()
}

func extractGatewayAddresses(content map[string]any) []string {
	raw, _, _ := unstructured.NestedSlice(content, "status", "addresses")
	var out []string
	for _, x := range raw {
		if m, ok := x.(map[string]any); ok {
			if v, _ := m["value"].(string); v != "" {
				out = append(out, v)
			}
		}
	}
	return out
}

func extractGatewayListeners(content map[string]any) string {
	raw, _, _ := unstructured.NestedSlice(content, "spec", "listeners")
	if len(raw) == 0 {
		return ""
	}
	var parts []string
	for _, x := range raw {
		lm, ok := x.(map[string]any)
		if !ok {
			continue
		}
		proto, _ := lm["protocol"].(string)
		port := nestedIntString(lm["port"])
		s := proto + ":" + port
		if !slices.Contains(parts, s) {
			parts = append(parts, s)
		}
	}
	return fmt.Sprintf("%d (%s)", len(raw), strings.Join(parts, ","))
}

// --- HTTPRoute & GRPCRoute (unstructured CRDs) -------------------------------

type httpRouteRenderer struct{}
type grpcRouteRenderer struct{}

// Columns implements Renderer.
func (httpRouteRenderer) Columns() []Column { return routeColumns() }

// Columns implements Renderer.
func (grpcRouteRenderer) Columns() []Column { return routeColumns() }

func routeColumns() []Column {
	return []Column{
		nameColumn(),
		column("hostnames", "HOSTNAMES", 18, 2),
		column("parents", "PARENTS", 16, 1),
		column("backends", "BACKENDS", 18, 2),
		column("accepted", "ACCEPTED", 8, 0),
		ageColumn(),
	}
}

// Row implements Renderer.
func (httpRouteRenderer) Row(obj runtime.Object, now time.Time) Row {
	return renderRouteRow(obj, now)
}

// Row implements Renderer.
func (grpcRouteRenderer) Row(obj runtime.Object, now time.Time) Row {
	return renderRouteRow(obj, now)
}

// Details implements Renderer.
func (httpRouteRenderer) Details(obj runtime.Object) Details {
	return renderRouteDetails(obj, false)
}

// Details implements Renderer.
func (grpcRouteRenderer) Details(obj runtime.Object) Details {
	return renderRouteDetails(obj, true)
}

func renderRouteRow(obj runtime.Object, now time.Time) Row {
	content, ok := unstructuredContent(obj)
	m, okm := accessor(obj)
	if !ok || !okm {
		return fallbackRow(obj, routeColumns(), now)
	}
	hosts, _, _ := unstructured.NestedStringSlice(content, "spec", "hostnames")
	parents := extractRouteParents(content)
	backends := extractRouteBackends(content)
	accText, health := routeHealth(content)
	accCell := Text(accText)
	accCell.Health = health
	row := baseRow(m, 6)
	row.Cells = append(row.Cells,
		Text(m.GetName()),
		textOrNone(strings.Join(hosts, ",")),
		textOrNone(strings.Join(parents, ",")),
		textOrNone(strings.Join(backends, ",")),
		accCell,
		ageCell(row.Created, now),
	)
	row.Health = health
	return row
}

func renderRouteDetails(obj runtime.Object, isGRPC bool) Details {
	content, ok := unstructuredContent(obj)
	m, okm := accessor(obj)
	if !ok || !okm {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(m)...)

	var spec fields
	if hosts, _, _ := unstructured.NestedStringSlice(content, "spec", "hostnames"); len(hosts) > 0 {
		spec.addAttr("Hostnames", strings.Join(hosts, ", "), AttrCode)
	}
	rawParents, _, _ := unstructured.NestedSlice(content, "spec", "parentRefs")
	for _, x := range rawParents {
		pm, ok := x.(map[string]any)
		if !ok {
			continue
		}
		name, _ := pm["name"].(string)
		ns, _ := pm["namespace"].(string)
		if ns == "" {
			ns = m.GetNamespace()
		}
		label := ns + "/" + name
		if sec, _ := pm["sectionName"].(string); sec != "" {
			label += " (" + sec + ")"
		}
		spec.addLink("Parent Gateway", label, ref(resource.GatewayKindID, ns, name))
	}
	title := "HTTPRoute"
	if isGRPC {
		title = "GRPCRoute"
	}
	b.section(title, spec)

	rawRules, _, _ := unstructured.NestedSlice(content, "spec", "rules")
	for i, rx := range rawRules {
		rm, ok := rx.(map[string]any)
		if !ok {
			continue
		}
		var rf fields
		if matches, ok := rm["matches"].([]any); ok && len(matches) > 0 {
			var mp []string
			for _, mx := range matches {
				mm, ok := mx.(map[string]any)
				if !ok {
					continue
				}
				if isGRPC {
					if method, ok := mm["method"].(map[string]any); ok {
						svc, _ := method["service"].(string)
						meth, _ := method["method"].(string)
						mp = append(mp, svc+"/"+meth)
					}
				} else {
					var s string
					if meth, _ := mm["method"].(string); meth != "" {
						s = meth + " "
					}
					if path, ok := mm["path"].(map[string]any); ok {
						if v, _ := path["value"].(string); v != "" {
							s += v
						}
					}
					if s != "" {
						mp = append(mp, s)
					}
				}
			}
			if len(mp) > 0 {
				rf.addAttr("Matches", strings.Join(mp, ", "), AttrCode)
			}
		}
		if backends, ok := rm["backendRefs"].([]any); ok {
			for _, bx := range backends {
				bm, ok := bx.(map[string]any)
				if !ok {
					continue
				}
				name, _ := bm["name"].(string)
				ns, _ := bm["namespace"].(string)
				if ns == "" {
					ns = m.GetNamespace()
				}
				label := name
				if port := nestedIntString(bm["port"]); port != "" {
					label += ":" + port
				}
				if weight := nestedIntString(bm["weight"]); weight != "" && weight != "1" {
					label += " (w=" + weight + ")"
				}
				rf.addLink("Backend", label, ref(resource.Services.ID(), ns, name))
			}
		}
		b.section("Rule "+strconv.Itoa(i+1), rf)
	}

	b.add(conditionsSection(routeConditions(content)))
	return b.details()
}

func extractRouteParents(content map[string]any) []string {
	raw, _, _ := unstructured.NestedSlice(content, "spec", "parentRefs")
	var out []string
	for _, x := range raw {
		pm, ok := x.(map[string]any)
		if !ok {
			continue
		}
		name, _ := pm["name"].(string)
		ns, _ := pm["namespace"].(string)
		if ns != "" {
			name = ns + "/" + name
		}
		if name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

func extractRouteBackends(content map[string]any) []string {
	rawRules, _, _ := unstructured.NestedSlice(content, "spec", "rules")
	var out []string
	for _, rx := range rawRules {
		rm, ok := rx.(map[string]any)
		if !ok {
			continue
		}
		backends, _ := rm["backendRefs"].([]any)
		for _, bx := range backends {
			bm, ok := bx.(map[string]any)
			if !ok {
				continue
			}
			name, _ := bm["name"].(string)
			if name == "" {
				continue
			}
			if port := nestedIntString(bm["port"]); port != "" {
				name += ":" + port
			}
			if !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	return out
}

func routeConditions(content map[string]any) []cond {
	rawParents, _, _ := unstructured.NestedSlice(content, "status", "parents")
	var out []cond
	for _, px := range rawParents {
		pm, ok := px.(map[string]any)
		if !ok {
			continue
		}
		conds, _ := pm["conditions"].([]any)
		for _, cx := range conds {
			cm, ok := cx.(map[string]any)
			if !ok {
				continue
			}
			t, _ := cm["type"].(string)
			s, _ := cm["status"].(string)
			r, _ := cm["reason"].(string)
			msg, _ := cm["message"].(string)
			out = append(out, cond{Type: t, Status: s, Reason: r, Message: msg})
		}
	}
	return out
}

func routeHealth(content map[string]any) (string, Health) {
	conds := routeConditions(content)
	if len(conds) == 0 {
		return "Unknown", HealthUnknown
	}
	hasAccepted := false
	for _, c := range conds {
		if c.Type == "Accepted" {
			if c.Status == "False" {
				return "False", HealthBad
			}
			if c.Status == "True" {
				hasAccepted = true
			}
		}
		if c.Type == "ResolvedRefs" && c.Status == "False" {
			return "False", HealthWarn
		}
	}
	if hasAccepted {
		return "True", HealthOK
	}
	return "Unknown", HealthUnknown
}

func nestedIntString(v any) string {
	switch x := v.(type) {
	case int64:
		return strconv.FormatInt(x, 10)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case int:
		return strconv.Itoa(x)
	case float64:
		return strconv.FormatInt(int64(x), 10)
	default:
		return ""
	}
}
