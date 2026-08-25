package install

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const demoManifest = `apiVersion: vigie.dev/v1
name: demo
version: %s
protocol: 1
runtime:
  type: rpc
  entrypoint: ./bin/demo
permissions: [k8s:read:pods, ui:notify]
contributes:
  commands:
    - id: demo.hello
      title: Hello
`

func demoArchive(t *testing.T, version string) []byte {
	t.Helper()
	return makeTarGz(t,
		file("vigie-plugin.yaml", fmt.Sprintf(demoManifest, version), 0o644),
		file("bin/demo", "#!/bin/sh\nexit 0\n", 0o755),
	)
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// fakeGitHub serves the GitHub releases API and assets over TLS.
type fakeGitHub struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	releases map[string]map[string][]byte // tag → asset → content
	latest   string
	requests []string
	auth     []string
	// assetHook can replace an asset response.
	assetHook func(w http.ResponseWriter, r *http.Request, name string) bool
	rateLimit bool
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	g := &fakeGitHub{t: t, releases: map[string]map[string][]byte{}}
	g.srv = httptest.NewTLSServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	g.requests = append(g.requests, r.URL.Path)
	g.auth = append(g.auth, r.Header.Get("Authorization"))
	g.mu.Unlock()
	const prefix = "/repos/acme/vigie-argo/releases/"
	switch {
	case g.rateLimit:
		w.Header().Set("X-RateLimit-Remaining", "0")
		http.Error(w, "rate limited", http.StatusForbidden)
	case strings.HasPrefix(r.URL.Path, prefix):
		tag := strings.TrimPrefix(r.URL.Path, prefix+"tags/")
		if r.URL.Path == prefix+"latest" {
			tag = g.latest
		}
		assets, ok := g.releases[tag]
		if !ok {
			http.NotFound(w, r)
			return
		}
		rel := ghRelease{TagName: tag}
		for name, data := range assets {
			rel.Assets = append(rel.Assets, ghAsset{Name: name, URL: g.srv.URL + "/assets/" + tag + "/" + name, Size: int64(len(data))})
		}
		_ = json.NewEncoder(w).Encode(rel)
	case strings.HasPrefix(r.URL.Path, "/assets/"):
		tag, name, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/assets/"), "/")
		if r.Header.Get("Accept") != "application/octet-stream" {
			http.Error(w, "want octet-stream", http.StatusBadRequest)
			return
		}
		if g.assetHook != nil && g.assetHook(w, r, name) {
			return
		}
		// GitHub redirects asset downloads to another host.
		http.Redirect(w, r, g.srv.URL+"/cdn/"+tag+"/"+name, http.StatusFound)
	case strings.HasPrefix(r.URL.Path, "/cdn/"):
		tag, name, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/cdn/"), "/")
		data, ok := g.releases[tag][name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	default:
		http.NotFound(w, r)
	}
}

// publish adds a release; sign signs checksums.txt as identity (none when "").
func (g *fakeGitHub) publish(tag string, assets map[string][]byte, checksums bool, sig []byte) {
	if checksums {
		var b strings.Builder
		for name, data := range assets {
			fmt.Fprintf(&b, "%s  %s\n", sum(data), name)
		}
		assets[ChecksumsAsset] = []byte(b.String())
	}
	if sig != nil {
		assets[BundleAsset] = sig
	}
	g.releases[tag] = assets
	g.latest = tag
}

func (g *fakeGitHub) fetcher(v *SigVerifier, goos, goarch string) *Fetcher {
	return NewFetcher(Options{HTTPClient: g.srv.Client(), GitHubAPI: g.srv.URL, GitHubToken: "s3cr3t", Verifier: v, GOOS: goos, GOARCH: goarch})
}

func (g *fakeGitHub) requested(sub string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, p := range g.requests {
		if strings.Contains(p, sub) {
			return true
		}
	}
	return false
}

// signedRelease publishes v<version> with a valid signature from identity.
func signedRelease(t *testing.T, g *fakeGitHub, s *testSigstore, tag, identity string) {
	t.Helper()
	ver := strings.TrimPrefix(tag, "v")
	assets := map[string][]byte{
		"demo_" + ver + "_linux_amd64.tar.gz":  demoArchive(t, ver),
		"demo_" + ver + "_darwin_arm64.tar.gz": demoArchive(t, ver),
	}
	g.publish(tag, assets, true, nil)
	g.releases[tag][BundleAsset] = s.sign(identity, GitHubActionsIssuer, g.releases[tag][ChecksumsAsset])
}

func fetchGH(t *testing.T, f *Fetcher, source string) (*Package, error) {
	t.Helper()
	src, err := ParseSource(source)
	if err != nil {
		t.Fatal(err)
	}
	return f.Fetch(context.Background(), Request{Source: src, StagingDir: t.TempDir()})
}

func TestGitHubSignedRelease(t *testing.T) {
	g, s := newFakeGitHub(t), newTestSigstore(t)
	signedRelease(t, g, s, "v1.2.0", testWorkflow)
	pkg, err := fetchGH(t, g.fetcher(s.verifier(), "linux", "amd64"), "github.com/acme/vigie-argo@v1.2.0")
	if err != nil {
		t.Fatal(err)
	}
	if !pkg.Verification.Signed || pkg.Verification.Err != nil || pkg.Verification.Identity != testWorkflow {
		t.Fatalf("verification = %+v", pkg.Verification)
	}
	if pkg.Manifest.Name != "demo" || pkg.Manifest.Version != "1.2.0" {
		t.Fatalf("manifest = %+v", pkg.Manifest)
	}
	assertPerm(t, filepath.Join(pkg.Dir, "bin", "demo"), 0o700)
	if pkg.Source.String() != "github.com/acme/vigie-argo@v1.2.0" {
		t.Errorf("source = %s", pkg.Source)
	}
	// The token goes to the API, never in clear anywhere else we control.
	g.mu.Lock()
	defer g.mu.Unlock()
	for i, p := range g.requests {
		if strings.HasPrefix(p, "/repos/") && g.auth[i] != "Bearer s3cr3t" {
			t.Errorf("API request %s without token", p)
		}
	}
}

func TestGitHubLatestRelease(t *testing.T) {
	g, s := newFakeGitHub(t), newTestSigstore(t)
	signedRelease(t, g, s, "v1.2.0", testWorkflow)
	pkg, err := fetchGH(t, g.fetcher(s.verifier(), "darwin", "arm64"), "github.com/acme/vigie-argo")
	if err != nil {
		t.Fatal(err)
	}
	if pkg.Source.Tag != "v1.2.0" || !pkg.Verification.Signed {
		t.Fatalf("source %s verification %+v", pkg.Source, pkg.Verification)
	}
}

func TestGitHubSignatureFromAnotherIdentityIsRefused(t *testing.T) {
	cases := map[string]string{
		"other repo":       "https://github.com/evil/vigie-argo/.github/workflows/release.yml@refs/tags/v1.2.0",
		"repo prefix":      "https://github.com/acme/vigie-argo-fork/.github/workflows/release.yml@refs/tags/v1.2.0",
		"other tag":        "https://github.com/acme/vigie-argo/.github/workflows/release.yml@refs/tags/v1.1.0",
		"branch":           "https://github.com/acme/vigie-argo/.github/workflows/release.yml@refs/heads/main",
		"pull request ref": "https://github.com/acme/vigie-argo/.github/workflows/release.yml@refs/pull/1/merge",
	}
	for name, id := range cases {
		t.Run(name, func(t *testing.T) {
			g, s := newFakeGitHub(t), newTestSigstore(t)
			signedRelease(t, g, s, "v1.2.0", id)
			pkg, err := fetchGH(t, g.fetcher(s.verifier(), "linux", "amd64"), "github.com/acme/vigie-argo@v1.2.0")
			if err != nil {
				t.Fatal(err)
			}
			if pkg.Verification.Signed || pkg.Verification.Err == nil {
				t.Fatalf("verification = %+v", pkg.Verification)
			}
			if g.requested("_linux_amd64.tar.gz") {
				t.Error("archive downloaded despite an invalid signature")
			}
		})
	}
}

func TestGitHubWrongIssuerIsRefused(t *testing.T) {
	g, s := newFakeGitHub(t), newTestSigstore(t)
	ver := "1.2.0"
	g.publish("v1.2.0", map[string][]byte{"demo_1.2.0_linux_amd64.tar.gz": demoArchive(t, ver)}, true, nil)
	g.releases["v1.2.0"][BundleAsset] = s.sign(testWorkflow, "https://accounts.google.com", g.releases["v1.2.0"][ChecksumsAsset])
	pkg, err := fetchGH(t, g.fetcher(s.verifier(), "linux", "amd64"), "github.com/acme/vigie-argo@v1.2.0")
	if err != nil {
		t.Fatal(err)
	}
	if pkg.Verification.Err == nil {
		t.Fatal("signature from another issuer accepted")
	}
}

func TestGitHubTamperedChecksumsAreRefused(t *testing.T) {
	g, s := newFakeGitHub(t), newTestSigstore(t)
	signedRelease(t, g, s, "v1.2.0", testWorkflow)
	// Replace the archive and its checksum line: the signature no longer matches.
	evil := makeTarGz(t, file("vigie-plugin.yaml", fmt.Sprintf(demoManifest, "1.2.0"), 0o644), file("bin/demo", "evil", 0o755))
	g.releases["v1.2.0"]["demo_1.2.0_linux_amd64.tar.gz"] = evil
	g.releases["v1.2.0"][ChecksumsAsset] = []byte(sum(evil) + "  demo_1.2.0_linux_amd64.tar.gz\n")
	pkg, err := fetchGH(t, g.fetcher(s.verifier(), "linux", "amd64"), "github.com/acme/vigie-argo@v1.2.0")
	if err != nil {
		t.Fatal(err)
	}
	if pkg.Verification.Err == nil {
		t.Fatal("tampered checksums accepted")
	}
}

func TestGitHubChecksumMismatch(t *testing.T) {
	g, s := newFakeGitHub(t), newTestSigstore(t)
	signedRelease(t, g, s, "v1.2.0", testWorkflow)
	// The archive changes after signing; checksums.txt (signed) is intact.
	g.releases["v1.2.0"]["demo_1.2.0_linux_amd64.tar.gz"] = demoArchive(t, "1.2.0")[:20]
	_, err := fetchGH(t, g.fetcher(s.verifier(), "linux", "amd64"), "github.com/acme/vigie-argo@v1.2.0")
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("err = %v", err)
	}
}

func TestGitHubAssetMissingFromChecksums(t *testing.T) {
	g := newFakeGitHub(t)
	g.publish("v1.2.0", map[string][]byte{}, false, nil)
	g.releases["v1.2.0"][ChecksumsAsset] = []byte(strings.Repeat("a", 64) + "  other.tar.gz\n")
	g.releases["v1.2.0"]["demo_1.2.0_linux_amd64.tar.gz"] = demoArchive(t, "1.2.0")
	_, err := fetchGH(t, g.fetcher(nil, "linux", "amd64"), "github.com/acme/vigie-argo@v1.2.0")
	if err == nil || !strings.Contains(err.Error(), "not listed") {
		t.Fatalf("err = %v", err)
	}
}

func TestGitHubUnsignedRelease(t *testing.T) {
	g := newFakeGitHub(t)
	g.publish("v1.2.0", map[string][]byte{"demo_1.2.0_linux_amd64.tar.gz": demoArchive(t, "1.2.0")}, true, nil)
	// No verifier needed: nothing to verify, no trusted root fetched.
	f := g.fetcher(NewSigVerifier(func(context.Context) (rootMaterial, error) {
		t.Fatal("trusted root fetched for an unsigned release")
		return nil, nil
	}), "linux", "amd64")
	pkg, err := fetchGH(t, f, "github.com/acme/vigie-argo@v1.2.0")
	if err != nil {
		t.Fatal(err)
	}
	if pkg.Verification.Signed || pkg.Verification.Err != nil {
		t.Fatalf("verification = %+v", pkg.Verification)
	}
}

func TestGitHubBundleWithoutChecksums(t *testing.T) {
	g := newFakeGitHub(t)
	g.publish("v1.2.0", map[string][]byte{"demo_1.2.0_linux_amd64.tar.gz": demoArchive(t, "1.2.0")}, false, []byte("{}"))
	_, err := fetchGH(t, g.fetcher(nil, "linux", "amd64"), "github.com/acme/vigie-argo@v1.2.0")
	if err == nil || !strings.Contains(err.Error(), "without checksums.txt") {
		t.Fatalf("err = %v", err)
	}
}

func TestGitHubNoAssetForPlatform(t *testing.T) {
	g := newFakeGitHub(t)
	g.publish("v1.2.0", map[string][]byte{"demo_1.2.0_linux_amd64.tar.gz": demoArchive(t, "1.2.0")}, true, nil)
	_, err := fetchGH(t, g.fetcher(nil, "windows", "arm64"), "github.com/acme/vigie-argo@v1.2.0")
	if err == nil || !strings.Contains(err.Error(), "no asset for windows/arm64") || !strings.Contains(err.Error(), "demo_1.2.0_linux_amd64.tar.gz") {
		t.Fatalf("err = %v", err)
	}
}

func TestGitHubZipAsset(t *testing.T) {
	g := newFakeGitHub(t)
	zipData := makeZip(t, file("vigie-plugin.yaml", fmt.Sprintf(demoManifest, "1.2.0"), 0o644), file("bin/demo", "MZ", 0o755))
	g.publish("v1.2.0", map[string][]byte{"demo_1.2.0_windows_amd64.zip": zipData}, true, nil)
	pkg, err := fetchGH(t, g.fetcher(nil, "windows", "amd64"), "github.com/acme/vigie-argo@v1.2.0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(pkg.Dir, "bin", "demo")); err != nil {
		t.Fatal(err)
	}
}

func TestGitHubManifestVersionMustMatchTag(t *testing.T) {
	g := newFakeGitHub(t)
	g.publish("v1.2.0", map[string][]byte{"demo_1.2.0_linux_amd64.tar.gz": demoArchive(t, "9.9.9")}, true, nil)
	_, err := fetchGH(t, g.fetcher(nil, "linux", "amd64"), "github.com/acme/vigie-argo@v1.2.0")
	if err == nil || !strings.Contains(err.Error(), "manifest says version 9.9.9") {
		t.Fatalf("err = %v", err)
	}
}

func TestGitHubErrors(t *testing.T) {
	t.Run("release not found", func(t *testing.T) {
		g := newFakeGitHub(t)
		_, err := fetchGH(t, g.fetcher(nil, "linux", "amd64"), "github.com/acme/vigie-argo@v9.0.0")
		if err == nil || !strings.Contains(err.Error(), "release v9.0.0 not found") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("rate limit", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.rateLimit = true
		_, err := fetchGH(t, g.fetcher(nil, "linux", "amd64"), "github.com/acme/vigie-argo@v1.0.0")
		if err == nil || !strings.Contains(err.Error(), "GITHUB_TOKEN") {
			t.Fatalf("err = %v", err)
		}
		if strings.Contains(err.Error(), "s3cr3t") {
			t.Fatal("token leaked in error")
		}
	})
	t.Run("redirect to plain HTTP", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.publish("v1.2.0", map[string][]byte{"demo_1.2.0_linux_amd64.tar.gz": demoArchive(t, "1.2.0")}, false, nil)
		g.assetHook = func(w http.ResponseWriter, r *http.Request, _ string) bool {
			http.Redirect(w, r, "http://downloads.example.invalid/x?token=abc", http.StatusFound)
			return true
		}
		_, err := fetchGH(t, g.fetcher(nil, "linux", "amd64"), "github.com/acme/vigie-argo@v1.2.0")
		if !errors.Is(err, errNotHTTPS) {
			t.Fatalf("err = %v", err)
		}
		if strings.Contains(err.Error(), "token=abc") {
			t.Error("pre-signed query leaked in the error")
		}
	})
	t.Run("oversized download", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.publish("v1.2.0", map[string][]byte{"demo_1.2.0_linux_amd64.tar.gz": demoArchive(t, "1.2.0")}, false, nil)
		f := NewFetcher(Options{HTTPClient: g.srv.Client(), GitHubAPI: g.srv.URL, GOOS: "linux", GOARCH: "amd64", Limits: Limits{MaxDownload: 10}})
		_, err := fetchGH(t, f, "github.com/acme/vigie-argo@v1.2.0")
		if err == nil || !strings.Contains(err.Error(), "limit") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("API over plain HTTP", func(t *testing.T) {
		f := NewFetcher(Options{GitHubAPI: "http://api.example.invalid"})
		_, err := fetchGH(t, f, "github.com/acme/vigie-argo@v1.2.0")
		if !errors.Is(err, errNotHTTPS) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestParseChecksums(t *testing.T) {
	h := strings.Repeat("ab", 32)
	got, err := ParseChecksums([]byte(h + "  a.tar.gz\n" + strings.ToUpper(h) + " *b.zip\n\n# comment\n"))
	if err != nil || got["a.tar.gz"] != h || got["b.zip"] != h {
		t.Fatalf("got %v %v", got, err)
	}
	for _, bad := range []string{"zz  a", h, h + "  a\n" + strings.Repeat("cd", 32) + "  a\n"} {
		if _, err := ParseChecksums([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
