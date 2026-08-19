package install

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeRegistry is an OCI distribution registry requiring the anonymous
// bearer token flow.
type fakeRegistry struct {
	t              *testing.T
	srv            *httptest.Server
	repo           string
	manifests      map[string][]byte // tag or digest → manifest
	blobs          map[string][]byte
	referrers      map[string][]byte // subject digest → index
	noReferrersAPI bool
}

func newFakeRegistry(t *testing.T) *fakeRegistry {
	r := &fakeRegistry{t: t, repo: "acme/vigie-argo", manifests: map[string][]byte{}, blobs: map[string][]byte{}, referrers: map[string][]byte{}}
	r.srv = httptest.NewTLSServer(http.HandlerFunc(r.serve))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *fakeRegistry) host() string { return strings.TrimPrefix(r.srv.URL, "https://") }

func (r *fakeRegistry) serve(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path == "/token" {
		if req.URL.Query().Get("scope") != "repository:"+r.repo+":pull" {
			http.Error(w, "bad scope", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"token":"t0k"}`))
		return
	}
	if req.Header.Get("Authorization") != "Bearer t0k" {
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+r.srv.URL+`/token",service="test",scope="repository:`+r.repo+`:pull"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	prefix := "/v2/" + r.repo + "/"
	rest, ok := strings.CutPrefix(req.URL.Path, prefix)
	if !ok {
		http.NotFound(w, req)
		return
	}
	kind, ref, _ := strings.Cut(rest, "/")
	var data []byte
	switch kind {
	case "manifests":
		data, ok = r.manifests[ref]
		w.Header().Set("Content-Type", mediaManifest)
	case "blobs":
		data, ok = r.blobs[ref]
	case "referrers":
		if r.noReferrersAPI {
			ok = false
			break
		}
		data, ok = r.referrers[ref]
		if !ok {
			data, ok = []byte(`{"schemaVersion":2,"mediaType":"`+mediaIndex+`","manifests":[]}`), true
		}
	}
	if !ok {
		http.NotFound(w, req)
		return
	}
	_, _ = w.Write(data)
}

func (r *fakeRegistry) blob(data []byte) ociDescriptor {
	d := "sha256:" + sum(data)
	r.blobs[d] = data
	return ociDescriptor{Digest: d, Size: int64(len(data))}
}

func (r *fakeRegistry) putManifest(ref string, m ociManifest) string {
	data, err := json.Marshal(m)
	if err != nil {
		r.t.Fatal(err)
	}
	d := "sha256:" + sum(data)
	r.manifests[d] = data
	if ref != "" {
		r.manifests[ref] = data
	}
	return d
}

// pushPlugin pushes a plugin artifact tagged tag and returns its digest
// and raw manifest.
func (r *fakeRegistry) pushPlugin(tag string, layers map[string][]byte) string {
	cfg := r.blob([]byte("{}"))
	cfg.MediaType = "application/vnd.oci.empty.v1+json"
	m := ociManifest{SchemaVersion: 2, MediaType: mediaManifest, ArtifactType: ArtifactType, Config: cfg}
	for title, data := range layers {
		l := r.blob(data)
		l.MediaType = LayerMediaType
		l.Annotations = map[string]string{TitleAnnotation: title}
		m.Layers = append(m.Layers, l)
	}
	return r.putManifest(tag, m)
}

// attach attaches a Sigstore bundle to subject as a referrer.
func (r *fakeRegistry) attach(subject string, bundle []byte) {
	l := r.blob(bundle)
	l.MediaType = SigstoreBundleType
	cfg := r.blob([]byte("{}"))
	cfg.MediaType = "application/vnd.oci.empty.v1+json"
	sd := r.putManifest("", ociManifest{SchemaVersion: 2, MediaType: mediaManifest, ArtifactType: SigstoreBundleType, Config: cfg, Layers: []ociDescriptor{l}})
	idx := ociManifest{SchemaVersion: 2, MediaType: mediaIndex, Manifests: []ociDescriptor{{MediaType: mediaManifest, ArtifactType: SigstoreBundleType, Digest: sd, Size: int64(len(r.manifests[sd]))}}}
	data, _ := json.Marshal(idx)
	r.referrers[subject] = data
	r.manifests[strings.Replace(subject, ":", "-", 1)] = data // referrers tag schema
}

func (r *fakeRegistry) fetch(t *testing.T, v *SigVerifier, ref, signer string) (*Package, error) {
	t.Helper()
	f := NewFetcher(Options{HTTPClient: r.srv.Client(), Verifier: v, GOOS: "linux", GOARCH: "amd64"})
	src, err := ParseSource("oci://" + r.host() + "/" + r.repo + ref)
	if err != nil {
		t.Fatal(err)
	}
	return f.Fetch(context.Background(), Request{Source: src, StagingDir: t.TempDir(), Signer: signer})
}

func TestOCISignedArtifact(t *testing.T) {
	r, s := newFakeRegistry(t), newTestSigstore(t)
	digest := r.pushPlugin("1.2.0", map[string][]byte{"demo_1.2.0_linux_amd64.tar.gz": demoArchive(t, "1.2.0")})
	r.attach(digest, s.sign(testWorkflow, GitHubActionsIssuer, r.manifests[digest]))
	pkg, err := r.fetch(t, s.verifier(), ":1.2.0", "github.com/acme/vigie-argo")
	if err != nil {
		t.Fatal(err)
	}
	if !pkg.Verification.Signed || pkg.Digest != digest || pkg.Manifest.Name != "demo" {
		t.Fatalf("pkg = %+v", pkg)
	}
	// By digest too.
	if pkg, err = r.fetch(t, s.verifier(), "@"+digest, "github.com/acme/vigie-argo"); err != nil || !pkg.Verification.Signed {
		t.Fatalf("by digest: %+v %v", pkg, err)
	}
}

func TestOCIReferrersTagFallback(t *testing.T) {
	r, s := newFakeRegistry(t), newTestSigstore(t)
	r.noReferrersAPI = true
	digest := r.pushPlugin("1.2.0", map[string][]byte{"demo_1.2.0_linux_amd64.tar.gz": demoArchive(t, "1.2.0")})
	r.attach(digest, s.sign(testWorkflow, GitHubActionsIssuer, r.manifests[digest]))
	pkg, err := r.fetch(t, s.verifier(), ":1.2.0", "github.com/acme/vigie-argo")
	if err != nil || !pkg.Verification.Signed {
		t.Fatalf("pkg %+v err %v", pkg, err)
	}
}

func TestOCIUnsigned(t *testing.T) {
	r := newFakeRegistry(t)
	r.pushPlugin("1.2.0", map[string][]byte{"demo_1.2.0_linux_amd64.tar.gz": demoArchive(t, "1.2.0")})
	pkg, err := r.fetch(t, nil, ":1.2.0", "")
	if err != nil {
		t.Fatal(err)
	}
	if pkg.Verification.Signed || pkg.Verification.Err != nil {
		t.Fatalf("verification = %+v", pkg.Verification)
	}
}

func TestOCISignatureFromAnotherRepoIsRefused(t *testing.T) {
	r, s := newFakeRegistry(t), newTestSigstore(t)
	digest := r.pushPlugin("1.2.0", map[string][]byte{"demo_1.2.0_linux_amd64.tar.gz": demoArchive(t, "1.2.0")})
	r.attach(digest, s.sign("https://github.com/evil/x/.github/workflows/release.yml@refs/tags/v1.2.0", GitHubActionsIssuer, r.manifests[digest]))
	pkg, err := r.fetch(t, s.verifier(), ":1.2.0", "github.com/acme/vigie-argo")
	if err != nil {
		t.Fatal(err)
	}
	if pkg.Verification.Err == nil {
		t.Fatal("signature from another repository accepted")
	}
}

func TestOCISignatureOverAnotherDigestIsRefused(t *testing.T) {
	r, s := newFakeRegistry(t), newTestSigstore(t)
	digest := r.pushPlugin("1.2.0", map[string][]byte{"demo_1.2.0_linux_amd64.tar.gz": demoArchive(t, "1.2.0")})
	r.attach(digest, s.sign(testWorkflow, GitHubActionsIssuer, []byte("another manifest")))
	pkg, err := r.fetch(t, s.verifier(), ":1.2.0", "github.com/acme/vigie-argo")
	if err != nil {
		t.Fatal(err)
	}
	if pkg.Verification.Err == nil {
		t.Fatal("signature over another digest accepted")
	}
}

func TestOCISignedWithoutDerivableSigner(t *testing.T) {
	r, s := newFakeRegistry(t), newTestSigstore(t)
	digest := r.pushPlugin("1.2.0", map[string][]byte{"demo_1.2.0_linux_amd64.tar.gz": demoArchive(t, "1.2.0")})
	r.attach(digest, s.sign(testWorkflow, GitHubActionsIssuer, r.manifests[digest]))
	_, err := r.fetch(t, s.verifier(), ":1.2.0", "")
	if err == nil || !strings.Contains(err.Error(), "--signer") {
		t.Fatalf("err = %v", err)
	}
}

func TestOCIRejectsCorruptOrForeignArtifacts(t *testing.T) {
	t.Run("layer digest mismatch", func(t *testing.T) {
		r := newFakeRegistry(t)
		digest := r.pushPlugin("1.2.0", map[string][]byte{"demo_1.2.0_linux_amd64.tar.gz": demoArchive(t, "1.2.0")})
		var m ociManifest
		_ = json.Unmarshal(r.manifests[digest], &m)
		r.blobs[m.Layers[0].Digest] = demoArchive(t, "6.6.6")
		_, err := r.fetch(t, nil, ":1.2.0", "")
		if err == nil || !strings.Contains(err.Error(), "mismatch") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("not a plugin", func(t *testing.T) {
		r := newFakeRegistry(t)
		cfg := r.blob([]byte("{}"))
		cfg.MediaType = "application/vnd.oci.image.config.v1+json"
		r.putManifest("1.2.0", ociManifest{SchemaVersion: 2, MediaType: mediaManifest, Config: cfg})
		_, err := r.fetch(t, nil, ":1.2.0", "")
		if err == nil || !strings.Contains(err.Error(), "not a Vigie plugin") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("no layer for platform", func(t *testing.T) {
		r := newFakeRegistry(t)
		r.pushPlugin("1.2.0", map[string][]byte{"demo_1.2.0_darwin_arm64.tar.gz": demoArchive(t, "1.2.0")})
		_, err := r.fetch(t, nil, ":1.2.0", "")
		if err == nil || !strings.Contains(err.Error(), "linux/amd64") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("unknown tag", func(t *testing.T) {
		r := newFakeRegistry(t)
		_, err := r.fetch(t, nil, ":9.9.9", "")
		if err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestParseChallenge(t *testing.T) {
	got := parseChallenge(`realm="https://ghcr.io/token",service="ghcr.io",scope="repository:a/b:pull"`)
	if got["realm"] != "https://ghcr.io/token" || got["service"] != "ghcr.io" || got["scope"] != "repository:a/b:pull" {
		t.Fatalf("got %v", got)
	}
}
