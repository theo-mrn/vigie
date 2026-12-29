package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
)

// Options configures a Fetcher.
type Options struct {
	// HTTPClient is the base client (nil: default transport with
	// timeouts). It is wrapped by SecureClient.
	HTTPClient *http.Client
	// GitHubAPI is the GitHub API base URL (default https://api.github.com).
	GitHubAPI string
	// GitHubToken authenticates GitHub API calls (default $GITHUB_TOKEN).
	// It raises rate limits and gives access to private repositories; it
	// is never logged nor sent to another host.
	GitHubToken string
	// Verifier verifies signatures (default: Sigstore public good, TUF
	// cache in TUFCacheDir).
	Verifier *SigVerifier
	// TUFCacheDir caches the Sigstore TUF metadata.
	TUFCacheDir string
	// Limits bound downloads and extraction (zero fields: DefaultLimits).
	Limits Limits
	// GOOS and GOARCH select the platform (default: runtime's).
	GOOS, GOARCH string
}

// Fetcher downloads, verifies and stages plugin packages.
type Fetcher struct {
	client    *http.Client
	githubAPI string
	token     string
	verifier  *SigVerifier
	limits    Limits
	goos      string
	goarch    string
}

// NewFetcher returns a Fetcher.
func NewFetcher(o Options) *Fetcher {
	f := &Fetcher{
		client:    SecureClient(o.HTTPClient),
		githubAPI: o.GitHubAPI,
		token:     o.GitHubToken,
		verifier:  o.Verifier,
		limits:    o.Limits.orDefault(),
		goos:      o.GOOS,
		goarch:    o.GOARCH,
	}
	if f.githubAPI == "" {
		f.githubAPI = "https://api.github.com"
	}
	if f.token == "" {
		f.token = os.Getenv("GITHUB_TOKEN")
	}
	if f.goos == "" {
		f.goos = runtime.GOOS
	}
	if f.goarch == "" {
		f.goarch = runtime.GOARCH
	}
	if f.verifier == nil {
		cache := o.TUFCacheDir
		if cache == "" {
			cache = DefaultTUFCacheDir()
		}
		f.verifier = NewSigVerifier(PublicGoodTrustedRoot(cache, f.client))
	}
	return f
}

// DefaultTUFCacheDir is where the Sigstore TUF metadata is cached.
func DefaultTUFCacheDir() string {
	if d, err := os.UserCacheDir(); err == nil {
		return filepath.Join(d, "vigie", "sigstore-tuf")
	}
	return filepath.Join(os.TempDir(), "vigie-sigstore-tuf")
}

// Request is one fetch.
type Request struct {
	Source Source
	// Dev links a local directory by reference instead of copying it.
	Dev bool
	// StagingDir is an empty directory, on the same file system as the
	// plugins directory, where the package is extracted (unused with Dev).
	StagingDir string
	// Signer overrides the repository whose release workflow must have
	// signed the package ("github.com/owner/repo").
	Signer string
}

// Package is a fetched, verified (or unsigned) and staged package. Nothing
// in it has been executed.
type Package struct {
	// Dir holds vigie-plugin.yaml and the plugin files: a directory under
	// StagingDir, or the source directory itself with Dev.
	Dir      string
	Manifest *manifest.Manifest
	// ManifestPath is Dir/vigie-plugin.yaml.
	ManifestPath string
	Verification Verification
	// Source is the resolved source (the GitHub tag of "latest").
	Source Source
	// Digest ("sha256:<hex>") identifies the release on every platform: the
	// OCI manifest digest, or the hash of a GitHub release's checksums.txt.
	// Empty for a directory or a release without checksums.
	Digest string
	Dev    bool
}

// Fetch fetches a package. When the returned package's Verification.Err is
// set the signature did not verify and nothing else was downloaded: the
// caller must refuse it.
func (f *Fetcher) Fetch(ctx context.Context, req Request) (*Package, error) {
	if req.Dev && req.Source.Kind != KindDir {
		return nil, errors.New("--dev only applies to a local directory")
	}
	var (
		pkg *Package
		err error
	)
	switch req.Source.Kind {
	case KindGitHub:
		pkg, err = f.fetchGitHub(ctx, req.Source, req)
	case KindOCI:
		pkg, err = f.fetchOCI(ctx, req.Source, req)
	case KindDir:
		pkg, err = f.fetchDir(req)
	default:
		return nil, ErrUnknownSource
	}
	if err != nil {
		return nil, err
	}
	if pkg.Verification.Err != nil {
		return pkg, nil
	}
	if pkg.Dir, err = packageRoot(pkg.Dir); err != nil {
		return nil, fmt.Errorf("%s: %w", req.Source, err)
	}
	pkg.ManifestPath = filepath.Join(pkg.Dir, manifest.FileName)
	m, err := manifest.Load(pkg.ManifestPath)
	if err != nil {
		return nil, err
	}
	pkg.Manifest = m
	if want := pkg.Source.Plugin; want != "" && want != m.Name {
		return nil, fmt.Errorf("%s contains the plugin %q", pkg.Source, m.Name)
	}
	if want := pkg.Source.versionTag(); want != "" && want != m.Version {
		return nil, fmt.Errorf("%s: the manifest says version %s but the release is %s", pkg.Source, m.Version, want)
	}
	return pkg, nil
}

// versionTag returns the version a GitHub tag or OCI tag names, when it is
// a semantic version ("" otherwise).
func (s Source) versionTag() string {
	var tag string
	switch s.Kind {
	case KindGitHub:
		tag = s.Tag
	case KindOCI:
		tag = s.Reference
	default:
		return ""
	}
	if _, err := manifest.ParseVersion(tag); err != nil {
		return ""
	}
	return trimV(tag)
}

// packageRoot returns dir, or its single subdirectory when the manifest is
// there (archives wrapped in a top-level directory).
func packageRoot(dir string) (string, error) {
	if fi, err := os.Lstat(filepath.Join(dir, manifest.FileName)); err == nil {
		if !fi.Mode().IsRegular() {
			return "", fmt.Errorf("%s is not a regular file", manifest.FileName)
		}
		return dir, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	if len(entries) == 1 && entries[0].IsDir() {
		sub := filepath.Join(dir, entries[0].Name())
		if fi, err := os.Lstat(filepath.Join(sub, manifest.FileName)); err == nil && fi.Mode().IsRegular() {
			return sub, nil
		}
	}
	return "", fmt.Errorf("no %s at the root of the package", manifest.FileName)
}

func (f *Fetcher) fetchDir(req Request) (*Package, error) {
	src := req.Source
	fi, err := os.Stat(src.Path)
	if err != nil {
		return nil, fmt.Errorf("plugin directory: %w", err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", src.Path)
	}
	if req.Dev {
		return &Package{Dir: src.Path, Source: src, Dev: true}, nil
	}
	dst := filepath.Join(req.StagingDir, "pkg")
	if err := CopyDir(src.Path, dst, f.limits); err != nil {
		return nil, err
	}
	return &Package{Dir: dst, Source: src}, nil
}

// CopyDir copies a plugin directory with the extraction rules: regular
// files and directories only (symbolic links are refused), modes
// sanitized, limits enforced. VCS directories (.git, .hg, .svn) are
// skipped.
func CopyDir(src, dst string, lim Limits) error {
	lim = lim.orDefault()
	x := &extractor{dest: dst, lim: lim}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	// Files are opened through an os.Root: a file swapped for a link to
	// elsewhere after the walk saw it cannot be followed out of src.
	root, err := os.OpenRoot(src)
	if err != nil {
		return err
	}
	defer root.Close()
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		name := filepath.ToSlash(rel)
		if d.IsDir() && (d.Name() == ".git" || d.Name() == ".hg" || d.Name() == ".svn") {
			return filepath.SkipDir
		}
		target, err := x.target(name)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case info.IsDir():
			if err := x.count(name, 0); err != nil {
				return err
			}
			return x.mkdir(target)
		case info.Mode().IsRegular():
			in, err := root.Open(rel)
			if err != nil {
				return err
			}
			defer in.Close()
			if fi, err := in.Stat(); err != nil || !fi.Mode().IsRegular() || !os.SameFile(fi, info) {
				return unsafeEntry(name, "changed while being copied")
			}
			return x.file(name, target, info.Mode().Perm(), info.Size(), in)
		case info.Mode()&fs.ModeSymlink != 0:
			return unsafeEntry(name, "symbolic links are not copied: replace it with the file")
		default:
			return unsafeEntry(name, "unsupported file type %s", info.Mode().Type())
		}
	})
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response larger than %d bytes", limit)
	}
	return data, nil
}

// trimV drops a leading "v".
func trimV(s string) string { return strings.TrimPrefix(s, "v") }
