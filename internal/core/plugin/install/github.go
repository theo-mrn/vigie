package install

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// Release asset names (docs/plugins.md, "Publier"):
//
//	<name>_<version>_wasm.tar.gz          vigie-plugin.yaml + module, for every platform
//	<name>_<version>_<os>_<arch>.tar.gz   vigie-plugin.yaml + binaries
//	checksums.txt                         sha256 of every asset
//	checksums.txt.sigstore.json           cosign keyless bundle over checksums.txt
const (
	ChecksumsAsset = "checksums.txt"
	BundleAsset    = "checksums.txt.sigstore.json"
	maxChecksums   = 1 << 20
	maxAPIResponse = 4 << 20
)

type ghRelease struct {
	TagName    string    `json:"tag_name"`
	Draft      bool      `json:"draft"`
	Prerelease bool      `json:"prerelease"`
	Assets     []ghAsset `json:"assets"`
}

type ghAsset struct {
	Name string `json:"name"`
	// URL is the API URL of the asset (served as a redirect to the file
	// with Accept: application/octet-stream; works for private repos).
	URL string `json:"url"`
	// BrowserURL is the public download URL: no token, and no API rate
	// limit.
	BrowserURL string `json:"browser_download_url"`
	Size       int64  `json:"size"`
}

func (f *Fetcher) ghHeader(accept string) http.Header {
	h := http.Header{}
	h.Set("Accept", accept)
	h.Set("X-GitHub-Api-Version", "2022-11-28")
	if f.token != "" {
		// Sent to the API host only: net/http drops it on redirects to the
		// download host. Never logged.
		h.Set("Authorization", "Bearer "+f.token)
	}
	return h
}

// ghReleases is how many releases are read to find the latest one of a
// plugin in a repository holding several.
const ghReleases = 100

// ghRelease returns the release of src: its tag, or else the latest one.
func (f *Fetcher) ghRelease(ctx context.Context, src Source) (*ghRelease, error) {
	repo := "github.com/" + src.Owner + "/" + src.Repo
	path := "releases/latest"
	switch {
	case src.Tag != "":
		path = "releases/tags/" + url.PathEscape(src.releaseTag())
	case src.Plugin != "":
		path = "releases?per_page=" + strconv.Itoa(ghReleases)
	}
	u := strings.TrimSuffix(f.githubAPI, "/") + "/repos/" + url.PathEscape(src.Owner) + "/" + url.PathEscape(src.Repo) + "/" + path
	data, err := getBytes(ctx, f.client, u, f.ghHeader("application/vnd.github+json"), maxAPIResponse)
	if err != nil {
		var he *HTTPError
		if errors.As(err, &he) {
			switch {
			case he.Status == http.StatusNotFound:
				if src.Tag == "" {
					return nil, fmt.Errorf("%s has no published release (or the repository is private: set GITHUB_TOKEN)", repo)
				}
				return nil, fmt.Errorf("release %s not found in %s (or the repository is private: set GITHUB_TOKEN)", src.releaseTag(), repo)
			case rateLimited(err):
				return nil, errRateLimit
			}
		}
		return nil, err
	}
	var rel ghRelease
	if src.Tag == "" && src.Plugin != "" {
		var all []ghRelease
		if err := json.Unmarshal(data, &all); err != nil {
			return nil, fmt.Errorf("GitHub releases: invalid JSON: %w", err)
		}
		latest, ok := latestOf(all, src.Plugin)
		if !ok {
			return nil, fmt.Errorf("%s has no release %s/vX.Y.Z among its last %d", repo, src.Plugin, ghReleases)
		}
		return &latest, nil
	}
	if err := json.Unmarshal(data, &rel); err != nil {
		return nil, fmt.Errorf("GitHub release: invalid JSON: %w", err)
	}
	if rel.TagName == "" {
		return nil, errors.New("GitHub release without a tag")
	}
	if want := src.releaseTag(); want != "" && rel.TagName != want {
		return nil, fmt.Errorf("GitHub returned release %q for tag %q", rel.TagName, want)
	}
	if rel.Draft {
		return nil, fmt.Errorf("release %s is a draft", rel.TagName)
	}
	if plugin, _, several := strings.Cut(rel.TagName, "/"); several && src.Plugin == "" {
		return nil, fmt.Errorf("%s holds several plugins: name one, such as %s/%s", repo, repo, protocol.SanitizeLine(plugin, 64))
	}
	return &rel, nil
}

// latestOf returns the highest stable release of one plugin.
func latestOf(all []ghRelease, plugin string) (ghRelease, bool) {
	var (
		best  ghRelease
		bestV manifest.Version
		found bool
	)
	for _, r := range all {
		tag, ok := strings.CutPrefix(r.TagName, plugin+"/")
		if !ok || r.Draft || r.Prerelease {
			continue
		}
		v, err := manifest.ParseVersion(tag)
		if err != nil || len(v.Pre) > 0 || (found && v.Compare(bestV) <= 0) {
			continue
		}
		best, bestV, found = r, v, true
	}
	return best, found
}

// wasmSuffix ends the name (without extension) of the archive of a
// WebAssembly plugin: "_wasm", or the "_wasip1_wasm" GoReleaser derives
// from GOOS and GOARCH.
const wasmSuffix = "_wasm"

// platformAsset picks the archive for goos/goarch: the WebAssembly archive
// (_wasm.tar.gz), which serves every platform, or else the asset whose name
// ends with _<os>_<arch>.tar.gz (or .zip). Several matches are an error.
func platformAsset(assets []ghAsset, goos, goarch string) (ghAsset, error) {
	var found, wasm []ghAsset
	var names []string
	for _, a := range assets {
		if FormatOf(a.Name) == "" {
			continue
		}
		names = append(names, a.Name)
		base := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(a.Name, ".tar.gz"), ".tgz"), ".zip")
		switch {
		case strings.HasSuffix(base, wasmSuffix):
			wasm = append(wasm, a)
		case strings.HasSuffix(base, "_"+goos+"_"+goarch):
			found = append(found, a)
		}
	}
	if len(wasm) > 0 {
		found = wasm
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		if len(names) == 0 {
			return ghAsset{}, errors.New("the release has no .tar.gz or .zip asset (see docs/plugins.md for the expected layout)")
		}
		return ghAsset{}, fmt.Errorf("no asset for %s/%s (want <name>_<version>_%s_%s.tar.gz or <name>_<version>_wasm.tar.gz); assets: %s", goos, goarch, goos, goarch, strings.Join(names, ", "))
	default:
		return ghAsset{}, fmt.Errorf("several assets for %s/%s: %s", goos, goarch, strings.Join(assetNames(found), ", "))
	}
}

func assetNames(as []ghAsset) []string {
	out := make([]string, len(as))
	for i, a := range as {
		out[i] = a.Name
	}
	return out
}

func findAsset(assets []ghAsset, name string) (ghAsset, bool) {
	i := slices.IndexFunc(assets, func(a ghAsset) bool { return a.Name == name })
	if i < 0 {
		return ghAsset{}, false
	}
	return assets[i], true
}

// ParseChecksums parses a sha256sum file ("<hex>  <name>" or
// "<hex> *<name>" per line).
func ParseChecksums(data []byte) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		sum, name, ok := strings.Cut(line, " ")
		name = strings.TrimPrefix(strings.TrimSpace(name), "*")
		if !ok || len(sum) != 64 || name == "" || strings.Trim(strings.ToLower(sum), "0123456789abcdef") != "" {
			return nil, fmt.Errorf("checksums.txt line %d: want \"<sha256>  <file>\"", n)
		}
		if prev, dup := out[name]; dup && !strings.EqualFold(prev, sum) {
			return nil, fmt.Errorf("checksums.txt: conflicting entries for %s", name)
		}
		out[name] = strings.ToLower(sum)
	}
	return out, sc.Err()
}

func (f *Fetcher) fetchGitHub(ctx context.Context, src Source, req Request) (*Package, error) {
	rel, err := f.ghRelease(ctx, src)
	if err != nil {
		return nil, err
	}
	src.Tag = strings.TrimPrefix(rel.TagName, src.Plugin+"/")
	asset, err := platformAsset(rel.Assets, f.goos, f.goarch)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", src, err)
	}
	octet := f.ghHeader("application/octet-stream")

	pkg := &Package{Source: src}
	rs, err := f.releaseSums(ctx, src, rel, req.Signer, false)
	if err != nil {
		return nil, err
	}
	pkg.Verification = rs.verification
	if pkg.Verification.Err != nil {
		// Refuse before downloading anything else.
		return pkg, nil
	}
	sums := rs.sums
	pkg.Digest = rs.digest

	archive := filepath.Join(req.StagingDir, "download"+formatExt(asset.Name))
	out, err := os.OpenFile(archive, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	sum, _, err := download(ctx, f.client, asset.URL, octet, f.limits.MaxDownload, out)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", asset.Name, err)
	}
	if sums != nil {
		want, ok := sums[asset.Name]
		if !ok {
			return nil, fmt.Errorf("%s: %s is not listed in %s", src, asset.Name, ChecksumsAsset)
		}
		if want != sum {
			return nil, fmt.Errorf("%s: checksum mismatch for %s (got sha256 %s, %s says %s)", src, asset.Name, sum, ChecksumsAsset, want)
		}
	}
	dir := filepath.Join(req.StagingDir, "pkg")
	if err := Extract(archive, dir, FormatOf(asset.Name), f.limits); err != nil {
		return nil, fmt.Errorf("%s: %w", asset.Name, err)
	}
	_ = os.Remove(archive)
	pkg.Dir = dir
	return pkg, nil
}

// releaseSums is what checksums.txt says about a release.
type releaseSums struct {
	sums         map[string]string // nil: the release has no checksums.txt
	digest       string            // "sha256:<hex>" of checksums.txt
	verification Verification
}

// releaseSums downloads checksums.txt and verifies its signature, if any.
// With public, files come from their public download URL: no token and no
// API rate limit, but no private repository either.
func (f *Fetcher) releaseSums(ctx context.Context, src Source, rel *ghRelease, signer string, public bool) (releaseSums, error) {
	var out releaseSums
	get := func(a ghAsset, limit int64) ([]byte, error) {
		u, h := a.URL, f.ghHeader("application/octet-stream")
		if public && a.BrowserURL != "" {
			u, h = a.BrowserURL, nil
		}
		data, err := getBytes(ctx, f.client, u, h, limit)
		if err != nil {
			return nil, fmt.Errorf("download %s: %w", a.Name, err)
		}
		return data, nil
	}
	sumsAsset, hasSums := findAsset(rel.Assets, ChecksumsAsset)
	bundleAsset, hasBundle := findAsset(rel.Assets, BundleAsset)
	if hasBundle && !hasSums {
		return out, fmt.Errorf("%s: %s without %s", src, BundleAsset, ChecksumsAsset)
	}
	if !hasSums {
		return out, nil
	}
	data, err := get(sumsAsset, maxChecksums)
	if err != nil {
		return out, err
	}
	if out.sums, err = ParseChecksums(data); err != nil {
		return out, err
	}
	out.digest = "sha256:" + sha256Hex(data)
	if !hasBundle {
		return out, nil
	}
	id, err := f.identity(src, signer, tagRegexp(src.Plugin, strings.TrimPrefix(rel.TagName, src.Plugin+"/")))
	if err != nil {
		return out, err
	}
	bundleData, err := get(bundleAsset, MaxBundleSize)
	if err != nil {
		return out, err
	}
	out.verification = f.verifier.VerifyBlob(ctx, bundleData, data, id)
	return out, nil
}

func formatExt(name string) string {
	if FormatOf(name) == FormatZip {
		return ".zip"
	}
	return ".tar.gz"
}

// identity returns the identity a signature of src must carry: a release
// workflow of the explicit signer repository, else of the repository the
// source derives from (GitHub repository, ghcr.io/<owner>/<repo>).
func (f *Fetcher) identity(src Source, signer, tagRE string) (Identity, error) {
	if signer != "" {
		owner, repo, err := ParseSigner(signer)
		if err != nil {
			return Identity{}, err
		}
		// The explicit signer's tags are unrelated to the source's.
		return GitHubIdentity(owner, repo, ""), nil
	}
	owner, repo, ok := src.GitHubRepo()
	if !ok {
		return Identity{}, fmt.Errorf("%s is signed but its expected signer cannot be derived from the source: pass --signer github.com/<owner>/<repo>", src)
	}
	return GitHubIdentity(owner, repo, tagRE), nil
}
