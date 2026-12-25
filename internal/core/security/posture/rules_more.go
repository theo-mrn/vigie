package posture

import (
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

// Image and network rule IDs.
const (
	RuleMutableTag        = "VIG-IMG-001"
	RuleNoDigest          = "VIG-IMG-002"
	RuleRegistry          = "VIG-IMG-003"
	RuleNoNetworkPolicy   = "VIG-NET-001"
	RuleLoadBalancer      = "VIG-NET-002"
	RuleNodePort          = "VIG-NET-003"
	RuleIngressTLS        = "VIG-NET-004"
	RuleServiceExternalIP = "VIG-NET-005"
)

// maxListed caps the number of items quoted in a finding detail.
const maxListed = 6

// --- Pod Security Standards ----------------------------------------------------

func pssRules() []*rule {
	return []*rule{
		workloadRule(RulePSSBaseline, `Fails Pod Security Standard "baseline"`, security.SeverityHigh,
			func(w *Workload) *result {
				level, vs := w.Level()
				if level != LevelPrivileged {
					return nil
				}
				return &result{
					sev: security.SeverityHigh,
					detail: "Only the privileged profile admits this pod; baseline violations: " +
						capped(violationsAt(vs, LevelBaseline)) + ".",
					fix: enforceFix(w, LevelBaseline),
				}
			}),
		workloadRule(RulePSSRestricted, `Fails Pod Security Standard "restricted"`, security.SeverityInfo,
			func(w *Workload) *result {
				level, vs := w.Level()
				if level != LevelBaseline {
					return nil
				}
				return &result{
					sev:    security.SeverityInfo,
					detail: "The pod meets baseline but not restricted: " + capped(violationsAt(vs, LevelRestricted)) + ".",
					fix:    enforceFix(w, LevelRestricted),
				}
			}),
	}
}

func violationsAt(vs []Violation, l PSSLevel) []string {
	var out []string
	for _, v := range vs {
		if v.Level == l {
			out = append(out, v.Message)
		}
	}
	return out
}

func capped(items []string) string {
	if len(items) <= maxListed {
		return strings.Join(items, "; ")
	}
	return strings.Join(items[:maxListed], "; ") + "; and " + strconv.Itoa(len(items)-maxListed) + " more"
}

func enforceFix(w *Workload, l PSSLevel) string {
	ns := w.Ref.Namespace
	if ns == "" {
		ns = "<namespace>"
	}
	return "# Fix the violations (each has its own VIG-POD finding with a remediation),\n" +
		"# then enforce the profile on the namespace (warn first to find offenders).\n" +
		"apiVersion: v1\nkind: Namespace\nmetadata:\n  name: " + ns + "\n  labels:\n" +
		"    pod-security.kubernetes.io/warn: " + l.String() + "\n" +
		"    pod-security.kubernetes.io/enforce: " + l.String()
}

// --- images ----------------------------------------------------------------------

// imageRef is a parsed container image reference.
type imageRef struct {
	registry   string // "docker.io", "ghcr.io"…
	repository string // "library/nginx"
	tag        string
	digest     string
}

// name is the fully qualified repository: "docker.io/library/nginx".
func (r imageRef) name() string { return r.registry + "/" + r.repository }

// parseImage parses an image reference without validating it, following
// the Docker normalization rules (implicit docker.io and library/).
func parseImage(s string) imageRef {
	var r imageRef
	if i := strings.IndexByte(s, '@'); i >= 0 {
		s, r.digest = s[:i], s[i+1:]
	}
	if j := strings.LastIndexByte(s, ':'); j > strings.LastIndexByte(s, '/') {
		s, r.tag = s[:j], s[j+1:]
	}
	if i := strings.IndexByte(s, '/'); i >= 0 && (strings.ContainsAny(s[:i], ".:") || s[:i] == "localhost") {
		r.registry, r.repository = s[:i], s[i+1:]
	} else {
		r.registry, r.repository = "docker.io", s
	}
	if r.registry == "index.docker.io" || r.registry == "registry-1.docker.io" {
		r.registry = "docker.io"
	}
	if r.registry == "docker.io" && !strings.Contains(r.repository, "/") {
		r.repository = "library/" + r.repository
	}
	return r
}

// hasPrefixPath reports whether s starts with prefix p on a path boundary.
func hasPrefixPath(s, p string) bool {
	if !strings.HasPrefix(s, p) {
		return false
	}
	if len(s) == len(p) || strings.HasSuffix(p, "/") {
		return true
	}
	return s[len(p)] == '/'
}

// RegistryAllowed reports whether image matches one of the allowed registry
// prefixes, either as written or fully qualified. When allowed is empty,
// every image is permitted.
func RegistryAllowed(image string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	return registryAllowed(image, allowed)
}

// registryAllowed reports whether image matches one of the allowed prefixes,
// either as written or fully qualified.
func registryAllowed(image string, allowed []string) bool {
	ref := parseImage(image)
	raw := image
	if i := strings.IndexByte(raw, '@'); i >= 0 {
		raw = raw[:i]
	}
	if j := strings.LastIndexByte(raw, ':'); j > strings.LastIndexByte(raw, '/') {
		raw = raw[:j]
	}
	for _, p := range allowed {
		p = strings.TrimSpace(p)
		if p != "" && (hasPrefixPath(ref.name(), p) || hasPrefixPath(raw, p)) {
			return true
		}
	}
	return false
}

func imageRules(opts Options) []*rule {
	rules := []*rule{
		workloadRule(RuleMutableTag, "Mutable image tag", security.SeverityMedium, func(w *Workload) *result {
			return imageCheck(w, func(img string) bool {
				r := parseImage(img)
				return r.digest == "" && (r.tag == "" || r.tag == "latest")
			},
				security.SeverityMedium,
				"use the mutable tag \"latest\" (explicitly or by default): the running code changes on any pull and rollbacks are unreliable",
				"Pin an immutable version, ideally by digest.", "<repository>:<version>@sha256:<digest>")
		}),
		workloadRule(RuleNoDigest, "Image not pinned by digest", security.SeverityLow, func(w *Workload) *result {
			return imageCheck(w, func(img string) bool { r := parseImage(img); return r.digest == "" && r.tag != "" && r.tag != "latest" },
				security.SeverityLow,
				"are referenced by tag only: a tag can be moved to different content (supply-chain risk)",
				"Reference images by digest (tools like crane or skopeo print it).", "<repository>:<tag>@sha256:<digest>")
		}),
	}
	allowed := slices.Clone(opts.AllowedRegistries)
	allowed = slices.DeleteFunc(allowed, func(s string) bool { return strings.TrimSpace(s) == "" })
	if len(allowed) > 0 {
		rules = append(rules, workloadRule(RuleRegistry, "Image from unapproved registry", security.SeverityHigh,
			func(w *Workload) *result {
				return imageCheck(w, func(img string) bool { return !registryAllowed(img, allowed) },
					security.SeverityHigh,
					"come from registries outside the allow-list ("+strings.Join(allowed, ", ")+")",
					"Pull images only from approved registries (mirror the image if needed).", strings.TrimSuffix(allowed[0], "/")+"/<image>:<version>")
			}))
	}
	return rules
}

func imageCheck(w *Workload, bad func(image string) bool, sev security.Severity, what, comment, example string) *result {
	var items []string
	var patches []patch
	visitContainers(w.Spec, func(c container) {
		if c.list == "ephemeralContainers" || c.image == "" {
			return
		}
		if bad(c.image) {
			items = append(items, strconv.Quote(c.name)+" ("+c.image+")")
			patches = append(patches, patch{list: c.list, name: c.name, lines: []string{"image: " + example}})
		}
	})
	if len(items) == 0 {
		return nil
	}
	return &result{
		sev:    sev,
		detail: "Images of " + containerWord(len(items)) + " " + capped(items) + " " + what + ".",
		fix:    w.fix(comment, containerBody(patches)),
	}
}

// --- namespaces & network --------------------------------------------------------

func networkRules(opts Options) []*rule {
	rules := []*rule{
		{id: RuleLoadBalancer, title: "Service exposed through a load balancer", sev: security.SeverityMedium,
			applies: kindIs(kindServices), check: checkLoadBalancer},
		{id: RuleNodePort, title: "Service exposed on node ports", sev: security.SeverityMedium,
			applies: kindIs(kindServices), check: checkNodePort},
		{id: RuleServiceExternalIP, title: "Service with externalIPs", sev: security.SeverityMedium,
			applies: kindIs(kindServices), check: checkExternalIPs},
		{id: RuleIngressTLS, title: "Ingress without TLS", sev: security.SeverityMedium,
			applies: kindIs(kindIngresses), check: checkIngressTLS},
	}
	if np := opts.NetworkPolicies; np != nil {
		rules = append(rules, &rule{
			id: RuleNoNetworkPolicy, title: "Namespace without NetworkPolicy", sev: security.SeverityMedium,
			applies: kindIs(kindNamespaces), volatile: true,
			check: func(r *rule, k resource.Kind, obj runtime.Object) []security.Finding {
				return checkNetworkPolicies(r, k, obj, np)
			},
		})
	}
	return rules
}

func serviceOf(k resource.Kind, obj runtime.Object) (*corev1.Service, resource.Ref, bool) {
	svc, ok := Typed(k, obj).(*corev1.Service)
	if !ok {
		return nil, resource.Ref{}, false
	}
	return svc, resource.Ref{Kind: k.ID(), Namespace: svc.Namespace, Name: svc.Name, UID: svc.UID}, true
}

// trafficPolicyNote explains externalTrafficPolicy=Cluster.
func trafficPolicyNote(svc *corev1.Service) string {
	if svc.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyLocal {
		return " externalTrafficPolicy is Local: client source IPs are preserved."
	}
	return " externalTrafficPolicy is Cluster: traffic is SNATed (client IPs are lost for ipBlock NetworkPolicies " +
		"and logs) and may hop to another node; use Local to preserve them."
}

// internalLBAnnotations mark cloud load balancers reachable only from the VPC.
var internalLBAnnotations = map[string]string{
	"service.beta.kubernetes.io/aws-load-balancer-internal":              "",
	"service.beta.kubernetes.io/aws-load-balancer-scheme":                "internal",
	"service.beta.kubernetes.io/azure-load-balancer-internal":            "true",
	"networking.gke.io/load-balancer-type":                               "Internal",
	"cloud.google.com/load-balancer-type":                                "Internal",
	"service.beta.kubernetes.io/oci-load-balancer-internal":              "true",
	"service.beta.kubernetes.io/openstack-internal-load-balancer":        "true",
	"service.beta.kubernetes.io/alibaba-cloud-loadbalancer-address-type": "intranet",
}

func isInternalLB(svc *corev1.Service) bool {
	for k, want := range internalLBAnnotations {
		if v, ok := svc.Annotations[k]; ok && (want == "" || strings.EqualFold(v, want)) && v != "false" {
			return true
		}
	}
	return false
}

func checkLoadBalancer(r *rule, k resource.Kind, obj runtime.Object) []security.Finding {
	svc, ref, ok := serviceOf(k, obj)
	if !ok || svc.Spec.Type != corev1.ServiceTypeLoadBalancer {
		return nil
	}
	sev := security.SeverityMedium
	var detail string
	switch {
	case isInternalLB(svc):
		sev = security.SeverityLow
		detail = "Service " + svc.Name + " is exposed through an internal cloud load balancer (reachable from the private network)."
	case len(svc.Spec.LoadBalancerSourceRanges) > 0:
		sev = security.SeverityLow
		detail = "Service " + svc.Name + " is exposed through a load balancer restricted to " +
			strings.Join(svc.Spec.LoadBalancerSourceRanges, ", ") + "."
	default:
		detail = "Service " + svc.Name + " is exposed to the Internet through a load balancer, reachable from any address " +
			"(no loadBalancerSourceRanges)."
	}
	if svc.Spec.AllocateLoadBalancerNodePorts == nil || *svc.Spec.AllocateLoadBalancerNodePorts {
		detail += " Node ports are also opened on every node."
	}
	detail += trafficPolicyNote(svc)
	fix := "# Restrict the sources (or use an internal load balancer / an Ingress with TLS and auth).\n" +
		"spec:\n  loadBalancerSourceRanges:\n    - 203.0.113.0/24\n  externalTrafficPolicy: Local\n" +
		"  allocateLoadBalancerNodePorts: false"
	return []security.Finding{r.finding(ref, sev, detail, fix)}
}

func checkNodePort(r *rule, k resource.Kind, obj runtime.Object) []security.Finding {
	svc, ref, ok := serviceOf(k, obj)
	if !ok || svc.Spec.Type != corev1.ServiceTypeNodePort {
		return nil
	}
	var ports []string
	for _, p := range svc.Spec.Ports {
		if p.NodePort != 0 {
			ports = append(ports, strconv.Itoa(int(p.NodePort)))
		}
	}
	which := "a port"
	if len(ports) > 0 {
		which = "port " + strings.Join(ports, ", ")
	}
	detail := "Service " + svc.Name + " opens " + which + " on every node: anyone who can reach a node IP reaches the " +
		"pods, without the TLS, authentication or rate limiting of an Ingress." + trafficPolicyNote(svc)
	fix := "# Keep the Service internal and expose it through an Ingress or Gateway with TLS.\nspec:\n  type: ClusterIP"
	return []security.Finding{r.finding(ref, security.SeverityMedium, detail, fix)}
}

func checkExternalIPs(r *rule, k resource.Kind, obj runtime.Object) []security.Finding {
	svc, ref, ok := serviceOf(k, obj)
	if !ok || len(svc.Spec.ExternalIPs) == 0 {
		return nil
	}
	detail := "Service " + svc.Name + " declares externalIPs " + strings.Join(svc.Spec.ExternalIPs, ", ") +
		": whoever can set them can intercept traffic to those IPs cluster-wide (CVE-2020-8554)."
	fix := "# Remove externalIPs; use a LoadBalancer or Ingress, and block the field with an admission policy.\n" +
		"spec:\n  externalIPs: []"
	return []security.Finding{r.finding(ref, security.SeverityMedium, detail, fix)}
}

func checkIngressTLS(r *rule, k resource.Kind, obj runtime.Object) []security.Finding {
	ing, ok := Typed(k, obj).(*networkingv1.Ingress)
	if !ok {
		return nil
	}
	ref := resource.Ref{Kind: k.ID(), Namespace: ing.Namespace, Name: ing.Name, UID: ing.UID}
	covered := map[string]bool{}
	wildcard := false
	for _, t := range ing.Spec.TLS {
		if len(t.Hosts) == 0 {
			wildcard = true
		}
		for _, h := range t.Hosts {
			covered[h] = true
		}
	}
	var hosts []string
	for _, rl := range ing.Spec.Rules {
		if rl.Host != "" && !hostCovered(rl.Host, covered) && !slices.Contains(hosts, rl.Host) {
			hosts = append(hosts, rl.Host)
		}
	}
	var detail string
	switch {
	case len(ing.Spec.TLS) == 0:
		detail = "Ingress " + ing.Name + " serves plain HTTP: credentials and session cookies travel unencrypted."
	case len(hosts) > 0 && !wildcard:
		detail = "Ingress " + ing.Name + " has no TLS for " + strings.Join(hosts, ", ") + ": that traffic is unencrypted."
	default:
		return nil
	}
	host := "app.example.com"
	if len(ing.Spec.Rules) > 0 && ing.Spec.Rules[0].Host != "" {
		host = ing.Spec.Rules[0].Host
	}
	fix := "# Terminate TLS on the Ingress (cert-manager can issue the certificate).\n" +
		"spec:\n  tls:\n    - hosts:\n        - " + host + "\n      secretName: " + ing.Name + "-tls"
	return []security.Finding{r.finding(ref, security.SeverityMedium, detail, fix)}
}

// hostCovered reports whether host matches a TLS host, wildcards included.
func hostCovered(host string, tlsHosts map[string]bool) bool {
	if tlsHosts[host] {
		return true
	}
	if i := strings.IndexByte(host, '.'); i > 0 {
		return tlsHosts["*"+host[i:]]
	}
	return false
}

func checkNetworkPolicies(r *rule, k resource.Kind, obj runtime.Object, np NetworkPolicyLister) []security.Finding {
	ns, ok := Typed(k, obj).(*corev1.Namespace)
	if !ok || ns.Status.Phase == corev1.NamespaceTerminating {
		return nil
	}
	pols, err := np.NetworkPolicies(ns.Name)
	if err != nil || len(pols) > 0 {
		return nil
	}
	ref := resource.Ref{Kind: k.ID(), Name: ns.Name, UID: ns.UID}
	detail := "Namespace " + ns.Name + " has no NetworkPolicy: its pods accept traffic from every pod in the cluster " +
		"and can reach anything (no segmentation, easy lateral movement)."
	fix := "# Start from default-deny, then allow the flows you need (DNS egress at least).\n" +
		"apiVersion: networking.k8s.io/v1\nkind: NetworkPolicy\nmetadata:\n  name: default-deny\n  namespace: " + ns.Name +
		"\nspec:\n  podSelector: {}\n  policyTypes: [Ingress, Egress]"
	return []security.Finding{r.finding(ref, security.SeverityMedium, detail, fix)}
}
