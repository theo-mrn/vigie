package install

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// OCI media types of a plugin artifact (docs/plugins.md, "Publier sur un
// registre OCI"). A plugin is a single OCI image manifest whose
// artifactType (or config media type) is ArtifactType and which carries
// one layer per platform, each a .tar.gz with the same layout as a GitHub
// release archive. The layer of a platform is the one annotated
// "vigie.dev/platform: <os>/<arch>", or else the one whose
// org.opencontainers.image.title ends with _<os>_<arch>.tar.gz (what
// `oras push` writes for file names). A WebAssembly plugin has one layer for
// every platform, annotated "vigie.dev/platform: wasm" or whose title ends
// with _wasm.tar.gz.
const (
	ArtifactType       = "application/vnd.vigie.plugin.v1+json"
	ConfigMediaType    = "application/vnd.vigie.plugin.config.v1+json"
	LayerMediaType     = "application/vnd.vigie.plugin.layer.v1.tar+gzip"
	PlatformAnnotation = "vigie.dev/platform"
	TitleAnnotation    = "org.opencontainers.image.title"

	// PlatformWASM is the PlatformAnnotation of a WebAssembly plugin.
	PlatformWASM = "wasm"

	// SigstoreBundleType is the artifact type of cosign signatures
	// stored as OCI referrers (cosign v3, or v2 with --new-bundle-format).
	SigstoreBundleType = "application/vnd.dev.sigstore.bundle.v0.3+json"

	mediaManifest = "application/vnd.oci.image.manifest.v1+json"
	mediaIndex    = "application/vnd.oci.image.index.v1+json"
	maxManifest   = 4 << 20
)

type ociDescriptor struct {
	MediaType    string            `json:"mediaType"`
	ArtifactType string            `json:"artifactType,omitempty"`
	Digest       string            `json:"digest"`
	Size         int64             `json:"size"`
	Annotations  map[string]string `json:"annotations,omitempty"`
}

type ociManifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType"`
	ArtifactType  string            `json:"artifactType,omitempty"`
	Config        ociDescriptor     `json:"config"`
	Layers        []ociDescriptor   `json:"layers"`
	Manifests     []ociDescriptor   `json:"manifests,omitempty"` // index
	Annotations   map[string]string `json:"annotations,omitempty"`
}

// registry is a minimal OCI distribution client: anonymous pulls with the
// bearer token flow, HTTPS only, every blob checked against its digest.
type registry struct {
	f    *Fetcher
	host string
	repo string

	mu    sync.Mutex
	token string
}

func (r *registry) url(path string) string {
	return "https://" + r.host + "/v2/" + r.repo + "/" + path
}

// get performs a GET, answering one bearer challenge.
func (r *registry) get(ctx context.Context, u string, accept string, limit int64) ([]byte, http.Header, error) {
	header := http.Header{}
	if accept != "" {
		header.Set("Accept", accept)
	}
	do := func() ([]byte, http.Header, error) {
		h := header.Clone()
		r.mu.Lock()
		if r.token != "" {
			h.Set("Authorization", "Bearer "+r.token)
		}
		r.mu.Unlock()
		ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
		defer cancel()
		resp, err := request(ctx, r.f.client, u, h)
		if err != nil {
			return nil, nil, err
		}
		defer resp.Body.Close()
		data, err := readLimited(resp.Body, limit)
		return data, resp.Header, err
	}
	data, h, err := do()
	var he *HTTPError
	if errors.As(err, &he) && he.Status == http.StatusUnauthorized {
		if terr := r.authenticate(ctx, he.Header.Get("WWW-Authenticate")); terr != nil {
			return nil, nil, terr
		}
		return do()
	}
	return data, h, err
}

// authenticate implements the anonymous bearer token flow of the
// distribution spec (realm must be HTTPS).
func (r *registry) authenticate(ctx context.Context, challenge string) error {
	scheme, params, _ := strings.Cut(challenge, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return fmt.Errorf("registry %s requires authentication (%s); only public artifacts are supported", r.host, scheme)
	}
	p := parseChallenge(params)
	realm, err := url.Parse(p["realm"])
	if err != nil || realm.Scheme != "https" {
		return fmt.Errorf("registry %s: invalid token realm %q", r.host, p["realm"])
	}
	q := realm.Query()
	if s := p["service"]; s != "" {
		q.Set("service", s)
	}
	scope := p["scope"]
	if scope == "" {
		scope = "repository:" + r.repo + ":pull"
	}
	q.Set("scope", scope)
	realm.RawQuery = q.Encode()
	data, err := getBytes(ctx, r.f.client, realm.String(), nil, 64<<10)
	if err != nil {
		return fmt.Errorf("registry %s: token: %w", r.host, err)
	}
	var tok struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(data, &tok); err != nil {
		return fmt.Errorf("registry %s: token: %w", r.host, err)
	}
	r.mu.Lock()
	r.token = tok.Token
	if r.token == "" {
		r.token = tok.AccessToken
	}
	r.mu.Unlock()
	return nil
}

func parseChallenge(s string) map[string]string {
	out := map[string]string{}
	for s != "" {
		s = strings.TrimLeft(s, " ,")
		k, rest, ok := strings.Cut(s, "=")
		if !ok {
			break
		}
		var v string
		if strings.HasPrefix(rest, `"`) {
			end := strings.Index(rest[1:], `"`)
			if end < 0 {
				break
			}
			v, s = rest[1:end+1], rest[end+2:]
		} else {
			v, s, _ = strings.Cut(rest, ",")
		}
		out[strings.ToLower(strings.TrimSpace(k))] = v
	}
	return out
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// manifest fetches a manifest by tag or digest and returns it with its
// digest, computed locally (the Docker-Content-Digest header is not
// trusted).
func (r *registry) manifest(ctx context.Context, ref string) (*ociManifest, string, error) {
	data, _, err := r.get(ctx, r.url("manifests/"+ref), mediaManifest+", "+mediaIndex, maxManifest)
	if err != nil {
		var he *HTTPError
		if errors.As(err, &he) && he.Status == http.StatusNotFound {
			return nil, "", fmt.Errorf("oci://%s/%s: %s not found", r.host, r.repo, ref)
		}
		return nil, "", err
	}
	digest := "sha256:" + sha256Hex(data)
	if strings.HasPrefix(ref, "sha256:") && ref != digest {
		return nil, "", fmt.Errorf("manifest digest mismatch: asked %s, got %s", ref, digest)
	}
	var m ociManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, "", fmt.Errorf("invalid OCI manifest: %w", err)
	}
	return &m, digest, nil
}

// blob downloads a blob into w (or memory), checking size and digest.
func (r *registry) blobBytes(ctx context.Context, d ociDescriptor, limit int64) ([]byte, error) {
	if d.Size > limit {
		return nil, fmt.Errorf("blob %s of %d bytes exceeds %d", d.Digest, d.Size, limit)
	}
	data, _, err := r.get(ctx, r.url("blobs/"+d.Digest), "", limit)
	if err != nil {
		return nil, err
	}
	if "sha256:"+sha256Hex(data) != d.Digest || int64(len(data)) != d.Size {
		return nil, fmt.Errorf("blob %s: digest or size mismatch", d.Digest)
	}
	return data, nil
}

func (r *registry) blobToFile(ctx context.Context, d ociDescriptor, path string) error {
	if d.Size > r.f.limits.MaxDownload {
		return fmt.Errorf("layer of %d bytes exceeds the %d bytes limit", d.Size, r.f.limits.MaxDownload)
	}
	if !strings.HasPrefix(d.Digest, "sha256:") {
		return fmt.Errorf("unsupported digest %q", d.Digest)
	}
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	header := http.Header{}
	r.mu.Lock()
	if r.token != "" {
		header.Set("Authorization", "Bearer "+r.token)
	}
	r.mu.Unlock()
	sum, n, err := download(ctx, r.f.client, r.url("blobs/"+d.Digest), header, r.f.limits.MaxDownload, out)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if "sha256:"+sum != d.Digest || n != d.Size {
		return fmt.Errorf("layer %s: digest or size mismatch", d.Digest)
	}
	return nil
}

// signatures returns the Sigstore bundles attached to digest as referrers
// (referrers API, falling back to the "sha256-<hex>" referrers tag).
func (r *registry) signatures(ctx context.Context, digest string) ([][]byte, error) {
	var index ociManifest
	data, _, err := r.get(ctx, r.url("referrers/"+digest+"?artifactType="+url.QueryEscape(SigstoreBundleType)), mediaIndex, maxManifest)
	if err == nil {
		err = json.Unmarshal(data, &index)
	}
	if err != nil {
		var he *HTTPError
		if !errors.As(err, &he) || he.Status != http.StatusNotFound {
			return nil, fmt.Errorf("referrers of %s: %w", digest, err)
		}
		m, _, terr := r.manifest(ctx, strings.Replace(digest, ":", "-", 1))
		if terr != nil {
			return nil, nil //nolint:nilerr // no referrers tag: not signed
		}
		index = *m
	}
	var bundles [][]byte
	for _, d := range index.Manifests {
		if d.ArtifactType != SigstoreBundleType {
			continue
		}
		m, _, err := r.manifest(ctx, d.Digest)
		if err != nil {
			return nil, err
		}
		for _, l := range m.Layers {
			if l.MediaType != SigstoreBundleType {
				continue
			}
			b, err := r.blobBytes(ctx, l, MaxBundleSize)
			if err != nil {
				return nil, err
			}
			bundles = append(bundles, b)
		}
		if len(bundles) >= 16 {
			break
		}
	}
	return bundles, nil
}

// platformLayer picks the layer of a WebAssembly plugin, or else the one
// for goos/goarch.
func platformLayer(m *ociManifest, goos, goarch string) (ociDescriptor, error) {
	want := goos + "/" + goarch
	pick := func(platform, suffix string) []ociDescriptor {
		var byTitle []ociDescriptor
		for _, l := range m.Layers {
			switch {
			case l.MediaType != LayerMediaType:
			case l.Annotations[PlatformAnnotation] == platform:
				return []ociDescriptor{l}
			case strings.HasSuffix(l.Annotations[TitleAnnotation], suffix+".tar.gz"):
				byTitle = append(byTitle, l)
			}
		}
		return byTitle
	}
	found := pick(PlatformWASM, wasmSuffix)
	if len(found) == 0 {
		found = pick(want, "_"+goos+"_"+goarch)
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return ociDescriptor{}, fmt.Errorf("no %s layer for %s", LayerMediaType, want)
	default:
		return ociDescriptor{}, fmt.Errorf("several layers for %s", want)
	}
}

// ociPlugin is the manifest of a plugin artifact, its layer for this
// platform and its verified signature.
type ociPlugin struct {
	manifest     *ociManifest
	layer        ociDescriptor
	digest       string
	verification Verification
}

func (f *Fetcher) ociPlugin(ctx context.Context, r *registry, src Source, signer string) (ociPlugin, error) {
	m, digest, err := r.manifest(ctx, src.Reference)
	if err != nil {
		return ociPlugin{}, err
	}
	if m.MediaType == mediaIndex || len(m.Manifests) > 0 {
		return ociPlugin{}, fmt.Errorf("%s is an image index; a Vigie plugin is a single manifest with one layer per platform", src)
	}
	if m.ArtifactType != ArtifactType && m.Config.MediaType != ConfigMediaType {
		return ociPlugin{}, fmt.Errorf("%s is not a Vigie plugin (artifactType %q, want %s)", src, m.ArtifactType, ArtifactType)
	}
	layer, err := platformLayer(m, f.goos, f.goarch)
	if err != nil {
		return ociPlugin{}, fmt.Errorf("%s: %w", src, err)
	}
	out := ociPlugin{manifest: m, layer: layer, digest: digest}
	bundles, err := r.signatures(ctx, digest)
	if err != nil || len(bundles) == 0 {
		return out, err
	}
	tagRE := ""
	if !strings.HasPrefix(src.Reference, "sha256:") && src.Reference != "latest" {
		tagRE = TagRegexp(src.Reference)
		// ghcr.io/<owner>/<repo>/<plugin>: a repository holding several
		// plugins tags its releases <plugin>/vX.Y.Z.
		if parts := strings.Split(src.Repository, "/"); len(parts) == 3 {
			tagRE = `(` + regexp.QuoteMeta(parts[2]) + `/)?` + tagRE
		}
	}
	id, err := f.identity(src, signer, tagRE)
	if err != nil {
		return out, err
	}
	for _, b := range bundles {
		v := f.verifier.VerifyDigest(ctx, b, digest, id)
		if v.Err == nil || out.verification.Err == nil {
			out.verification = v
		}
		if v.Signed {
			break
		}
	}
	return out, nil
}

func (f *Fetcher) fetchOCI(ctx context.Context, src Source, req Request) (*Package, error) {
	r := &registry{f: f, host: src.Registry, repo: src.Repository}
	p, err := f.ociPlugin(ctx, r, src, req.Signer)
	if err != nil {
		return nil, err
	}
	pkg := &Package{Source: src, Digest: p.digest, Verification: p.verification}
	if pkg.Verification.Err != nil {
		return pkg, nil
	}

	archive := filepath.Join(req.StagingDir, "layer.tar.gz")
	if err := r.blobToFile(ctx, p.layer, archive); err != nil {
		return nil, fmt.Errorf("%s: %w", src, err)
	}
	dir := filepath.Join(req.StagingDir, "pkg")
	if err := Extract(archive, dir, FormatTarGz, f.limits); err != nil {
		return nil, fmt.Errorf("%s: %w", src, err)
	}
	_ = os.Remove(archive)
	pkg.Dir = dir
	return pkg, nil
}
