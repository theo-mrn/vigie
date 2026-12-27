package graph

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// ExposureSnapshot holds the cached objects needed to compute network exposure
// and effective NetworkPolicies. Every slice is optional.
type ExposureSnapshot struct {
	Pods            []*corev1.Pod
	Deployments     []*appsv1.Deployment
	Services        []*corev1.Service
	Endpoints       []*corev1.Endpoints //nolint:staticcheck // fallback for clusters without EndpointSlice access
	EndpointSlices  []*discoveryv1.EndpointSlice
	Ingresses       []*networkingv1.Ingress
	NetworkPolicies []*networkingv1.NetworkPolicy
	Gateways        []*unstructured.Unstructured
	HTTPRoutes      []*unstructured.Unstructured
	GRPCRoutes      []*unstructured.Unstructured
}

// ExposureEntry is an external or ingress entrypoint leading to a Service.
type ExposureEntry struct {
	Kind     string // "Gateway", "HTTPRoute", "GRPCRoute", "Ingress", "LoadBalancer", "NodePort", "ExternalIP", "HostNetwork", "HostPort"
	Ref      *resource.Ref
	Parent   *resource.Ref // parent Gateway for HTTPRoute/GRPCRoute
	Label    string
	External bool
	TLS      bool
	Address  string
}

// ExposureNode is one hop in the exposure chain (Service, EndpointSlice/Endpoints, Pod, Node).
type ExposureNode struct {
	Ref    resource.Ref
	Label  string
	Detail string
	Ready  bool
}

// ExposureChain captures the ordered network path from entrypoints down to Nodes.
type ExposureChain struct {
	Entries   []ExposureEntry
	Services  []ExposureNode
	Endpoints []ExposureNode
	Pods      []ExposureNode
	Nodes     []ExposureNode
}

// Effective NetworkPolicy modes of one traffic direction.
const (
	// NetPolOpen: no policy restricts the direction, or one allows any peer.
	NetPolOpen = "open"
	// NetPolCluster: every pod of the cluster is allowed, outside traffic is not.
	NetPolCluster = "cluster"
	// NetPolRestricted: only the listed peers and ports are allowed.
	NetPolRestricted = "restricted"
	// NetPolDenyAll: policies apply and allow nothing.
	NetPolDenyAll = "deny-all"
)

// NetPolSummary describes the effective NetworkPolicies of the target's
// pods. Modes are the NetPol* constants; the Allow lists hold one line per
// rule, whatever the mode.
type NetPolSummary struct {
	MatchingPolicies []resource.Ref
	IngressMode      string
	IngressAllow     []string
	EgressMode       string
	EgressAllow      []string
}

// ExposureReport is the UI-agnostic exposure evaluation for one resource.
type ExposureReport struct {
	Target   resource.Ref
	External bool
	Summary  string
	Chain    ExposureChain
	NetPol   NetPolSummary
}

// ComputeExposure evaluates how target (a Pod, Deployment or Service) is
// exposed to network traffic and which NetworkPolicies apply to its pods.
func ComputeExposure(target resource.Ref, snap ExposureSnapshot) ExposureReport {
	rep := ExposureReport{
		Target: target,
		NetPol: NetPolSummary{
			IngressMode: NetPolOpen,
			EgressMode:  NetPolOpen,
		},
	}

	var matchedLabels map[string]string
	var matchedPods []*corev1.Pod
	var matchedSvcs []*corev1.Service

	switch target.Kind {
	case resource.Pods.ID():
		for _, p := range snap.Pods {
			if p != nil && p.Namespace == target.Namespace && p.Name == target.Name {
				matchedPods = append(matchedPods, p)
				matchedLabels = p.Labels
				break
			}
		}
		if len(matchedPods) > 0 {
			addHostExposure(&rep, &matchedPods[0].Spec, target)
			for _, svc := range snap.Services {
				if svc != nil && svc.Namespace == target.Namespace && selectorMatches(svc.Spec.Selector, matchedLabels) {
					matchedSvcs = append(matchedSvcs, svc)
				}
			}
		}
	case resource.Deployments.ID():
		var dep *appsv1.Deployment
		for _, d := range snap.Deployments {
			if d != nil && d.Namespace == target.Namespace && d.Name == target.Name {
				dep = d
				break
			}
		}
		if dep != nil {
			matchedLabels = dep.Spec.Template.Labels
			addHostExposure(&rep, &dep.Spec.Template.Spec, target)
			if dep.Spec.Selector != nil {
				if sel, err := metav1.LabelSelectorAsSelector(dep.Spec.Selector); err == nil {
					for _, p := range snap.Pods {
						if p != nil && p.Namespace == target.Namespace && sel.Matches(labels.Set(p.Labels)) {
							matchedPods = append(matchedPods, p)
						}
					}
				}
			}
			for _, svc := range snap.Services {
				if svc != nil && svc.Namespace == target.Namespace && selectorMatches(svc.Spec.Selector, matchedLabels) {
					matchedSvcs = append(matchedSvcs, svc)
				}
			}
		}
	case resource.Services.ID():
		var svc *corev1.Service
		for _, s := range snap.Services {
			if s != nil && s.Namespace == target.Namespace && s.Name == target.Name {
				svc = s
				break
			}
		}
		if svc != nil {
			matchedSvcs = append(matchedSvcs, svc)
			if len(svc.Spec.Selector) > 0 {
				matchedLabels = svc.Spec.Selector
				for _, p := range snap.Pods {
					if p != nil && p.Namespace == target.Namespace && selectorMatches(svc.Spec.Selector, p.Labels) {
						matchedPods = append(matchedPods, p)
					}
				}
			}
		}
	}

	// Sort matched services deterministically.
	slices.SortFunc(matchedSvcs, func(a, b *corev1.Service) int {
		return strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
	})
	gwByKey := indexGateways(snap.Gateways)
	seenNode := map[string]bool{}
	seenPod := map[string]bool{}

	for _, svc := range matchedSvcs {
		svcRef := resource.Ref{Kind: resource.Services.ID(), Namespace: svc.Namespace, Name: svc.Name, UID: svc.UID}
		rep.Chain.Services = append(rep.Chain.Services, ExposureNode{
			Ref:    svcRef,
			Label:  svc.Name,
			Detail: formatServiceSummary(svc),
			Ready:  true,
		})
		addServiceEntries(&rep, svc, snap.Ingresses, snap.HTTPRoutes, snap.GRPCRoutes, gwByKey)
		addServiceEndpoints(&rep, svc, snap.EndpointSlices, snap.Endpoints)

		// Include pods selected by the Service when computing for a Service or Deployment.
		if target.Kind == resource.Services.ID() && len(svc.Spec.Selector) > 0 {
			for _, p := range snap.Pods {
				if p != nil && p.Namespace == svc.Namespace && selectorMatches(svc.Spec.Selector, p.Labels) {
					key := p.Namespace + "/" + p.Name
					if !seenPod[key] {
						seenPod[key] = true
						matchedPods = append(matchedPods, p)
					}
				}
			}
		}
	}

	slices.SortFunc(matchedPods, func(a, b *corev1.Pod) int {
		return strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
	})
	for _, p := range matchedPods {
		ready := isPodReady(p)
		rep.Chain.Pods = append(rep.Chain.Pods, ExposureNode{
			Ref:    resource.Ref{Kind: resource.Pods.ID(), Namespace: p.Namespace, Name: p.Name, UID: p.UID},
			Label:  p.Name,
			Detail: string(p.Status.Phase),
			Ready:  ready,
		})
		if p.Spec.NodeName != "" && !seenNode[p.Spec.NodeName] {
			seenNode[p.Spec.NodeName] = true
			rep.Chain.Nodes = append(rep.Chain.Nodes, ExposureNode{
				Ref:   resource.Ref{Kind: resource.Nodes.ID(), Name: p.Spec.NodeName},
				Label: p.Spec.NodeName,
				Ready: true,
			})
		}
	}
	slices.SortFunc(rep.Chain.Nodes, func(a, b ExposureNode) int { return strings.Compare(a.Label, b.Label) })

	// Evaluate effective NetworkPolicies against the target's pod labels.
	if target.Namespace != "" && (matchedLabels != nil || len(matchedPods) > 0) {
		lbls := matchedLabels
		// Policies select pods: a Service's selector is only a subset of
		// their labels, so prefer the labels of a real pod.
		if len(matchedPods) > 0 && (lbls == nil || target.Kind == resource.Services.ID()) {
			lbls = matchedPods[0].Labels
		}
		rep.NetPol = evalNetworkPolicies(target.Namespace, lbls, snap.NetworkPolicies)
	}

	// Determine external verdict and concise summary.
	var extReasons []string
	for _, e := range rep.Chain.Entries {
		if e.External {
			rep.External = true
			extReasons = append(extReasons, e.Kind+" "+e.Label)
		}
	}
	switch {
	case len(extReasons) > 0:
		if len(extReasons) > 2 {
			rep.Summary = fmt.Sprintf("External (%s +%d)", strings.Join(extReasons[:2], ", "), len(extReasons)-2)
		} else {
			rep.Summary = "External (" + strings.Join(extReasons, ", ") + ")"
		}
	case len(rep.Chain.Services) > 0:
		rep.Summary = "Internal (ClusterIP)"
	default:
		rep.Summary = "Not exposed (no matching Service)"
	}
	return rep
}

func addHostExposure(rep *ExposureReport, spec *corev1.PodSpec, ref resource.Ref) {
	if spec.HostNetwork {
		r := ref
		rep.Chain.Entries = append(rep.Chain.Entries, ExposureEntry{
			Kind:     "HostNetwork",
			Ref:      &r,
			Label:    "hostNetwork=true",
			External: true,
		})
	}
	var hostPorts []string
	for _, c := range spec.Containers {
		for _, p := range c.Ports {
			if p.HostPort > 0 {
				hostPorts = append(hostPorts, strconv.Itoa(int(p.HostPort)))
			}
		}
	}
	if len(hostPorts) > 0 {
		r := ref
		rep.Chain.Entries = append(rep.Chain.Entries, ExposureEntry{
			Kind:     "HostPort",
			Ref:      &r,
			Label:    "ports " + strings.Join(hostPorts, ","),
			External: true,
		})
	}
}

func addServiceEntries(
	rep *ExposureReport,
	svc *corev1.Service,
	ingresses []*networkingv1.Ingress,
	httpRoutes, grpcRoutes []*unstructured.Unstructured,
	gwByKey map[string]*unstructured.Unstructured,
) {
	svcRef := resource.Ref{Kind: resource.Services.ID(), Namespace: svc.Namespace, Name: svc.Name, UID: svc.UID}
	switch svc.Spec.Type {
	case corev1.ServiceTypeLoadBalancer:
		var addrs []string
		for _, ing := range svc.Status.LoadBalancer.Ingress {
			if ing.IP != "" {
				addrs = append(addrs, ing.IP)
			} else if ing.Hostname != "" {
				addrs = append(addrs, ing.Hostname)
			}
		}
		addr := strings.Join(addrs, ",")
		label := svc.Name
		if addr != "" {
			label = addr
		}
		r := svcRef
		rep.Chain.Entries = append(rep.Chain.Entries, ExposureEntry{
			Kind: "LoadBalancer", Ref: &r, Label: label, External: true, Address: addr,
		})
	case corev1.ServiceTypeNodePort:
		var ports []string
		for _, p := range svc.Spec.Ports {
			if p.NodePort > 0 {
				ports = append(ports, strconv.Itoa(int(p.NodePort)))
			}
		}
		label := svc.Name
		if len(ports) > 0 {
			label = ":" + strings.Join(ports, ",")
		}
		r := svcRef
		rep.Chain.Entries = append(rep.Chain.Entries, ExposureEntry{
			Kind: "NodePort", Ref: &r, Label: label, External: true,
		})
	}
	if len(svc.Spec.ExternalIPs) > 0 {
		r := svcRef
		rep.Chain.Entries = append(rep.Chain.Entries, ExposureEntry{
			Kind: "ExternalIP", Ref: &r, Label: strings.Join(svc.Spec.ExternalIPs, ","), External: true,
			Address: strings.Join(svc.Spec.ExternalIPs, ","),
		})
	}

	for _, ing := range ingresses {
		if ing == nil || ing.Namespace != svc.Namespace {
			continue
		}
		var routes []string
		matched := false
		if ing.Spec.DefaultBackend != nil && ing.Spec.DefaultBackend.Service != nil && ing.Spec.DefaultBackend.Service.Name == svc.Name {
			matched = true
			routes = append(routes, "/*")
		}
		for _, rl := range ing.Spec.Rules {
			if rl.HTTP == nil {
				continue
			}
			for _, p := range rl.HTTP.Paths {
				if p.Backend.Service == nil || p.Backend.Service.Name != svc.Name {
					continue
				}
				matched = true
				host := rl.Host
				if host == "" {
					host = "*"
				}
				path := p.Path
				if path == "" {
					path = "/"
				}
				routes = append(routes, host+path)
			}
		}
		if !matched {
			continue
		}
		r := resource.Ref{Kind: resource.Ingresses.ID(), Namespace: ing.Namespace, Name: ing.Name, UID: ing.UID}
		label := ing.Name
		if len(routes) > 0 {
			label = strings.Join(routes, ", ")
		}
		rep.Chain.Entries = append(rep.Chain.Entries, ExposureEntry{
			Kind: "Ingress", Ref: &r, Label: label, External: true, TLS: len(ing.Spec.TLS) > 0,
		})
	}

	for _, item := range []struct {
		kindName string
		kindID   string
		routes   []*unstructured.Unstructured
	}{
		{"HTTPRoute", resource.HTTPRouteKindID, httpRoutes},
		{"GRPCRoute", resource.GRPCRouteKindID, grpcRoutes},
	} {
		for _, rt := range item.routes {
			if rt == nil || !routeTargetsService(rt, svc.Namespace, svc.Name) {
				continue
			}
			r := resource.Ref{Kind: item.kindID, Namespace: rt.GetNamespace(), Name: rt.GetName(), UID: rt.GetUID()}
			hosts, _, _ := unstructured.NestedStringSlice(rt.Object, "spec", "hostnames")
			label := rt.GetName()
			if len(hosts) > 0 {
				label = strings.Join(hosts, ", ")
			}
			entry := ExposureEntry{Kind: item.kindName, Ref: &r, Label: label, External: true}
			rawParents, _, _ := unstructured.NestedSlice(rt.Object, "spec", "parentRefs")
			if len(rawParents) == 0 {
				rep.Chain.Entries = append(rep.Chain.Entries, entry)
				continue
			}
			for _, px := range rawParents {
				pm, ok := px.(map[string]any)
				if !ok {
					continue
				}
				// A route may attach to a Service (service mesh): no gateway
				// there, so nothing comes from outside.
				if kind, _ := pm["kind"].(string); kind != "" && kind != "Gateway" {
					e := entry
					e.External = false
					rep.Chain.Entries = append(rep.Chain.Entries, e)
					continue
				}
				gname, _ := pm["name"].(string)
				gns, _ := pm["namespace"].(string)
				if gns == "" {
					gns = rt.GetNamespace()
				}
				e := entry
				if gname != "" {
					parentRef := resource.Ref{Kind: resource.GatewayKindID, Namespace: gns, Name: gname}
					e.Parent = &parentRef
					if gw, ok := gwByKey[gns+"/"+gname]; ok {
						e.Address = gatewayAddrSummary(gw)
						e.TLS = gatewayHasTLS(gw)
					}
				}
				rep.Chain.Entries = append(rep.Chain.Entries, e)
			}
		}
	}
}

func addServiceEndpoints(rep *ExposureReport, svc *corev1.Service, slicesList []*discoveryv1.EndpointSlice, epsList []*corev1.Endpoints) { //nolint:staticcheck // see ExposureSnapshot
	foundSlice := false
	for _, es := range slicesList {
		if es == nil || es.Namespace != svc.Namespace || es.Labels["kubernetes.io/service-name"] != svc.Name {
			continue
		}
		foundSlice = true
		ready, total := 0, 0
		for i := range es.Endpoints {
			ep := &es.Endpoints[i]
			r := ep.Conditions.Ready == nil || *ep.Conditions.Ready
			total += len(ep.Addresses)
			if r {
				ready += len(ep.Addresses)
			}
		}
		rep.Chain.Endpoints = append(rep.Chain.Endpoints, ExposureNode{
			Ref:    resource.Ref{Kind: resource.EndpointSlices.ID(), Namespace: es.Namespace, Name: es.Name, UID: es.UID},
			Label:  es.Name,
			Detail: fmt.Sprintf("%d/%d ready", ready, total),
			Ready:  ready > 0,
		})
	}
	if foundSlice {
		return
	}
	for _, ep := range epsList {
		if ep == nil || ep.Namespace != svc.Namespace || ep.Name != svc.Name {
			continue
		}
		ready, notReady := 0, 0
		for i := range ep.Subsets {
			ready += len(ep.Subsets[i].Addresses)
			notReady += len(ep.Subsets[i].NotReadyAddresses)
		}
		rep.Chain.Endpoints = append(rep.Chain.Endpoints, ExposureNode{
			Ref:    resource.Ref{Kind: resource.Endpoints.ID(), Namespace: ep.Namespace, Name: ep.Name, UID: ep.UID},
			Label:  ep.Name,
			Detail: fmt.Sprintf("%d/%d ready", ready, ready+notReady),
			Ready:  ready > 0,
		})
	}
}

func evalNetworkPolicies(ns string, podLabels map[string]string, policies []*networkingv1.NetworkPolicy) NetPolSummary {
	sum := NetPolSummary{IngressMode: NetPolOpen, EgressMode: NetPolOpen}
	var matching []*networkingv1.NetworkPolicy
	for _, np := range policies {
		if np == nil || np.Namespace != ns {
			continue
		}
		sel, err := metav1.LabelSelectorAsSelector(&np.Spec.PodSelector)
		if err != nil {
			continue
		}
		if sel.Matches(labels.Set(podLabels)) {
			matching = append(matching, np)
		}
	}
	slices.SortFunc(matching, func(a, b *networkingv1.NetworkPolicy) int { return strings.Compare(a.Name, b.Name) })
	if len(matching) == 0 {
		return sum
	}
	// A direction stays open until a policy of that type selects the pod;
	// rules then add up, so the widest one decides the mode.
	ingress, egress := "", ""
	for _, np := range matching {
		sum.MatchingPolicies = append(sum.MatchingPolicies, resource.Ref{
			Kind: resource.NetworkPolicies.ID(), Namespace: np.Namespace, Name: np.Name, UID: np.UID,
		})
		inType, egType := policyDirections(np)
		if inType {
			ingress = widest(ingress, NetPolDenyAll)
			for _, rl := range np.Spec.Ingress {
				ingress = widest(ingress, ruleMode(rl.From, len(rl.Ports)))
				sum.IngressAllow = append(sum.IngressAllow, formatIngressRule(rl))
			}
		}
		if egType {
			egress = widest(egress, NetPolDenyAll)
			for _, rl := range np.Spec.Egress {
				egress = widest(egress, ruleMode(rl.To, len(rl.Ports)))
				sum.EgressAllow = append(sum.EgressAllow, formatEgressRule(rl))
			}
		}
	}
	if ingress != "" {
		sum.IngressMode = ingress
	}
	if egress != "" {
		sum.EgressMode = egress
	}
	return sum
}

// ruleMode is the mode one allow rule gives on its own.
func ruleMode(peers []networkingv1.NetworkPolicyPeer, ports int) string {
	if ports > 0 {
		return NetPolRestricted // only these ports, even when any peer may use them
	}
	if len(peers) == 0 {
		return NetPolOpen
	}
	mode := NetPolRestricted
	for i := range peers {
		p := &peers[i]
		switch {
		case p.IPBlock != nil:
			if (p.IPBlock.CIDR == "0.0.0.0/0" || p.IPBlock.CIDR == "::/0") && len(p.IPBlock.Except) == 0 {
				return NetPolOpen
			}
		case p.NamespaceSelector != nil && emptySelector(p.NamespaceSelector) &&
			(p.PodSelector == nil || emptySelector(p.PodSelector)):
			mode = NetPolCluster
		}
	}
	return mode
}

// widest returns the most permissive of two modes ("" is the least).
func widest(a, b string) string {
	order := []string{"", NetPolDenyAll, NetPolRestricted, NetPolCluster, NetPolOpen}
	if slices.Index(order, b) > slices.Index(order, a) {
		return b
	}
	return a
}

// emptySelector reports whether a selector is present but empty: in a
// NetworkPolicy it matches everything.
func emptySelector(s *metav1.LabelSelector) bool {
	return len(s.MatchLabels) == 0 && len(s.MatchExpressions) == 0
}

func policyDirections(np *networkingv1.NetworkPolicy) (ingress, egress bool) {
	if len(np.Spec.PolicyTypes) == 0 {
		return true, len(np.Spec.Egress) > 0
	}
	for _, pt := range np.Spec.PolicyTypes {
		if pt == networkingv1.PolicyTypeIngress {
			ingress = true
		}
		if pt == networkingv1.PolicyTypeEgress {
			egress = true
		}
	}
	return ingress, egress
}

func formatIngressRule(rl networkingv1.NetworkPolicyIngressRule) string {
	peers := formatPeers(rl.From)
	ports := formatNetPolPorts(rl.Ports)
	return "from " + peers + " on " + ports
}

func formatEgressRule(rl networkingv1.NetworkPolicyEgressRule) string {
	peers := formatPeers(rl.To)
	ports := formatNetPolPorts(rl.Ports)
	return "to " + peers + " on " + ports
}

func formatPeers(peers []networkingv1.NetworkPolicyPeer) string {
	if len(peers) == 0 {
		return "any"
	}
	parts := make([]string, 0, len(peers))
	for _, p := range peers {
		var seg []string
		switch {
		case p.NamespaceSelector == nil:
		case emptySelector(p.NamespaceSelector):
			seg = append(seg, "all namespaces")
		default:
			seg = append(seg, "ns:"+metav1.FormatLabelSelector(p.NamespaceSelector))
		}
		switch {
		case p.PodSelector == nil:
		case !emptySelector(p.PodSelector):
			seg = append(seg, "pod:"+metav1.FormatLabelSelector(p.PodSelector))
		case p.NamespaceSelector == nil:
			seg = append(seg, "all pods of this namespace")
		}
		if p.IPBlock != nil {
			s := p.IPBlock.CIDR
			if len(p.IPBlock.Except) > 0 {
				s += " except " + strings.Join(p.IPBlock.Except, ",")
			}
			seg = append(seg, s)
		}
		if len(seg) > 0 {
			parts = append(parts, strings.Join(seg, " "))
		}
	}
	if len(parts) == 0 {
		return "any"
	}
	return strings.Join(parts, " | ")
}

func formatNetPolPorts(ports []networkingv1.NetworkPolicyPort) string {
	if len(ports) == 0 {
		return "all ports"
	}
	parts := make([]string, 0, len(ports))
	for _, p := range ports {
		proto := "TCP"
		if p.Protocol != nil {
			proto = string(*p.Protocol)
		}
		port := "all"
		if p.Port != nil {
			port = p.Port.String()
			if p.EndPort != nil {
				port += "-" + strconv.Itoa(int(*p.EndPort))
			}
		}
		parts = append(parts, port+"/"+proto)
	}
	return strings.Join(parts, ",")
}

func formatServiceSummary(svc *corev1.Service) string {
	t := string(svc.Spec.Type)
	if t == "" {
		t = string(corev1.ServiceTypeClusterIP)
	}
	var ports []string
	for _, p := range svc.Spec.Ports {
		ports = append(ports, strconv.Itoa(int(p.Port)))
	}
	if len(ports) > 0 {
		return t + " :" + strings.Join(ports, ",")
	}
	return t
}

func selectorMatches(selector, target map[string]string) bool {
	if len(selector) == 0 {
		return false
	}
	for k, v := range selector {
		if target[k] != v {
			return false
		}
	}
	return true
}

func indexGateways(gws []*unstructured.Unstructured) map[string]*unstructured.Unstructured {
	out := make(map[string]*unstructured.Unstructured, len(gws))
	for _, g := range gws {
		if g != nil {
			out[g.GetNamespace()+"/"+g.GetName()] = g
		}
	}
	return out
}

func routeTargetsService(rt *unstructured.Unstructured, svcNS, svcName string) bool {
	rules, _, _ := unstructured.NestedSlice(rt.Object, "spec", "rules")
	for _, rx := range rules {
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
			ns, _ := bm["namespace"].(string)
			if ns == "" {
				ns = rt.GetNamespace()
			}
			if ns == svcNS && name == svcName {
				return true
			}
		}
	}
	return false
}

func gatewayAddrSummary(gw *unstructured.Unstructured) string {
	raw, _, _ := unstructured.NestedSlice(gw.Object, "status", "addresses")
	var out []string
	for _, x := range raw {
		if m, ok := x.(map[string]any); ok {
			if v, _ := m["value"].(string); v != "" {
				out = append(out, v)
			}
		}
	}
	return strings.Join(out, ",")
}

func gatewayHasTLS(gw *unstructured.Unstructured) bool {
	raw, _, _ := unstructured.NestedSlice(gw.Object, "spec", "listeners")
	for _, x := range raw {
		if m, ok := x.(map[string]any); ok {
			proto, _ := m["protocol"].(string)
			if strings.EqualFold(proto, "HTTPS") || strings.EqualFold(proto, "TLS") {
				return true
			}
		}
	}
	return false
}

func isPodReady(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// FormatExposureChain renders rep.Chain as a compact ASCII or Unicode tree.
func FormatExposureChain(rep ExposureReport, ascii bool) []string {
	arrow := " → "
	branch := "└─ "
	if ascii {
		arrow = " -> "
		branch = "`- "
	}
	var lines []string
	if rep.External {
		lines = append(lines, "Internet"+arrow+"(external exposure)")
	} else {
		lines = append(lines, "Cluster-internal only")
	}
	indent := ""
	next := func(label string) {
		lines = append(lines, indent+branch+label)
		indent += "   "
	}
	if len(rep.Chain.Entries) > 0 {
		var parts []string
		for _, e := range rep.Chain.Entries {
			s := e.Kind + " " + e.Label
			if e.Parent != nil {
				gw := e.Parent.Namespace + "/" + e.Parent.Name
				if e.Address != "" {
					gw += " (" + e.Address + ")"
				}
				s = "Gateway " + gw + arrow + s
			}
			if e.TLS {
				s += " [TLS]"
			}
			parts = append(parts, s)
		}
		next(strings.Join(parts, " | "))
	}
	if len(rep.Chain.Services) > 0 {
		var parts []string
		for _, s := range rep.Chain.Services {
			parts = append(parts, "Service "+s.Label+" ("+s.Detail+")")
		}
		next(strings.Join(parts, " | "))
	}
	if len(rep.Chain.Endpoints) > 0 {
		var parts []string
		for _, e := range rep.Chain.Endpoints {
			parts = append(parts, "Endpoints "+e.Label+" ("+e.Detail+")")
		}
		next(strings.Join(parts, " | "))
	}
	if len(rep.Chain.Pods) > 0 {
		var parts []string
		for i, p := range rep.Chain.Pods {
			if i >= 4 {
				parts = append(parts, fmt.Sprintf("+%d more", len(rep.Chain.Pods)-4))
				break
			}
			parts = append(parts, "Pod "+p.Label)
		}
		next(strings.Join(parts, ", "))
	}
	if len(rep.Chain.Nodes) > 0 {
		var parts []string
		for _, n := range rep.Chain.Nodes {
			parts = append(parts, "Node "+n.Label)
		}
		next(strings.Join(parts, ", "))
	}
	return lines
}
