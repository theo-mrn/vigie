package install

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/tuf"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"github.com/theupdateframework/go-tuf/v2/metadata/fetcher"
)

// GitHubActionsIssuer is the OIDC issuer of GitHub Actions workflows: the
// only issuer accepted for plugin signatures.
const GitHubActionsIssuer = "https://token.actions.githubusercontent.com"

// TrustedRootEnv names an environment variable pointing at a Sigstore
// trusted_root.json, used instead of the public-good TUF repository
// (air-gapped installations, private Sigstore deployments).
const TrustedRootEnv = "VIGIE_SIGSTORE_TRUSTED_ROOT"

// tufMirror overrides the TUF repository (tests).
var tufMirror string

// MaxBundleSize bounds a Sigstore bundle.
const MaxBundleSize = 1 << 20

// Verification is the outcome of signature verification.
type Verification struct {
	// Signed is true when a signature was found AND verified against the
	// expected identity.
	Signed bool
	// Identity and Issuer are those of the verified certificate.
	Identity string
	Issuer   string
	// Expected describes the identity that was required.
	Expected string
	// Err is set when a signature exists but does not verify (or could not
	// be verified): the package must be refused.
	Err error
}

// Identity is the certificate identity a signature must carry.
type Identity struct {
	// Issuer is the exact OIDC issuer.
	Issuer string
	// SANRegexp matches the certificate subject alternative name (the
	// workflow URI for GitHub Actions). It is anchored.
	SANRegexp string
	// Description is shown to the user.
	Description string
}

// GitHubIdentity is the identity of a GitHub Actions workflow of
// owner/repo (any workflow file of the repository) running for a tag
// matching tagRegexp ("" = any tag):
//
//	^https://github\.com/<owner>/<repo>/\.github/workflows/<file>.ya?ml@refs/tags/<tag>$
//
// owner and repo are matched case-insensitively (GitHub names are), the
// rest exactly. Only tag refs are accepted: a signature made from a branch
// or a pull request never verifies.
func GitHubIdentity(owner, repo, tagRegexp string) Identity {
	if tagRegexp == "" {
		tagRegexp = `[^\s/]+(/[^\s/]+)*`
	}
	san := `^https://github\.com/(?i:` + regexp.QuoteMeta(owner) + `/` + regexp.QuoteMeta(repo) + `)` +
		`/\.github/workflows/[A-Za-z0-9._/-]+\.ya?ml@refs/tags/(` + tagRegexp + `)$`
	return Identity{
		Issuer:      GitHubActionsIssuer,
		SANRegexp:   san,
		Description: fmt.Sprintf("a release workflow of github.com/%s/%s (issuer %s)", owner, repo, GitHubActionsIssuer),
	}
}

// TagRegexp matches a release tag with or without a leading "v".
func TagRegexp(tag string) string {
	return `v?` + regexp.QuoteMeta(strings.TrimPrefix(tag, "v"))
}

// tagRegexp is TagRegexp for a repository holding several plugins, whose
// tags are "<plugin>/<tag>".
func tagRegexp(plugin, tag string) string {
	if plugin == "" {
		return TagRegexp(tag)
	}
	return regexp.QuoteMeta(plugin) + `/` + TagRegexp(tag)
}

// TrustedMaterialFunc returns the Sigstore trusted material (Fulcio CAs,
// Rekor and CT log keys, TSAs).
type TrustedMaterialFunc func(ctx context.Context) (root.TrustedMaterial, error)

// ErrTrustedRoot wraps failures to obtain the Sigstore trusted root.
var ErrTrustedRoot = errors.New("cannot obtain the Sigstore trusted root")

// PublicGoodTrustedRoot returns the trusted root of the Sigstore public-good
// instance, fetched through TUF (cache in cacheDir) with the embedded TUF
// root as trust anchor, or read from $VIGIE_SIGSTORE_TRUSTED_ROOT. When the
// TUF repository is unreachable, a still-valid cache is used; otherwise the
// error explains how to verify offline. client is used for TUF downloads.
func PublicGoodTrustedRoot(cacheDir string, client *http.Client) TrustedMaterialFunc {
	return func(ctx context.Context) (root.TrustedMaterial, error) {
		if p := os.Getenv(TrustedRootEnv); p != "" {
			tr, err := root.NewTrustedRootFromPath(p)
			if err != nil {
				return nil, fmt.Errorf("%w from %s=%s: %w", ErrTrustedRoot, TrustedRootEnv, p, err)
			}
			return tr, nil
		}
		f := fetcher.NewDefaultFetcher()
		f.SetHTTPClient(&http.Client{Transport: client.Transport, CheckRedirect: client.CheckRedirect, Timeout: RequestTimeout})
		opts := tuf.DefaultOptions().WithCachePath(cacheDir).WithFetcher(f).WithContext(ctx)
		if tufMirror != "" {
			opts = opts.WithRepositoryBaseURL(tufMirror)
		}
		type result struct {
			tr  *root.TrustedRoot
			err error
		}
		fetch := func(o *tuf.Options) (*root.TrustedRoot, error) {
			ch := make(chan result, 1)
			go func() {
				tr, err := root.FetchTrustedRootWithOptions(o)
				ch <- result{tr, err}
			}()
			ctx, cancel := context.WithTimeout(ctx, 2*RequestTimeout)
			defer cancel()
			select {
			case r := <-ch:
				return r.tr, r.err
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		tr, err := fetch(opts)
		if err == nil {
			return tr, nil
		}
		cached := *opts
		if tr, cerr := fetch(cached.WithForceCache()); cerr == nil {
			return tr, nil
		}
		return nil, fmt.Errorf("%w (offline or air-gapped?): %w; to verify offline, set %s to a trusted_root.json "+
			"(for example from `cosign trusted-root create` or https://github.com/sigstore/root-signing)",
			ErrTrustedRoot, err, TrustedRootEnv)
	}
}

// SigVerifier verifies Sigstore bundles. The trusted material is fetched
// once, on the first signature to verify (unsigned packages never touch
// the network for it).
type SigVerifier struct {
	trusted TrustedMaterialFunc
	options []verify.VerifierOption

	mu sync.Mutex
	tm root.TrustedMaterial
}

// NewSigVerifier returns a verifier requiring what cosign requires for
// keyless signatures: an embedded SCT from a trusted CT log, an entry in a
// trusted Rekor log and at least one verified timestamp (the Rekor
// integrated time or an RFC 3161 timestamp). opts replace these options
// when given (tests).
func NewSigVerifier(trusted TrustedMaterialFunc, opts ...verify.VerifierOption) *SigVerifier {
	if len(opts) == 0 {
		opts = []verify.VerifierOption{
			verify.WithSignedCertificateTimestamps(1),
			verify.WithTransparencyLog(1),
			verify.WithObserverTimestamps(1),
		}
	}
	return &SigVerifier{trusted: trusted, options: opts}
}

func (v *SigVerifier) material(ctx context.Context) (root.TrustedMaterial, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.tm != nil {
		return v.tm, nil
	}
	tm, err := v.trusted(ctx)
	if err != nil {
		return nil, err
	}
	v.tm = tm
	return tm, nil
}

// VerifyBlob verifies a bundle over artifact (e.g. checksums.txt).
func (v *SigVerifier) VerifyBlob(ctx context.Context, bundleJSON, artifact []byte, id Identity) Verification {
	return v.verify(ctx, bundleJSON, verify.WithArtifact(bytes.NewReader(artifact)), id)
}

// VerifyDigest verifies a bundle over an artifact known by its SHA-256
// (an OCI manifest digest "sha256:<hex>" or a bare hex digest).
func (v *SigVerifier) VerifyDigest(ctx context.Context, bundleJSON []byte, digest string, id Identity) Verification {
	raw, err := hex.DecodeString(strings.TrimPrefix(digest, "sha256:"))
	if err != nil || len(raw) != 32 {
		return Verification{Expected: id.Description, Err: fmt.Errorf("invalid digest %q", digest)}
	}
	return v.verify(ctx, bundleJSON, verify.WithArtifactDigest("sha256", raw), id)
}

func (v *SigVerifier) verify(ctx context.Context, bundleJSON []byte, artifact verify.ArtifactPolicyOption, id Identity) Verification {
	out := Verification{Expected: id.Description}
	fail := func(format string, args ...any) Verification {
		out.Err = fmt.Errorf(format, args...)
		return out
	}
	if len(bundleJSON) > MaxBundleSize {
		return fail("signature bundle larger than %d bytes", MaxBundleSize)
	}
	var b bundle.Bundle
	if err := b.UnmarshalJSON(bundleJSON); err != nil {
		return fail("invalid signature bundle: %w", err)
	}
	certID, err := verify.NewShortCertificateIdentity(id.Issuer, "", "", id.SANRegexp)
	if err != nil {
		return fail("invalid expected identity: %w", err)
	}
	tm, err := v.material(ctx)
	if err != nil {
		return fail("%w", err)
	}
	verifier, err := verify.NewVerifier(tm, v.options...)
	if err != nil {
		return fail("sigstore verifier: %w", err)
	}
	res, err := verifier.Verify(&b, verify.NewPolicy(artifact, verify.WithCertificateIdentity(certID)))
	if err != nil {
		return fail("signature verification failed (expected %s): %w", id.Description, err)
	}
	out.Signed = true
	if res.Signature != nil && res.Signature.Certificate != nil {
		out.Identity = res.Signature.Certificate.SubjectAlternativeName
		out.Issuer = res.Signature.Certificate.Issuer
	}
	if out.Issuer == "" {
		out.Issuer = id.Issuer
	}
	return out
}
