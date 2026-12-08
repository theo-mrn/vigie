package cluster

// Legacy kubeconfig auth providers (users[].user.auth-provider). client-go
// only knows the ones a program links in: without this, a context using
// "auth-provider: name: oidc" fails with `no Auth Provider found for name
// "oidc"`, while kubectl works. gcp and azure were removed from client-go
// (they point to their exec plugins); exec plugins need no registration.
import _ "k8s.io/client-go/plugin/pkg/client/auth/oidc"
