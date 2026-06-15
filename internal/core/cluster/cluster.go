// Package cluster loads kubeconfig contexts and opens sessions: one live
// connection (clients + cache) per context (ARCHITECTURE.md §5.1).
package cluster

// ContextInfo describes a kubeconfig context as listed in the palette.
type ContextInfo struct {
	Name      string
	Cluster   string
	User      string
	Namespace string // default namespace of the context ("" = "default")
	Current   bool   // current-context of the kubeconfig
	// Source is the discovered kubeconfig file the context comes from, ""
	// for the main kubeconfig ($KUBECONFIG or ~/.kube/config).
	Source string
	// Labels come from the Vigie config (contexts.<name>.labels), e.g. env=prod.
	Labels map[string]string
	// Protected is true when the config marks the context protected or labels it env=prod.
	Protected bool
	// ReadOnly is true when write actions are disabled for this context.
	ReadOnly bool
}
