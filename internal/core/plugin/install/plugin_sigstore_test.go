package install

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

func TestPluginSigstore(t *testing.T) {
	s := newTestSigstore(t)
	ps := NewPluginSigstore(func(context.Context) (root.TrustedMaterial, error) { return s.vs, nil })
	// The virtual Fulcio embeds no SCT (see testSigstore.verifier).
	ps.options = []verify.VerifierOption{verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1), verify.WithoutStatementPredicate()}
	artifact := []byte("payload")
	b := s.sign(testWorkflow, GitHubActionsIssuer, artifact)
	sum := sha256.Sum256(artifact)
	ctx := context.Background()

	for name, p := range map[string]protocol.SigstoreVerifyParams{
		"artifact": {Bundle: b, Artifact: artifact},
		"digest":   {Bundle: b, ArtifactDigest: "sha256:" + hex.EncodeToString(sum[:])},
	} {
		res, err := ps.Verify(ctx, p)
		if err != nil || !res.Verified || res.Certificate == nil || res.SignedAt.IsZero() {
			t.Fatalf("%s: %+v, %v", name, res, err)
		}
		// No identity is required: the plugin reads it.
		if res.Certificate.Identity != testWorkflow || res.Certificate.Issuer != GitHubActionsIssuer {
			t.Errorf("%s: certificate %+v", name, res.Certificate)
		}
	}
	if res, err := ps.Verify(ctx, protocol.SigstoreVerifyParams{Bundle: b, Artifact: []byte("other")}); err != nil || res.Verified || res.Reason == "" {
		t.Errorf("another artifact: %+v, %v", res, err)
	}
	if res, err := ps.Verify(ctx, protocol.SigstoreVerifyParams{Bundle: []byte(`{"mediaType":"x"}`), Artifact: artifact}); err != nil || res.Verified ||
		!strings.HasPrefix(res.Reason, "invalid signature bundle") {
		t.Errorf("invalid bundle: %+v, %v", res, err)
	}

	offline := NewPluginSigstore(func(context.Context) (root.TrustedMaterial, error) { return nil, errors.New("offline") })
	if _, err := offline.Verify(ctx, protocol.SigstoreVerifyParams{Bundle: b, Artifact: artifact}); err == nil {
		t.Error("no trusted root: no error")
	}
}
