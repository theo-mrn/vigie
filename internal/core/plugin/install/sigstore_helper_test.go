package install

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"testing"

	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	protorekor "github.com/sigstore/protobuf-specs/gen/pb-go/rekor/v1"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore-go/pkg/tlog"
	"github.com/sigstore/sigstore-go/pkg/verify"
)

// testSigstore is a local, in-memory Sigstore (Fulcio CA, Rekor log, TSA)
// from sigstore-go's test utilities, producing real v0.3 bundles that the
// production verification path checks end to end.
type testSigstore struct {
	t  *testing.T
	vs *ca.VirtualSigstore
}

func newTestSigstore(t *testing.T) *testSigstore {
	t.Helper()
	vs, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatal(err)
	}
	return &testSigstore{t: t, vs: vs}
}

// verifier verifies against the virtual instance. The virtual Fulcio does
// not embed SCTs, so the SCT requirement of production is dropped; the
// transparency log and timestamps are still required.
func (s *testSigstore) verifier() *SigVerifier {
	return NewSigVerifier(func(context.Context) (root.TrustedMaterial, error) { return s.vs, nil },
		verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1))
}

// sign returns a Sigstore bundle (JSON) of a keyless signature over
// artifact by a certificate for identity, issued by issuer.
func (s *testSigstore) sign(identity, issuer string, artifact []byte) []byte {
	t := s.t
	t.Helper()
	ent, err := s.vs.Sign(identity, issuer, artifact)
	if err != nil {
		t.Fatal(err)
	}
	vc, err := ent.VerificationContent()
	if err != nil {
		t.Fatal(err)
	}
	cert := vc.(*bundle.Certificate).Certificate()
	sc, err := ent.SignatureContent()
	if err != nil {
		t.Fatal(err)
	}
	ms := sc.MessageSignatureContent()
	tss, err := ent.Timestamps()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := ent.TlogEntries()
	if err != nil {
		t.Fatal(err)
	}
	tle := entries[0].TransparencyLogEntry()
	tle.KindVersion = &protorekor.KindVersion{Kind: "hashedrekord", Version: "0.0.1"}
	set, err := s.vs.RekorSignPayload(tlog.RekorPayload{
		Body:           base64.StdEncoding.EncodeToString(tle.CanonicalizedBody),
		IntegratedTime: tle.IntegratedTime,
		LogIndex:       tle.LogIndex,
		LogID:          hex.EncodeToString(tle.LogId.KeyId),
	})
	if err != nil {
		t.Fatal(err)
	}
	tle.InclusionPromise = &protorekor.InclusionPromise{SignedEntryTimestamp: set}
	ip, err := s.vs.GetInclusionProof(tle.CanonicalizedBody)
	if err != nil {
		t.Fatal(err)
	}
	rootHash, _ := hex.DecodeString(*ip.RootHash)
	var hashes [][]byte
	for _, h := range ip.Hashes {
		b, _ := hex.DecodeString(h)
		hashes = append(hashes, b)
	}
	tle.InclusionProof = &protorekor.InclusionProof{
		LogIndex: *ip.LogIndex, RootHash: rootHash, TreeSize: *ip.TreeSize, Hashes: hashes,
		Checkpoint: &protorekor.Checkpoint{Envelope: *ip.Checkpoint},
	}
	var rfc []*protocommon.RFC3161SignedTimestamp
	for _, ts := range tss {
		rfc = append(rfc, &protocommon.RFC3161SignedTimestamp{SignedTimestamp: ts})
	}
	pb := &protobundle.Bundle{
		MediaType: "application/vnd.dev.sigstore.bundle.v0.3+json",
		VerificationMaterial: &protobundle.VerificationMaterial{
			Content:                   &protobundle.VerificationMaterial_Certificate{Certificate: &protocommon.X509Certificate{RawBytes: cert.Raw}},
			TlogEntries:               []*protorekor.TransparencyLogEntry{tle},
			TimestampVerificationData: &protobundle.TimestampVerificationData{Rfc3161Timestamps: rfc},
		},
		Content: &protobundle.Bundle_MessageSignature{MessageSignature: &protocommon.MessageSignature{
			MessageDigest: &protocommon.HashOutput{Algorithm: protocommon.HashAlgorithm_SHA2_256, Digest: ms.Digest()},
			Signature:     ms.Signature(),
		}},
	}
	b, err := bundle.NewBundle(pb)
	if err != nil {
		t.Fatalf("bundle: %v", err)
	}
	data, err := b.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	return data
}

const testWorkflow = "https://github.com/acme/vigie-argo/.github/workflows/release.yml@refs/tags/v1.2.0"

func TestVirtualSigstoreBundleVerifies(t *testing.T) {
	s := newTestSigstore(t)
	artifact := []byte("checksums")
	b := s.sign(testWorkflow, GitHubActionsIssuer, artifact)
	v := s.verifier().VerifyBlob(context.Background(), b, artifact, GitHubIdentity("acme", "vigie-argo", TagRegexp("v1.2.0")))
	if v.Err != nil || !v.Signed {
		t.Fatalf("verification: %+v", v)
	}
	if v.Identity != testWorkflow || v.Issuer != GitHubActionsIssuer {
		t.Errorf("identity %q issuer %q", v.Identity, v.Issuer)
	}
}

type rootMaterial = root.TrustedMaterial
