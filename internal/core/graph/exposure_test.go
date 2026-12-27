package graph

import (
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestComputeExposureGatewayAndNetworkPolicies(t *testing.T) {
	pt := networkingv1.PathTypePrefix
	port80 := intstr.FromInt32(8080)
	snap := ExposureSnapshot{
		Deployments: []*appsv1.Deployment{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "api"},
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "api"}},
				},
			},
		}},
		Pods: []*corev1.Pod{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "api-1", Labels: map[string]string{"app": "api"}},
			Spec:       corev1.PodSpec{NodeName: "node-1"},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		}},
		Services: []*corev1.Service{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "api-svc"},
			Spec: corev1.ServiceSpec{
				Type:     corev1.ServiceTypeClusterIP,
				Selector: map[string]string{"app": "api"},
				Ports:    []corev1.ServicePort{{Port: 8080}},
			},
		}},
		EndpointSlices: []*discoveryv1.EndpointSlice{{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "payments", Name: "api-svc-1",
				Labels: map[string]string{"kubernetes.io/service-name": "api-svc"},
			},
			Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.1"}, Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)}}},
		}},
		Ingresses: []*networkingv1.Ingress{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "api-ing"},
			Spec: networkingv1.IngressSpec{
				TLS: []networkingv1.IngressTLS{{Hosts: []string{"api.example.com"}, SecretName: "tls"}},
				Rules: []networkingv1.IngressRule{{
					Host: "api.example.com",
					IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
						Paths: []networkingv1.HTTPIngressPath{{
							Path: "/v1", PathType: &pt,
							Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: "api-svc"}},
						}},
					}},
				}},
			},
		}},
		Gateways: []*unstructured.Unstructured{{Object: map[string]any{
			"apiVersion": "gateway.networking.k8s.io/v1",
			"kind":       "Gateway",
			"metadata":   map[string]any{"namespace": "infra", "name": "edge"},
			"spec":       map[string]any{"listeners": []any{map[string]any{"protocol": "HTTPS", "port": int64(443)}}},
			"status":     map[string]any{"addresses": []any{map[string]any{"value": "203.0.113.5"}}},
		}}},
		HTTPRoutes: []*unstructured.Unstructured{{Object: map[string]any{
			"apiVersion": "gateway.networking.k8s.io/v1",
			"kind":       "HTTPRoute",
			"metadata":   map[string]any{"namespace": "payments", "name": "api-route"},
			"spec": map[string]any{
				"hostnames":  []any{"gw.example.com"},
				"parentRefs": []any{map[string]any{"namespace": "infra", "name": "edge"}},
				"rules":      []any{map[string]any{"backendRefs": []any{map[string]any{"name": "api-svc", "port": int64(8080)}}}},
			},
		}}},
		NetworkPolicies: []*networkingv1.NetworkPolicy{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "allow-ing"},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
				Ingress: []networkingv1.NetworkPolicyIngressRule{{
					From:  []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"env": "prod"}}}},
					Ports: []networkingv1.NetworkPolicyPort{{Port: &port80}},
				}},
			},
		}},
	}

	rep := ComputeExposure(resource.Ref{Kind: resource.Deployments.ID(), Namespace: "payments", Name: "api"}, snap)
	if !rep.External {
		t.Fatalf("expected external exposure, got %+v", rep)
	}
	if len(rep.Chain.Entries) != 2 || len(rep.Chain.Services) != 1 || len(rep.Chain.Endpoints) != 1 || len(rep.Chain.Pods) != 1 || len(rep.Chain.Nodes) != 1 {
		t.Fatalf("incomplete exposure chain: %+v", rep.Chain)
	}
	if rep.NetPol.IngressMode != "restricted" || rep.NetPol.EgressMode != "deny-all" {
		t.Fatalf("unexpected NetPol summary: %+v", rep.NetPol)
	}

	unicodeLines := strings.Join(FormatExposureChain(rep, false), "\n")
	asciiLines := strings.Join(FormatExposureChain(rep, true), "\n")
	if !strings.Contains(unicodeLines, "→") || !strings.Contains(unicodeLines, "Gateway infra/edge (203.0.113.5)") {
		t.Fatalf("unexpected unicode chain:\n%s", unicodeLines)
	}
	if strings.Contains(asciiLines, "→") || !strings.Contains(asciiLines, "->") {
		t.Fatalf("ascii chain contains unicode arrow:\n%s", asciiLines)
	}
}

func TestComputeExposureInternalAndOpenNetPol(t *testing.T) {
	snap := ExposureSnapshot{
		Pods: []*corev1.Pod{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "dev", Name: "worker", Labels: map[string]string{"app": "worker"}},
		}},
		Services: []*corev1.Service{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "dev", Name: "worker-svc"},
			Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, Selector: map[string]string{"app": "worker"}},
		}},
	}
	rep := ComputeExposure(resource.Ref{Kind: resource.Pods.ID(), Namespace: "dev", Name: "worker"}, snap)
	if rep.External {
		t.Fatalf("ClusterIP must not be external: %+v", rep)
	}
	if rep.NetPol.IngressMode != "open" || rep.NetPol.EgressMode != "open" {
		t.Fatalf("expected open NetPol, got %+v", rep.NetPol)
	}
}

func TestEvalNetworkPoliciesModes(t *testing.T) {
	in, eg := networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress
	port := intstr.FromInt32(443)
	all := &metav1.LabelSelector{}
	from := func(peers ...networkingv1.NetworkPolicyPeer) networkingv1.NetworkPolicyIngressRule {
		return networkingv1.NetworkPolicyIngressRule{From: peers}
	}
	pol := func(name string, types []networkingv1.PolicyType, rules ...networkingv1.NetworkPolicyIngressRule) *networkingv1.NetworkPolicy {
		return &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: name},
			Spec:       networkingv1.NetworkPolicySpec{PolicyTypes: types, Ingress: rules},
		}
	}
	for name, tc := range map[string]struct {
		policies        []*networkingv1.NetworkPolicy
		ingress, egress string
		allow           string
	}{
		"no policy":     {nil, NetPolOpen, NetPolOpen, ""},
		"deny ingress":  {[]*networkingv1.NetworkPolicy{pol("d", []networkingv1.PolicyType{in})}, NetPolDenyAll, NetPolOpen, ""},
		"egress only":   {[]*networkingv1.NetworkPolicy{pol("e", []networkingv1.PolicyType{eg})}, NetPolOpen, NetPolDenyAll, ""},
		"allow any":     {[]*networkingv1.NetworkPolicy{pol("x", nil, from())}, NetPolOpen, NetPolOpen, "from any on all ports"},
		"any, one port": {[]*networkingv1.NetworkPolicy{pol("x", nil, networkingv1.NetworkPolicyIngressRule{Ports: []networkingv1.NetworkPolicyPort{{Port: &port}}})}, NetPolRestricted, NetPolOpen, "from any on 443/TCP"},
		"all namespaces": {
			[]*networkingv1.NetworkPolicy{pol("x", nil, from(networkingv1.NetworkPolicyPeer{NamespaceSelector: all}))},
			NetPolCluster, NetPolOpen, "from all namespaces on all ports",
		},
		"same namespace": {
			[]*networkingv1.NetworkPolicy{pol("x", nil, from(networkingv1.NetworkPolicyPeer{PodSelector: all}))},
			NetPolRestricted, NetPolOpen, "from all pods of this namespace on all ports",
		},
		// Policies add up: a deny-all next to an allow-any does not deny.
		"union": {[]*networkingv1.NetworkPolicy{pol("a", nil, from()), pol("d", []networkingv1.PolicyType{in})}, NetPolOpen, NetPolOpen, "from any on all ports"},
	} {
		got := evalNetworkPolicies("a", map[string]string{"app": "x"}, tc.policies)
		if got.IngressMode != tc.ingress || got.EgressMode != tc.egress || strings.Join(got.IngressAllow, ";") != tc.allow {
			t.Errorf("%s: got %s/%s %q, want %s/%s %q", name, got.IngressMode, got.EgressMode, got.IngressAllow, tc.ingress, tc.egress, tc.allow)
		}
	}
}

// Policies select pods by labels a Service's selector may not mention.
func TestServiceExposureUsesPodLabels(t *testing.T) {
	snap := ExposureSnapshot{
		Pods:     []*corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "p", Labels: map[string]string{"app": "api", "tier": "web"}}}},
		Services: []*corev1.Service{{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "s"}, Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "api"}}}},
		NetworkPolicies: []*networkingv1.NetworkPolicy{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "web"},
			Spec:       networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"tier": "web"}}},
		}},
	}
	rep := ComputeExposure(resource.Ref{Kind: resource.Services.ID(), Namespace: "a", Name: "s"}, snap)
	if rep.NetPol.IngressMode != NetPolDenyAll {
		t.Fatalf("policy on a pod label missed: %+v", rep.NetPol)
	}
}

func TestMeshRouteIsNotExternal(t *testing.T) {
	snap := ExposureSnapshot{
		Services: []*corev1.Service{{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "s"}}},
		HTTPRoutes: []*unstructured.Unstructured{{Object: map[string]any{
			"metadata": map[string]any{"namespace": "a", "name": "mesh"},
			"spec": map[string]any{
				"parentRefs": []any{map[string]any{"group": "", "kind": "Service", "name": "s"}},
				"rules":      []any{map[string]any{"backendRefs": []any{map[string]any{"name": "s"}}}},
			},
		}}},
	}
	rep := ComputeExposure(resource.Ref{Kind: resource.Services.ID(), Namespace: "a", Name: "s"}, snap)
	if rep.External || len(rep.Chain.Entries) != 1 || rep.Chain.Entries[0].Parent != nil {
		t.Fatalf("mesh route reported as external: %+v", rep)
	}
}
