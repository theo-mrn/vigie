package render

import (
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// --- Services ------------------------------------------------------------

type serviceRenderer struct{}

// Columns implements Renderer.
func (serviceRenderer) Columns() []Column { return serviceColumns() }

func serviceColumns() []Column {
	return []Column{
		nameColumn(),
		column("type", "TYPE", 9, 0),
		column("cluster-ip", "CLUSTER-IP", 10, 0),
		column("external-ip", "EXTERNAL-IP", 11, 1),
		column("ports", "PORT(S)", 8, 2),
		ageColumn(),
		selectorColumn(),
	}
}

// loadBalancerIngress joins the IPs/hostnames of a load balancer status,
// sorted and de-duplicated like kubectl (no truncation: the table does it).
func loadBalancerIngress(ips, hostnames []string) string {
	set := make([]string, 0, len(ips))
	for i := range ips {
		switch {
		case ips[i] != "":
			set = append(set, ips[i])
		case hostnames[i] != "":
			set = append(set, hostnames[i])
		}
	}
	slices.Sort(set)
	set = slices.Compact(set)
	return strings.Join(set, ",")
}

func serviceLBIngress(s *corev1.LoadBalancerStatus) string {
	ips := make([]string, len(s.Ingress))
	hosts := make([]string, len(s.Ingress))
	for i := range s.Ingress {
		ips[i], hosts[i] = s.Ingress[i].IP, s.Ingress[i].Hostname
	}
	return loadBalancerIngress(ips, hosts)
}

// serviceExternalIP is kubectl's getServiceExternalIP.
func serviceExternalIP(svc *corev1.Service) string {
	switch svc.Spec.Type {
	case corev1.ServiceTypeClusterIP, corev1.ServiceTypeNodePort:
		if len(svc.Spec.ExternalIPs) > 0 {
			return strings.Join(svc.Spec.ExternalIPs, ",")
		}
		return none
	case corev1.ServiceTypeLoadBalancer:
		lbIPs := serviceLBIngress(&svc.Status.LoadBalancer)
		if len(svc.Spec.ExternalIPs) > 0 {
			var results []string
			if lbIPs != "" {
				results = append(results, strings.Split(lbIPs, ",")...)
			}
			results = append(results, svc.Spec.ExternalIPs...)
			return strings.Join(results, ",")
		}
		if lbIPs != "" {
			return lbIPs
		}
		return "<pending>"
	case corev1.ServiceTypeExternalName:
		return svc.Spec.ExternalName
	}
	return "<unknown>"
}

// servicePorts is kubectl's makePortString.
func servicePorts(ports []corev1.ServicePort) string {
	var b strings.Builder
	for i := range ports {
		p := &ports[i]
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatInt(int64(p.Port), 10))
		if p.NodePort > 0 {
			b.WriteByte(':')
			b.WriteString(strconv.FormatInt(int64(p.NodePort), 10))
		}
		b.WriteByte('/')
		b.WriteString(string(p.Protocol))
	}
	return b.String()
}

// Row implements Renderer.
func (serviceRenderer) Row(obj runtime.Object, now time.Time) Row {
	svc, ok := asTyped[corev1.Service](obj)
	if !ok {
		return fallbackRow(obj, serviceColumns(), now)
	}
	row := baseRow(&svc.ObjectMeta, 7)
	clusterIP := none
	if len(svc.Spec.ClusterIPs) > 0 {
		clusterIP = svc.Spec.ClusterIPs[0]
	} else if svc.Spec.ClusterIP != "" {
		clusterIP = svc.Spec.ClusterIP
	}
	ext := serviceExternalIP(svc)
	extCell := codeCell(ext)
	if ext == "<pending>" {
		extCell = Cell{Text: ext, Health: HealthWarn}
		row.Health = HealthWarn
	}
	sel := "<none>"
	if len(svc.Spec.Selector) > 0 {
		sel = formatMap(svc.Spec.Selector)
	}
	ports := servicePorts(svc.Spec.Ports)
	row.Cells = append(row.Cells,
		Text(svc.Name),
		Text(string(svc.Spec.Type)),
		codeCell(clusterIP),
		extCell,
		textOrNone(ports),
		ageCell(row.Created, now),
		codeCell(sel),
	)
	return row
}

// Details implements Renderer.
func (serviceRenderer) Details(obj runtime.Object) Details {
	svc, ok := asTyped[corev1.Service](obj)
	if !ok {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(&svc.ObjectMeta)...)
	var s fields
	s.add("Type", string(svc.Spec.Type))
	s.addAttr("Cluster IPs", strings.Join(svc.Spec.ClusterIPs, ", "), AttrCode)
	if len(svc.Spec.ClusterIPs) == 0 {
		s.addAttr("Cluster IP", svc.Spec.ClusterIP, AttrCode)
	}
	ext := serviceExternalIP(svc)
	if ext != none {
		h := HealthUnknown
		if ext == "<pending>" {
			h = HealthWarn
		}
		s.addField(Field{Key: "External IP", Value: ext, Health: h, Attr: AttrCode})
	}
	s.addAttr("External name", svc.Spec.ExternalName, AttrCode)
	families := make([]string, 0, len(svc.Spec.IPFamilies))
	for _, f := range svc.Spec.IPFamilies {
		families = append(families, string(f))
	}
	s.add("IP families", strings.Join(families, ", "))
	if svc.Spec.SessionAffinity != "" && svc.Spec.SessionAffinity != corev1.ServiceAffinityNone {
		s.add("Session affinity", string(svc.Spec.SessionAffinity))
	}
	s.add("External traffic", string(svc.Spec.ExternalTrafficPolicy))
	if svc.Spec.InternalTrafficPolicy != nil {
		s.add("Internal traffic", string(*svc.Spec.InternalTrafficPolicy))
	}
	s.add("Load balancer class", strPtr(svc.Spec.LoadBalancerClass))
	if len(svc.Spec.Selector) > 0 {
		s.addAttr("Selector", formatMap(svc.Spec.Selector), AttrCode)
	} else {
		s.addAttr("Selector", none, AttrMuted)
	}
	b.section("Spec", s)

	var ports fields
	for _, p := range svc.Spec.Ports {
		name := p.Name
		if name == "" {
			name = "<unnamed>"
		}
		v := strconv.FormatInt(int64(p.Port), 10) + "/" + string(p.Protocol) + " → " + p.TargetPort.String()
		if p.NodePort > 0 {
			v += " (node port " + strconv.FormatInt(int64(p.NodePort), 10) + ")"
		}
		if ap := strPtr(p.AppProtocol); ap != "" {
			v += " [" + ap + "]"
		}
		ports.addAttr(name, v, AttrCode)
	}
	b.section("Ports", ports)
	// The selector targets pods, not one object: no link.
	b.add(conditionsSection(metaConditions(svc.Status.Conditions)))
	return b.details()
}

// metaConditions converts metav1 conditions (Service, CRD-style APIs).
func metaConditions(in []metav1.Condition) []cond {
	out := make([]cond, 0, len(in))
	for _, c := range in {
		out = append(out, cond{c.Type, string(c.Status), c.Reason, c.Message})
	}
	return out
}

// --- Ingresses -----------------------------------------------------------

type ingressRenderer struct{}

// Columns implements Renderer.
func (ingressRenderer) Columns() []Column { return ingressColumns() }

func ingressColumns() []Column {
	return []Column{
		nameColumn(),
		column("class", "CLASS", 6, 0),
		column("hosts", "HOSTS", 10, 2),
		column("address", "ADDRESS", 10, 1),
		column("ports", "PORTS", 6, 0),
		ageColumn(),
	}
}

// ingressHosts is kubectl's formatHosts.
func ingressHosts(rules []networkingv1.IngressRule) string {
	const maxHosts = 4
	var list []string
	more := false
	for _, rule := range rules {
		if len(list) == maxHosts {
			more = true
		}
		if !more && rule.Host != "" {
			list = append(list, rule.Host)
		}
	}
	if len(list) == 0 {
		return "*"
	}
	ret := strings.Join(list, ",")
	if more {
		return ret + " + " + strconv.Itoa(len(rules)-maxHosts) + " more..."
	}
	return ret
}

func ingressAddress(s *networkingv1.IngressLoadBalancerStatus) string {
	ips := make([]string, len(s.Ingress))
	hosts := make([]string, len(s.Ingress))
	for i := range s.Ingress {
		ips[i], hosts[i] = s.Ingress[i].IP, s.Ingress[i].Hostname
	}
	return loadBalancerIngress(ips, hosts)
}

// Row implements Renderer.
func (ingressRenderer) Row(obj runtime.Object, now time.Time) Row {
	ing, ok := asTyped[networkingv1.Ingress](obj)
	if !ok {
		return fallbackRow(obj, ingressColumns(), now)
	}
	row := baseRow(&ing.ObjectMeta, 6)
	class := strPtr(ing.Spec.IngressClassName)
	addr := ingressAddress(&ing.Status.LoadBalancer)
	ports := "80"
	if len(ing.Spec.TLS) != 0 {
		ports = "80, 443"
	}
	if addr == "" {
		row.Health = HealthWarn
	} else {
		row.Health = HealthOK
	}
	row.Cells = append(row.Cells,
		Text(ing.Name),
		textOrNone(class),
		codeCell(ingressHosts(ing.Spec.Rules)),
		Cell{Text: addr, Attr: AttrCode},
		Text(ports),
		ageCell(row.Created, now),
	)
	return row
}

func ingressBackend(ns string, be *networkingv1.IngressBackend) (string, *resource.Ref) {
	switch {
	case be == nil:
		return "", nil
	case be.Service != nil:
		port := be.Service.Port.Name
		if port == "" {
			port = strconv.FormatInt(int64(be.Service.Port.Number), 10)
		}
		return be.Service.Name + ":" + port, ref(resource.Services.ID(), ns, be.Service.Name)
	case be.Resource != nil:
		return be.Resource.Kind + "/" + be.Resource.Name, nil
	}
	return "", nil
}

// Details implements Renderer.
func (ingressRenderer) Details(obj runtime.Object) Details {
	ing, ok := asTyped[networkingv1.Ingress](obj)
	if !ok {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(&ing.ObjectMeta)...)
	var s fields
	s.add("Class", strPtr(ing.Spec.IngressClassName))
	addr := ingressAddress(&ing.Status.LoadBalancer)
	if addr == "" {
		s.addHealth("Address", "<pending>", HealthWarn)
	} else {
		s.addAttr("Address", addr, AttrCode)
	}
	if v, l := ingressBackend(ing.Namespace, ing.Spec.DefaultBackend); v != "" {
		s.addLink("Default backend", v, l)
	}
	b.section("Spec", s)

	var rules fields
	for _, r := range ing.Spec.Rules {
		host := r.Host
		if host == "" {
			host = "*"
		}
		if r.HTTP == nil {
			rules.add(host, "<no paths>")
			continue
		}
		for _, p := range r.HTTP.Paths {
			path := p.Path
			if path == "" {
				path = "/"
			}
			v, l := ingressBackend(ing.Namespace, &p.Backend)
			rules.addField(Field{Key: host + path, Value: v, Link: l, Attr: AttrCode})
		}
	}
	b.section("Rules", rules)

	var tls fields
	for _, t := range ing.Spec.TLS {
		hosts := strings.Join(t.Hosts, ", ")
		if hosts == "" {
			hosts = "*"
		}
		name := t.SecretName
		if name == "" {
			name = "<SNI default>"
		}
		tls.addLink(hosts, name, ref(resource.Secrets.ID(), ing.Namespace, t.SecretName))
	}
	b.section("TLS", tls)
	return b.details()
}

// --- Endpoints -------------------------------------------------------------

type endpointsRenderer struct{}

// Columns implements Renderer.
func (endpointsRenderer) Columns() []Column { return endpointsColumns() }

func endpointsColumns() []Column {
	return []Column{nameColumn(), column("endpoints", "ENDPOINTS", 15, 3), ageColumn()}
}

// formatEndpoints is kubectl's formatEndpoints (first three host:port pairs).
func formatEndpoints(ep *corev1.Endpoints) string { //nolint:staticcheck // Endpoints is still served and watched by kubectl.
	if len(ep.Subsets) == 0 {
		return none
	}
	const maxEndpoints = 3
	var list []string
	more := false
	count := 0
	for i := range ep.Subsets {
		ss := &ep.Subsets[i]
		if len(ss.Ports) == 0 {
			// It's possible to have headless services with no ports.
			count += len(ss.Addresses)
			for j := range ss.Addresses {
				if len(list) == maxEndpoints {
					more = true
					break
				}
				list = append(list, ss.Addresses[j].IP)
			}
			continue
		}
		// "Normal" services with ports defined.
		for p := range ss.Ports {
			port := &ss.Ports[p]
			count += len(ss.Addresses)
			for j := range ss.Addresses {
				if len(list) == maxEndpoints {
					more = true
					break
				}
				list = append(list, net.JoinHostPort(ss.Addresses[j].IP, strconv.FormatInt(int64(port.Port), 10)))
			}
		}
	}
	ret := strings.Join(list, ",")
	if more {
		return ret + " + " + strconv.Itoa(count-maxEndpoints) + " more..."
	}
	return ret
}

// Row implements Renderer.
func (endpointsRenderer) Row(obj runtime.Object, now time.Time) Row {
	ep, ok := asTyped[corev1.Endpoints](obj) //nolint:staticcheck // see formatEndpoints
	if !ok {
		return fallbackRow(obj, endpointsColumns(), now)
	}
	row := baseRow(&ep.ObjectMeta, 3)
	text := formatEndpoints(ep)
	ready, notReady := 0, 0
	for i := range ep.Subsets {
		ready += len(ep.Subsets[i].Addresses)
		notReady += len(ep.Subsets[i].NotReadyAddresses)
	}
	switch {
	case ready == 0:
		row.Health = HealthWarn
	case notReady > 0:
		row.Health = HealthWarn
	default:
		row.Health = HealthOK
	}
	row.Cells = append(row.Cells, Text(ep.Name), codeCell(text), ageCell(row.Created, now))
	return row
}

// Details implements Renderer.
func (endpointsRenderer) Details(obj runtime.Object) Details {
	ep, ok := asTyped[corev1.Endpoints](obj) //nolint:staticcheck // see formatEndpoints
	if !ok {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(&ep.ObjectMeta)...)
	for i := range ep.Subsets {
		ss := &ep.Subsets[i]
		var f fields
		ports := make([]string, 0, len(ss.Ports))
		for _, p := range ss.Ports {
			s := strconv.FormatInt(int64(p.Port), 10) + "/" + string(p.Protocol)
			if p.Name != "" {
				s = p.Name + " " + s
			}
			ports = append(ports, s)
		}
		f.addAttr("Ports", strings.Join(ports, ", "), AttrCode)
		for _, a := range ss.Addresses {
			f.addField(endpointAddressField("Ready", ep.Namespace, &a, HealthOK))
		}
		for _, a := range ss.NotReadyAddresses {
			f.addField(endpointAddressField("Not ready", ep.Namespace, &a, HealthWarn))
		}
		b.section("Subset "+strconv.Itoa(i+1), f)
	}
	return b.details()
}

func endpointAddressField(key, ns string, a *corev1.EndpointAddress, h Health) Field {
	f := Field{Key: key, Value: a.IP, Health: h, Attr: AttrCode}
	if t := a.TargetRef; t != nil {
		f.Value += " → " + t.Kind + "/" + t.Name
		tns := t.Namespace
		if tns == "" {
			tns = ns
		}
		f.Link = ref(kindIDFor(t.APIVersion, t.Kind), tns, t.Name)
	}
	if a.NodeName != nil && *a.NodeName != "" {
		f.Value += " on " + *a.NodeName
	}
	return f
}

// --- NetworkPolicies -------------------------------------------------------

type networkPolicyRenderer struct{}

// Columns implements Renderer.
func (networkPolicyRenderer) Columns() []Column { return networkPolicyColumns() }

func networkPolicyColumns() []Column {
	return []Column{nameColumn(), column("pod-selector", "POD-SELECTOR", 12, 2), ageColumn()}
}

// Row implements Renderer.
func (networkPolicyRenderer) Row(obj runtime.Object, now time.Time) Row {
	np, ok := asTyped[networkingv1.NetworkPolicy](obj)
	if !ok {
		return fallbackRow(obj, networkPolicyColumns(), now)
	}
	row := baseRow(&np.ObjectMeta, 3)
	row.Cells = append(row.Cells, Text(np.Name), selectorCell(&np.Spec.PodSelector), ageCell(row.Created, now))
	return row
}

// Details implements Renderer.
func (networkPolicyRenderer) Details(obj runtime.Object) Details {
	np, ok := asTyped[networkingv1.NetworkPolicy](obj)
	if !ok {
		return genericDetails(obj)
	}
	var b detailsBuilder
	b.add(metadataSections(&np.ObjectMeta)...)
	var s fields
	sel := metav1.FormatLabelSelector(&np.Spec.PodSelector)
	if sel == none {
		sel = "<all pods>"
	}
	s.addAttr("Pod selector", sel, AttrCode)
	types := make([]string, 0, len(np.Spec.PolicyTypes))
	for _, t := range np.Spec.PolicyTypes {
		types = append(types, string(t))
	}
	s.add("Policy types", strings.Join(types, ", "))
	b.section("Spec", s)

	var in fields
	for i, r := range np.Spec.Ingress {
		in.addAttr("Rule "+strconv.Itoa(i+1), "from "+peersText(r.From)+" to ports "+npPortsText(r.Ports), AttrCode)
	}
	if len(np.Spec.Ingress) == 0 && slices.Contains(np.Spec.PolicyTypes, networkingv1.PolicyTypeIngress) {
		in.addHealth("Rules", "<deny all ingress>", HealthWarn)
	}
	b.section("Ingress", in)

	var eg fields
	for i, r := range np.Spec.Egress {
		eg.addAttr("Rule "+strconv.Itoa(i+1), "to "+peersText(r.To)+" ports "+npPortsText(r.Ports), AttrCode)
	}
	if len(np.Spec.Egress) == 0 && slices.Contains(np.Spec.PolicyTypes, networkingv1.PolicyTypeEgress) {
		eg.addHealth("Rules", "<deny all egress>", HealthWarn)
	}
	b.section("Egress", eg)
	return b.details()
}

func peersText(peers []networkingv1.NetworkPolicyPeer) string {
	if len(peers) == 0 {
		return "<any>"
	}
	parts := make([]string, 0, len(peers))
	for _, p := range peers {
		var sub []string
		if p.NamespaceSelector != nil {
			sub = append(sub, "ns["+metav1.FormatLabelSelector(p.NamespaceSelector)+"]")
		}
		if p.PodSelector != nil {
			sub = append(sub, "pods["+metav1.FormatLabelSelector(p.PodSelector)+"]")
		}
		if p.IPBlock != nil {
			s := "cidr " + p.IPBlock.CIDR
			if len(p.IPBlock.Except) > 0 {
				s += " except " + strings.Join(p.IPBlock.Except, ",")
			}
			sub = append(sub, s)
		}
		parts = append(parts, strings.Join(sub, " "))
	}
	return strings.Join(parts, "; ")
}

func npPortsText(ports []networkingv1.NetworkPolicyPort) string {
	if len(ports) == 0 {
		return "<any>"
	}
	parts := make([]string, 0, len(ports))
	for _, p := range ports {
		proto := "TCP"
		if p.Protocol != nil {
			proto = string(*p.Protocol)
		}
		port := "*"
		if p.Port != nil {
			port = p.Port.String()
		}
		if p.EndPort != nil {
			port += "-" + strconv.FormatInt(int64(*p.EndPort), 10)
		}
		parts = append(parts, port+"/"+proto)
	}
	return strings.Join(parts, ",")
}
