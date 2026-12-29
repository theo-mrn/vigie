package install

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/verify"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// PluginSigstore verifies Sigstore signatures for plugins (sigstore/verify)
// as cosign does by default, with the trusted root Vigie uses for plugin
// signatures, and without checking an identity, which the plugin does with
// what the result says.
type PluginSigstore struct {
	trusted TrustedMaterialFunc
	options []verify.VerifierOption

	mu       sync.Mutex
	verifier *verify.Verifier
}

// NewPluginSigstore returns the verifier of sigstore/verify. The trusted
// root is read on the first verification only.
func NewPluginSigstore(trusted TrustedMaterialFunc) *PluginSigstore {
	return &PluginSigstore{trusted: trusted, options: []verify.VerifierOption{
		verify.WithSignedCertificateTimestamps(1), verify.WithTransparencyLog(1),
		verify.WithObserverTimestamps(1), verify.WithoutStatementPredicate(),
	}}
}

// DefaultPluginSigstore uses the public-good trusted root, cached with the
// one of plugin installs (or VIGIE_SIGSTORE_TRUSTED_ROOT).
func DefaultPluginSigstore() *PluginSigstore {
	return NewPluginSigstore(PublicGoodTrustedRoot(DefaultTUFCacheDir(), SecureClient(&http.Client{})))
}

func (s *PluginSigstore) get(ctx context.Context) (*verify.Verifier, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.verifier != nil {
		return s.verifier, nil
	}
	tm, err := s.trusted(ctx)
	if err != nil {
		return nil, err
	}
	v, err := verify.NewVerifier(tm, s.options...)
	if err != nil {
		return nil, fmt.Errorf("sigstore verifier: %w", err)
	}
	s.verifier = v
	return v, nil
}

// Verify serves sigstore/verify; p was checked by
// protocol.CheckSigstoreVerify.
func (s *PluginSigstore) Verify(ctx context.Context, p protocol.SigstoreVerifyParams) (protocol.SigstoreVerifyResult, error) {
	var b bundle.Bundle
	if err := b.UnmarshalJSON(p.Bundle); err != nil {
		return protocol.SigstoreVerifyResult{Reason: "invalid signature bundle: " + err.Error()}, nil
	}
	v, err := s.get(ctx)
	if err != nil {
		return protocol.SigstoreVerifyResult{}, err
	}
	var artifact verify.ArtifactPolicyOption
	if p.Artifact != nil {
		artifact = verify.WithArtifact(bytes.NewReader(p.Artifact))
	} else {
		raw, err := hex.DecodeString(strings.TrimPrefix(p.ArtifactDigest, "sha256:"))
		if err != nil {
			return protocol.SigstoreVerifyResult{}, err
		}
		artifact = verify.WithArtifactDigest("sha256", raw)
	}
	res, err := v.Verify(&b, verify.NewPolicy(artifact, verify.WithoutIdentitiesUnsafe()))
	if err != nil {
		return protocol.SigstoreVerifyResult{Reason: err.Error()}, nil
	}
	if res.Signature == nil || res.Signature.Certificate == nil {
		return protocol.SigstoreVerifyResult{Reason: "not a keyless signature"}, nil
	}
	c := res.Signature.Certificate
	out := protocol.SigstoreVerifyResult{Verified: true, Certificate: &protocol.SigstoreCertificate{
		Identity: c.SubjectAlternativeName, Issuer: c.Issuer,
		SourceRepository: c.SourceRepositoryURI, SourceDigest: c.SourceRepositoryDigest,
	}}
	if len(res.VerifiedTimestamps) > 0 {
		out.SignedAt = res.VerifiedTimestamps[0].Timestamp.UTC()
	}
	return out, nil
}
