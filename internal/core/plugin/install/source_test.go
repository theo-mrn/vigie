package install

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestParseSource(t *testing.T) {
	cwd, _ := os.Getwd()
	cases := []struct {
		in   string
		want string
		kind Kind
	}{
		{"github.com/acme/vigie-argo@v1.2.0", "github.com/acme/vigie-argo@v1.2.0", KindGitHub},
		{"https://github.com/acme/vigie-argo", "github.com/acme/vigie-argo", KindGitHub},
		{"github.com/acme/plugins/helm@v1.2.0", "github.com/acme/plugins/helm@v1.2.0", KindGitHub},
		{"github.com/acme/plugins/helm", "github.com/acme/plugins/helm", KindGitHub},
		{"github.com/acme/vigie-argo.git@v1.0.0-rc.1", "github.com/acme/vigie-argo@v1.0.0-rc.1", KindGitHub},
		{"oci://ghcr.io/acme/vigie-argo:1.2.0", "oci://ghcr.io/acme/vigie-argo:1.2.0", KindOCI},
		{"oci://ghcr.io/acme/vigie-argo", "oci://ghcr.io/acme/vigie-argo:latest", KindOCI},
		{"oci://localhost:5000/a/b@sha256:" + strings.Repeat("a", 64), "oci://localhost:5000/a/b@sha256:" + strings.Repeat("a", 64), KindOCI},
		{"./plugin", "dir:" + filepath.Join(cwd, "plugin"), KindDir},
		{"dir:/opt/p", "dir:" + mustAbs("/opt/p"), KindDir},
	}
	for _, tc := range cases {
		s, err := ParseSource(tc.in)
		if err != nil {
			t.Errorf("%s: %v", tc.in, err)
			continue
		}
		if s.Kind != tc.kind || s.String() != tc.want {
			t.Errorf("%s: got %v %s, want %v %s", tc.in, s.Kind, s, tc.kind, tc.want)
		}
		// The canonical form parses back to itself.
		if back, err := ParseSource(s.String()); err != nil || back.String() != s.String() {
			t.Errorf("%s: round trip %v %v", tc.in, back, err)
		}
	}
	for _, bad := range []string{"", "acme/vigie", "github.com/acme", "github.com/../x", "github.com/a/b/c/d", "github.com/a/b/Bad_Name", "github.com/a/b/../c", "github.com/a/b@bad/tag",
		"oci://ghcr.io/ACME/x:1", "oci://ghcr.io/a/b@sha256:short", "oci://ghcr.io", "http://example.com/x"} {
		if _, err := ParseSource(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestSourceAtVersionAndRepo(t *testing.T) {
	s, _ := ParseSource("github.com/acme/x@v1.0.0")
	if got := s.AtVersion("1.1.0").String(); got != "github.com/acme/x@v1.1.0" {
		t.Errorf("AtVersion = %s", got)
	}
	if got := s.AtVersion("").String(); got != "github.com/acme/x" {
		t.Errorf("AtVersion(latest) = %s", got)
	}
	o, _ := ParseSource("oci://ghcr.io/acme/x/plugin:1.0.0")
	if got := o.AtVersion("v2.0.0").String(); got != "oci://ghcr.io/acme/x/plugin:2.0.0" {
		t.Errorf("AtVersion = %s", got)
	}
	if ow, r, ok := o.GitHubRepo(); !ok || ow != "acme" || r != "x" {
		t.Errorf("GitHubRepo = %s %s %v", ow, r, ok)
	}
	q, _ := ParseSource("oci://quay.io/acme/x:1")
	if _, _, ok := q.GitHubRepo(); ok {
		t.Error("quay.io should not derive a GitHub repository")
	}
	if ow, r, ok := RepoFromIdentity(testWorkflow); !ok || ow != "acme" || r != "vigie-argo" {
		t.Errorf("RepoFromIdentity = %s %s %v", ow, r, ok)
	}
}

func TestGitHubIdentityRegexp(t *testing.T) {
	re := regexp.MustCompile(GitHubIdentity("acme", "vigie-argo", TagRegexp("v1.2.0")).SANRegexp)
	ok := []string{
		testWorkflow,
		"https://github.com/ACME/Vigie-Argo/.github/workflows/release.yml@refs/tags/v1.2.0",
		"https://github.com/acme/vigie-argo/.github/workflows/publish.yaml@refs/tags/v1.2.0",
		"https://github.com/acme/vigie-argo/.github/workflows/release.yml@refs/tags/1.2.0",
	}
	ko := []string{
		"https://github.com/acme/vigie-argo/.github/workflows/release.yml@refs/heads/main",
		"https://github.com/acme/vigie-argo/.github/workflows/release.yml@refs/tags/v1.2.0-evil",
		"https://github.com/acme/vigie-argo/.github/workflows/release.yml@refs/tags/v1.2.0/x",
		"https://github.com/acme/vigie-argo-evil/.github/workflows/release.yml@refs/tags/v1.2.0",
		"https://github.com/evil/acme/vigie-argo/.github/workflows/release.yml@refs/tags/v1.2.0",
		"https://github.com/acme/vigie-argo/.github/workflows/release.sh@refs/tags/v1.2.0",
		"https://gitlab.com/acme/vigie-argo/.github/workflows/release.yml@refs/tags/v1.2.0",
		"https://github.com/acme/vigie-argo/.github/workflows/release.yml@refs/tags/v1x2x0",
	}
	for _, s := range ok {
		if !re.MatchString(s) {
			t.Errorf("rejected %s", s)
		}
	}
	for _, s := range ko {
		if re.MatchString(s) {
			t.Errorf("accepted %s", s)
		}
	}
	anyTag := regexp.MustCompile(GitHubIdentity("acme", "x", "").SANRegexp)
	if !anyTag.MatchString("https://github.com/acme/x/.github/workflows/r.yml@refs/tags/release/2") ||
		anyTag.MatchString("https://github.com/acme/x/.github/workflows/r.yml@refs/heads/main") {
		t.Error("any-tag identity")
	}
}

func TestVerifyRejectsGarbage(t *testing.T) {
	s := newTestSigstore(t)
	id := GitHubIdentity("acme", "vigie-argo", "")
	for name, b := range map[string][]byte{"not json": []byte("nope"), "empty": []byte("{}"), "huge": make([]byte, MaxBundleSize+1)} {
		if v := s.verifier().VerifyBlob(context.Background(), b, []byte("x"), id); v.Err == nil || v.Signed {
			t.Errorf("%s: %+v", name, v)
		}
	}
	if v := s.verifier().VerifyDigest(context.Background(), []byte("{}"), "sha256:zz", id); v.Err == nil {
		t.Error("invalid digest accepted")
	}
}

func TestTrustedRootFromEnvAndOffline(t *testing.T) {
	t.Setenv(TrustedRootEnv, filepath.Join(t.TempDir(), "missing.json"))
	_, err := PublicGoodTrustedRoot(t.TempDir(), SecureClient(nil))(context.Background())
	if !errors.Is(err, ErrTrustedRoot) || !strings.Contains(err.Error(), TrustedRootEnv) {
		t.Fatalf("err = %v", err)
	}

	// Unreachable TUF repository and no cache: a clear, actionable error.
	t.Setenv(TrustedRootEnv, "")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	tufMirror = srv.URL
	defer func() { tufMirror = "" }()
	_, err = PublicGoodTrustedRoot(t.TempDir(), SecureClient(srv.Client()))(context.Background())
	if !errors.Is(err, ErrTrustedRoot) || !strings.Contains(err.Error(), "offline") || !strings.Contains(err.Error(), TrustedRootEnv) {
		t.Fatalf("err = %v", err)
	}
}

// TestPublicGoodTrustedRootNetwork fetches the real Sigstore trusted root.
// It needs the network: run with VIGIE_NETWORK_TESTS=1.
func TestPublicGoodTrustedRootNetwork(t *testing.T) {
	if os.Getenv("VIGIE_NETWORK_TESTS") == "" {
		t.Skip("network test: set VIGIE_NETWORK_TESTS=1")
	}
	tm, err := PublicGoodTrustedRoot(t.TempDir(), SecureClient(nil))(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(tm.FulcioCertificateAuthorities()) == 0 || len(tm.RekorLogs()) == 0 {
		t.Fatal("empty trusted root")
	}
}

// TestRealSigstoreBundleNetwork verifies a real cosign keyless bundle
// (GoReleaser's own release, signed exactly like Vigie plugins are) with
// the production verifier and the public-good trusted root. It needs the
// network: run with VIGIE_NETWORK_TESTS=1.
func TestRealSigstoreBundleNetwork(t *testing.T) {
	if os.Getenv("VIGIE_NETWORK_TESTS") == "" {
		t.Skip("network test: set VIGIE_NETWORK_TESTS=1")
	}
	const base = "https://github.com/goreleaser/goreleaser/releases/download/v2.20.5/"
	c := SecureClient(nil)
	ctx := context.Background()
	sums, err := getBytes(ctx, c, base+ChecksumsAsset, nil, maxChecksums)
	if err != nil {
		t.Fatal(err)
	}
	b, err := getBytes(ctx, c, base+BundleAsset, nil, MaxBundleSize)
	if err != nil {
		t.Fatal(err)
	}
	v := NewSigVerifier(PublicGoodTrustedRoot(t.TempDir(), c))
	got := v.VerifyBlob(ctx, b, sums, GitHubIdentity("goreleaser", "goreleaser", TagRegexp("v2.20.5")))
	if !got.Signed || got.Err != nil {
		t.Fatalf("verification = %+v", got)
	}
	t.Logf("signed by %s", got.Identity)
	if bad := v.VerifyBlob(ctx, b, sums, GitHubIdentity("goreleaser", "goreleaser", TagRegexp("v2.20.4"))); bad.Err == nil {
		t.Fatal("verified against the wrong tag")
	}
	if bad := v.VerifyBlob(ctx, b, append(sums, '\n'), GitHubIdentity("goreleaser", "goreleaser", "")); bad.Err == nil {
		t.Fatal("verified a modified artifact")
	}
}

// mustAbs is filepath.Abs without the error: "/opt/p" gains a drive letter
// on Windows.
func mustAbs(p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		panic(err)
	}
	return a
}
