package resource

import (
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// Containers is a pseudo-kind for the containers of a pod (the third level of
// the Deployment → Pods → Containers navigation stack). It is not an API
// resource: it is not part of Builtins() nor of any Registry, and is only
// returned in the Snapshot of engine.Containers.
var Containers = Kind{
	GVR:        schema.GroupVersionResource{Version: "v1", Resource: "containers"},
	GVK:        schema.GroupVersionKind{Version: "v1", Kind: "Container"},
	Namespaced: true,
	Aliases:    []string{"co"},
	Singular:   "container",
}

// ContainerRef returns the reference of one container of a pod. Its Name is
// "<pod>/<container>" and its UID "<pod UID>/<container>", so a row stays
// unique and selectable; ParseContainerRef gives the pod and container back
// (logs, exec, port-forward on a container).
func ContainerRef(pod Ref, container string) Ref {
	uid := types.UID("")
	if pod.UID != "" {
		uid = types.UID(string(pod.UID) + "/" + container)
	}
	return Ref{Kind: Containers.ID(), Namespace: pod.Namespace, Name: pod.Name + "/" + container, UID: uid}
}

// ParseContainerRef splits a container reference built by ContainerRef into
// the pod reference and the container name.
func ParseContainerRef(r Ref) (pod Ref, container string, ok bool) {
	if r.Kind != Containers.ID() {
		return Ref{}, "", false
	}
	podName, container, ok := strings.Cut(r.Name, "/")
	if !ok || podName == "" || container == "" {
		return Ref{}, "", false
	}
	pod = Ref{Kind: Pods.ID(), Namespace: r.Namespace, Name: podName}
	if uid, _, found := strings.Cut(string(r.UID), "/"); found {
		pod.UID = types.UID(uid)
	}
	return pod, container, true
}
