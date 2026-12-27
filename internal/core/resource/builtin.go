package resource

import "k8s.io/apimachinery/pkg/runtime/schema"

// Well-known kinds. Discovery overrides verbs and versions at runtime; this
// table guarantees that the main kinds exist with their usual aliases even
// before discovery (tests, offline startup) and fixes their IDs.
var (
	Pods                   = core("pods", "Pod", true, "po")
	Services               = core("services", "Service", true, "svc")
	ConfigMaps             = core("configmaps", "ConfigMap", true, "cm")
	Secrets                = core("secrets", "Secret", true, "sec")
	Namespaces             = core("namespaces", "Namespace", false, "ns")
	Nodes                  = core("nodes", "Node", false, "no")
	Events                 = core("events", "Event", true, "ev")
	PersistentVolumeClaims = core("persistentvolumeclaims", "PersistentVolumeClaim", true, "pvc")
	PersistentVolumes      = core("persistentvolumes", "PersistentVolume", false, "pv")
	ServiceAccounts        = core("serviceaccounts", "ServiceAccount", true, "sa")
	Endpoints              = core("endpoints", "Endpoints", true, "ep")

	Deployments  = apps("deployments", "Deployment", "deploy", "dp")
	StatefulSets = apps("statefulsets", "StatefulSet", "sts")
	DaemonSets   = apps("daemonsets", "DaemonSet", "ds")
	ReplicaSets  = apps("replicasets", "ReplicaSet", "rs")

	Jobs                     = kind("batch", "v1", "jobs", "Job", true, "job")
	CronJobs                 = kind("batch", "v1", "cronjobs", "CronJob", true, "cj")
	HorizontalPodAutoscalers = kind("autoscaling", "v2", "horizontalpodautoscalers", "HorizontalPodAutoscaler", true, "hpa")
	PodDisruptionBudgets     = kind("policy", "v1", "poddisruptionbudgets", "PodDisruptionBudget", true, "pdb")

	Ingresses       = kind("networking.k8s.io", "v1", "ingresses", "Ingress", true, "ing")
	EndpointSlices  = kind("discovery.k8s.io", "v1", "endpointslices", "EndpointSlice", true, "eps", "endpointslice")
	NetworkPolicies = kind("networking.k8s.io", "v1", "networkpolicies", "NetworkPolicy", true, "netpol")

	Roles               = kind("rbac.authorization.k8s.io", "v1", "roles", "Role", true, "role")
	RoleBindings        = kind("rbac.authorization.k8s.io", "v1", "rolebindings", "RoleBinding", true, "rb")
	ClusterRoles        = kind("rbac.authorization.k8s.io", "v1", "clusterroles", "ClusterRole", false, "cr")
	ClusterRoleBindings = kind("rbac.authorization.k8s.io", "v1", "clusterrolebindings", "ClusterRoleBinding", false, "crb")

	ValidatingWebhookConfigurations   = kind("admissionregistration.k8s.io", "v1", "validatingwebhookconfigurations", "ValidatingWebhookConfiguration", false, "vwc", "validatingwebhooks")
	MutatingWebhookConfigurations     = kind("admissionregistration.k8s.io", "v1", "mutatingwebhookconfigurations", "MutatingWebhookConfiguration", false, "mwc", "mutatingwebhooks")
	ValidatingAdmissionPolicies       = kind("admissionregistration.k8s.io", "v1", "validatingadmissionpolicies", "ValidatingAdmissionPolicy", false, "vap")
	ValidatingAdmissionPolicyBindings = kind("admissionregistration.k8s.io", "v1", "validatingadmissionpolicybindings", "ValidatingAdmissionPolicyBinding", false, "vapb")

	StorageClasses = kind("storage.k8s.io", "v1", "storageclasses", "StorageClass", false, "sc")
	CRDs           = kind("apiextensions.k8s.io", "v1", "customresourcedefinitions", "CustomResourceDefinition", false, "crd", "crds")
)

// VPAKindID is the kind ID of VerticalPodAutoscaler (an optional CRD discovered
// dynamically, intentionally excluded from Builtins).
const VPAKindID = "verticalpodautoscalers.autoscaling.k8s.io"

// Gateway API CRD kind IDs (discovered dynamically, excluded from Builtins).
const (
	GatewayKindID   = "gateways.gateway.networking.k8s.io"
	HTTPRouteKindID = "httproutes.gateway.networking.k8s.io"
	GRPCRouteKindID = "grpcroutes.gateway.networking.k8s.io"
)

// Builtins returns the well-known kinds, in display order.
func Builtins() []Kind {
	return []Kind{
		Pods, Deployments, StatefulSets, DaemonSets, ReplicaSets, Jobs, CronJobs,
		HorizontalPodAutoscalers, PodDisruptionBudgets,
		Services, Ingresses, Endpoints, EndpointSlices, NetworkPolicies, ConfigMaps, Secrets,
		PersistentVolumeClaims, PersistentVolumes, StorageClasses,
		Nodes, Namespaces, Events, ServiceAccounts,
		Roles, RoleBindings, ClusterRoles, ClusterRoleBindings,
		ValidatingWebhookConfigurations, MutatingWebhookConfigurations,
		ValidatingAdmissionPolicies, ValidatingAdmissionPolicyBindings,
		CRDs,
	}
}

var defaultVerbs = []string{"get", "list", "watch", "create", "update", "patch", "delete"}

func core(resource, kindName string, namespaced bool, aliases ...string) Kind {
	return kind("", "v1", resource, kindName, namespaced, aliases...)
}

func apps(resource, kindName string, aliases ...string) Kind {
	return kind("apps", "v1", resource, kindName, true, aliases...)
}

func kind(group, version, resource, kindName string, namespaced bool, aliases ...string) Kind {
	return Kind{
		GVR:        schema.GroupVersionResource{Group: group, Version: version, Resource: resource},
		GVK:        schema.GroupVersionKind{Group: group, Version: version, Kind: kindName},
		Namespaced: namespaced,
		Aliases:    aliases,
		Verbs:      defaultVerbs,
		Singular:   lower(kindName),
	}
}

func lower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}
