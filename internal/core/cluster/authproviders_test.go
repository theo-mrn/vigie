package cluster_test

import (
	"path/filepath"
	"testing"

	"k8s.io/client-go/rest"

	"github.com/theo-mrn/vigie/internal/core/cluster"
)

// A context using the legacy oidc auth provider gets an HTTP client, as
// with kubectl (it failed with `no Auth Provider found for name "oidc"`).
func TestOIDCAuthProvider(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	write(t, path, `apiVersion: v1
kind: Config
current-context: corp
clusters:
- name: corp
  cluster: {server: "https://corp.invalid"}
contexts:
- name: corp
  context: {cluster: corp, user: oidc-user}
users:
- name: oidc-user
  user:
    auth-provider:
      name: oidc
      config:
        idp-issuer-url: https://idp.invalid
        client-id: kubernetes
        id-token: header.payload.signature
`)
	ep, err := cluster.NewKubeconfig(cluster.LoadOptions{Kubeconfig: path}).Endpoint("corp")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rest.HTTPClientFor(ep.REST); err != nil {
		t.Fatalf("HTTP client: %v", err)
	}
}
