package install

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestWASMAssetServesEveryPlatform(t *testing.T) {
	asset := func(names ...string) (out []ghAsset) {
		for _, n := range names {
			out = append(out, ghAsset{Name: n})
		}
		return out
	}
	for _, c := range []struct {
		assets []ghAsset
		want   string // "" = error
	}{
		{asset("p_1.0.0_wasm.tar.gz", "checksums.txt"), "p_1.0.0_wasm.tar.gz"},
		{asset("p_1.0.0_wasip1_wasm.tar.gz"), "p_1.0.0_wasip1_wasm.tar.gz"},
		{asset("p_1.0.0_linux_amd64.tar.gz", "p_1.0.0_wasm.tar.gz"), "p_1.0.0_wasm.tar.gz"},
		{asset("p_1.0.0_linux_amd64.tar.gz", "p-wasm_1.0.0_darwin_arm64.tar.gz"), "p_1.0.0_linux_amd64.tar.gz"},
		{asset("p_1.0.0_wasm.tar.gz", "q_1.0.0_wasm.tar.gz"), ""},
		{asset("p_1.0.0_darwin_arm64.tar.gz"), ""},
	} {
		got, err := platformAsset(c.assets, "linux", "amd64")
		if got.Name != c.want || (err == nil) != (c.want != "") {
			t.Errorf("%v: got %q, %v; want %q", assetNames(c.assets), got.Name, err, c.want)
		}
	}
}

func TestOCIWASMLayerServesEveryPlatform(t *testing.T) {
	layer := func(digest string, annotations map[string]string) ociDescriptor {
		return ociDescriptor{MediaType: LayerMediaType, Digest: digest, Annotations: annotations}
	}
	native := layer("native", map[string]string{PlatformAnnotation: "linux/amd64"})
	for _, l := range []ociDescriptor{
		layer("wasm", map[string]string{PlatformAnnotation: PlatformWASM}),
		layer("wasm", map[string]string{TitleAnnotation: "p_1.0.0_wasm.tar.gz"}),
	} {
		got, err := platformLayer(&ociManifest{Layers: []ociDescriptor{native, l}}, "linux", "amd64")
		if err != nil || got.Digest != "wasm" {
			t.Errorf("got %+v, %v", got, err)
		}
	}
	if got, err := platformLayer(&ociManifest{Layers: []ociDescriptor{native}}, "linux", "amd64"); err != nil || got.Digest != "native" {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestReleaseDigestIsTheSameOnEveryPlatform(t *testing.T) {
	g, s := newFakeGitHub(t), newTestSigstore(t)
	signedRelease(t, g, s, "v1.2.0", testWorkflow)
	var digests []string
	for _, p := range [][2]string{{"linux", "amd64"}, {"darwin", "arm64"}} {
		pkg, err := fetchGH(t, g.fetcher(s.verifier(), p[0], p[1]), "github.com/acme/vigie-argo@v1.2.0")
		if err != nil {
			t.Fatal(err)
		}
		digests = append(digests, pkg.Digest)
	}
	if want := "sha256:" + sum(g.releases["v1.2.0"][ChecksumsAsset]); digests[0] != want || digests[1] != want {
		t.Fatalf("digests = %v, want %s", digests, want)
	}
}

func TestSearchGitHub(t *testing.T) {
	var query string
	var limited atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if limited.Load() {
			w.Header().Set("X-RateLimit-Remaining", "0")
			http.Error(w, "", http.StatusForbidden)
			return
		}
		if r.URL.Path != "/search/repositories" {
			http.NotFound(w, r)
			return
		}
		query = r.URL.Query().Get("q")
		fmt.Fprint(w, `{"total_count": 7, "items": [
			{"name": "vigie-argo", "owner": {"login": "acme"}, "stargazers_count": 12, "description": "Argo\u001b[31m sync\nstatus"},
			{"name": "../evil", "owner": {"login": "acme"}},
			{"name": "vigie-helm", "owner": {"login": "jane"}, "description": null}]}`)
	}))
	defer srv.Close()
	f := NewFetcher(Options{HTTPClient: srv.Client(), GitHubAPI: srv.URL, GitHubToken: "x"})
	ls, total, err := f.SearchGitHub(context.Background(), "  argo sync ", 10)
	if err != nil {
		t.Fatal(err)
	}
	if query != "topic:vigie-plugin archived:false argo sync" || total != 7 || len(ls) != 2 {
		t.Fatalf("query %q, total %d, %+v", query, total, ls)
	}
	if ls[0].Source.String() != "github.com/acme/vigie-argo" || ls[0].Stars != 12 || strings.ContainsAny(ls[0].Description, "\x1b\n") {
		t.Fatalf("first = %+v", ls[0])
	}
	limited.Store(true)
	if _, _, err := f.SearchGitHub(context.Background(), "", 10); err == nil || !strings.Contains(err.Error(), "GITHUB_TOKEN") {
		t.Fatalf("rate limit: %v", err)
	}
}

func TestInspectVerifiesSignatures(t *testing.T) {
	g, s := newFakeGitHub(t), newTestSigstore(t)
	const workflow = "https://github.com/acme/vigie-argo/.github/workflows/release.yml@refs/tags/v1.0.0"
	signedRelease(t, g, s, "v1.0.0", workflow)
	signedRelease(t, g, s, "v2.0.0", "https://github.com/evil/fork/.github/workflows/release.yml@refs/tags/v2.0.0")
	g.publish("v3.0.0", map[string][]byte{"demo_3.0.0_linux_amd64.tar.gz": demoArchive(t, "3.0.0")}, true, nil)
	g.publish("v4.0.0", map[string][]byte{"demo_4.0.0_windows_arm64.tar.gz": demoArchive(t, "4.0.0")}, true, nil)
	var ls []Listing
	for _, tag := range []string{"v1.0.0", "v2.0.0", "v3.0.0", "v4.0.0", "v9.0.0"} {
		ls = append(ls, Listing{Source: Source{Kind: KindGitHub, Owner: "acme", Repo: "vigie-argo", Tag: tag}})
	}
	g.fetcher(s.verifier(), "linux", "amd64").Inspect(context.Background(), ls)
	want := []struct {
		state  SignatureState
		detail string
	}{{SignatureValid, ""}, {SignatureInvalid, "verification failed"}, {SignatureNone, ""}, {SignatureUnknown, "no asset for linux/amd64"}, {SignatureUnknown, "not found"}}
	for i, w := range want {
		if ls[i].Signature != w.state || !strings.Contains(ls[i].Detail, w.detail) || (w.detail == "") != (ls[i].Detail == "") {
			t.Errorf("%s: %+v, want state %d and detail %q", ls[i].Source, ls[i], w.state, w.detail)
		}
	}
	if ls[0].SignedBy != workflow || ls[0].Version != "1.0.0" {
		t.Errorf("signed listing = %+v", ls[0])
	}
	if g.requested("linux_amd64.tar.gz") {
		t.Error("the plugin itself was downloaded")
	}
}

func TestLoadIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.yaml")
	write := func(s string) {
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f := NewFetcher(Options{GitHubToken: "x"})
	write("plugins:\n  - {source: github.com/acme/vigie-argo@v1.0.0, description: Argo}\n  - {source: oci://registry.example.com/p:1.0.0, signer: acme/ci}\n")
	ls, err := f.LoadIndex(context.Background(), path)
	if err != nil || len(ls) != 2 || ls[0].Source.Tag != "v1.0.0" || ls[1].Signer != "acme/ci" {
		t.Fatalf("%+v, %v", ls, err)
	}
	for _, bad := range []string{"plugins: [{source: ./dir}]", "plugins: [{source: /abs}]", "plugins: [{source: github.com/x}]",
		"plugins: [{source: github.com/a/b, signer: nope}]", "plugins: {"} {
		write(bad)
		if _, err := f.LoadIndex(context.Background(), path); err == nil {
			t.Errorf("%s: accepted", bad)
		}
	}
	if _, err := f.LoadIndex(context.Background(), "http://example.com/index.yaml"); err == nil {
		t.Error("plain http accepted")
	}
}

// TestRepositoryWithSeveralPlugins installs from releases tagged
// <plugin>/vX.Y.Z.
func TestRepositoryWithSeveralPlugins(t *testing.T) {
	s := newTestSigstore(t)
	const base = "https://github.com/acme/plugins/.github/workflows/release.yml@refs/tags/"
	release := func(version string) map[string][]byte {
		return map[string][]byte{"demo_" + version + "_wasm.tar.gz": demoArchive(t, version)}
	}
	type rel struct {
		tag, signedFor string
		pre            bool
		assets         map[string][]byte
	}
	rels := []rel{
		{tag: "other/v9.0.0", signedFor: "other/v9.0.0", assets: release("9.0.0")},
		{tag: "demo/v1.10.0", signedFor: "demo/v1.10.0", assets: release("1.10.0")},
		{tag: "demo/v2.0.0-rc.1", signedFor: "demo/v2.0.0-rc.1", pre: true, assets: release("2.0.0-rc.1")},
		{tag: "demo/v1.9.0", signedFor: "demo/v1.9.0", assets: release("1.9.0")},
		{tag: "demo/v1.8.0", signedFor: "other/v1.8.0", assets: release("1.8.0")},
	}
	var srv *httptest.Server
	toJSON := func(r rel) ghRelease {
		out := ghRelease{TagName: r.tag, Prerelease: r.pre}
		for name := range r.assets {
			out.Assets = append(out.Assets, ghAsset{Name: name, URL: srv.URL + "/assets/" + r.tag + "/" + name})
		}
		return out
	}
	for i := range rels {
		r := &rels[i]
		var b strings.Builder
		for name, data := range r.assets {
			fmt.Fprintf(&b, "%s  %s\n", sum(data), name)
		}
		r.assets[ChecksumsAsset] = []byte(b.String())
		r.assets[BundleAsset] = s.sign(base+r.signedFor, GitHubActionsIssuer, r.assets[ChecksumsAsset])
	}
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		const repo = "/repos/acme/plugins/releases"
		switch p := req.URL.Path; p {
		case repo:
			var all []ghRelease
			for _, r := range rels {
				all = append(all, toJSON(r))
			}
			_ = json.NewEncoder(w).Encode(all)
			return
		case repo + "/latest":
			_ = json.NewEncoder(w).Encode(toJSON(rels[0]))
			return
		default:
			for _, r := range rels {
				if p == repo+"/tags/"+r.tag {
					_ = json.NewEncoder(w).Encode(toJSON(r))
					return
				}
				if name, ok := strings.CutPrefix(p, "/assets/"+r.tag+"/"); ok {
					_, _ = w.Write(r.assets[name])
					return
				}
			}
		}
		http.NotFound(w, req)
	}))
	defer srv.Close()
	f := NewFetcher(Options{HTTPClient: srv.Client(), GitHubAPI: srv.URL, GitHubToken: "x", Verifier: s.verifier(), GOOS: "linux", GOARCH: "amd64"})

	for source, want := range map[string]string{
		"github.com/acme/plugins/demo":        "github.com/acme/plugins/demo@v1.10.0", // highest stable, not the newest listed
		"github.com/acme/plugins/demo@v1.9.0": "github.com/acme/plugins/demo@v1.9.0",
	} {
		pkg, err := fetchGH(t, f, source)
		if err != nil {
			t.Fatalf("%s: %v", source, err)
		}
		if pkg.Source.String() != want || !pkg.Verification.Signed {
			t.Errorf("%s: %s, %+v", source, pkg.Source, pkg.Verification)
		}
	}
	// Signed by the release of another plugin of the repository.
	if pkg, err := fetchGH(t, f, "github.com/acme/plugins/demo@v1.8.0"); err != nil || pkg.Verification.Err == nil {
		t.Errorf("signature of another plugin accepted: %+v, %v", pkg, err)
	}
	for source, want := range map[string]string{
		"github.com/acme/plugins":              "holds several plugins",
		"github.com/acme/plugins/other@v9.0.0": `contains the plugin "demo"`,
		"github.com/acme/plugins/none":         "no release none/vX.Y.Z",
		"github.com/acme/plugins/demo@v7.0.0":  "demo/v7.0.0 not found",
	} {
		if _, err := fetchGH(t, f, source); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", source, err, want)
		}
	}
}
