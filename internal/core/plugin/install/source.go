// Package install fetches plugin packages from their sources (GitHub
// releases, OCI registries, local directories), verifies their Sigstore
// signatures and extracts them safely into a staging directory
// (ARCHITECTURE.md §9.9, docs/plugins.md). It never executes anything it
// downloads; the store (internal/core/plugin/store) decides what to do with
// the staged package after the user's consent.
package install

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
)

// Kind is the kind of a plugin source.
type Kind int

// Source kinds.
const (
	KindGitHub Kind = iota + 1 // github.com/owner/repo[/plugin][@tag]
	KindOCI                    // oci://registry/repository[:tag|@sha256:…]
	KindDir                    // local directory
)

// String implements fmt.Stringer.
func (k Kind) String() string {
	switch k {
	case KindGitHub:
		return "github"
	case KindOCI:
		return "oci"
	case KindDir:
		return "dir"
	default:
		return "unknown"
	}
}

// Source is a parsed plugin source.
type Source struct {
	Kind Kind
	// GitHub: repository and release tag ("" = latest release).
	Owner, Repo, Tag string
	// Plugin selects one plugin of a repository holding several, whose
	// release tags are "<plugin>/vX.Y.Z" (Tag holds only "vX.Y.Z"). "" for
	// a repository with a single plugin.
	Plugin string
	// OCI: registry host[:port], repository path and reference (a tag, or
	// a digest "sha256:<hex>").
	Registry, Repository, Reference string
	// Dir: absolute path.
	Path string
}

var (
	ghOwnerRE = regexp.MustCompile(`^[A-Za-z0-9](-?[A-Za-z0-9]){0,38}$`)
	ghRepoRE  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	ghTagRE   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._+-]{0,127}$`)
	pluginRE  = regexp.MustCompile(manifest.NamePattern)
	// OCI distribution spec grammar.
	ociRegistryRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:\d{1,5})?$`)
	ociRepoRE     = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*$`)
	ociTagRE      = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	ociDigestRE   = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

// ErrUnknownSource is returned for a source that is neither a GitHub
// repository, an OCI reference nor a local directory.
var ErrUnknownSource = errors.New("unknown plugin source")

// ParseSource parses a plugin source:
//
//	github.com/owner/repo@v1.2.0     GitHub release (latest release without @tag)
//	github.com/owner/repo/name@v1.2.0  release name/v1.2.0 of a repository with several plugins
//	oci://ghcr.io/owner/repo:1.2.0   OCI artifact (tag "latest" when absent, or @sha256:…)
//	./dir, /abs/dir, ~/dir, dir:/abs local directory
func ParseSource(s string) (Source, error) {
	s = strings.TrimSpace(s)
	switch {
	case s == "":
		return Source{}, fmt.Errorf("%w: empty", ErrUnknownSource)
	case strings.HasPrefix(s, "oci://"):
		return parseOCI(strings.TrimPrefix(s, "oci://"))
	case strings.HasPrefix(s, "github.com/"):
		return parseGitHub(strings.TrimPrefix(s, "github.com/"))
	case strings.HasPrefix(s, "https://github.com/"):
		return parseGitHub(strings.TrimPrefix(s, "https://github.com/"))
	case strings.HasPrefix(s, "dir:"):
		return parseDir(strings.TrimPrefix(s, "dir:"))
	case s == "." || s == ".." || s == "~" || strings.HasPrefix(s, "/") || strings.HasPrefix(s, "./") ||
		strings.HasPrefix(s, "../") || strings.HasPrefix(s, "~/") || filepath.IsAbs(s):
		return parseDir(s)
	}
	if fi, err := os.Stat(s); err == nil && fi.IsDir() {
		return parseDir(s)
	}
	return Source{}, fmt.Errorf("%w %q: use github.com/owner/repo@vX.Y.Z, oci://registry/repo:tag or a directory (./dir)", ErrUnknownSource, s)
}

func parseGitHub(s string) (Source, error) {
	repoPart, tag, hasTag := strings.Cut(s, "@")
	repoPart = strings.TrimSuffix(strings.TrimSuffix(repoPart, "/"), ".git")
	owner, repo, ok := strings.Cut(repoPart, "/")
	repo, plugin, several := strings.Cut(repo, "/")
	if several && !pluginRE.MatchString(plugin) {
		return Source{}, fmt.Errorf("invalid plugin name %q in %q: want github.com/owner/repo/plugin@vX.Y.Z", plugin, "github.com/"+s)
	}
	if !ok || !ghOwnerRE.MatchString(owner) || !ghRepoRE.MatchString(repo) || repo == "." || repo == ".." {
		return Source{}, fmt.Errorf("invalid GitHub source %q: want github.com/owner/repo@vX.Y.Z", "github.com/"+s)
	}
	if hasTag && !ghTagRE.MatchString(tag) {
		return Source{}, fmt.Errorf("invalid release tag %q", tag)
	}
	return Source{Kind: KindGitHub, Owner: owner, Repo: repo, Plugin: plugin, Tag: tag}, nil
}

func parseOCI(s string) (Source, error) {
	registry, rest, ok := strings.Cut(s, "/")
	if !ok || !ociRegistryRE.MatchString(registry) {
		return Source{}, fmt.Errorf("invalid OCI reference %q: want oci://registry/repository:tag", "oci://"+s)
	}
	repo, ref := rest, "latest"
	if r, d, found := strings.Cut(rest, "@"); found {
		repo, ref = r, d
		if !ociDigestRE.MatchString(ref) {
			return Source{}, fmt.Errorf("invalid OCI digest %q: want sha256:<64 hex>", ref)
		}
	} else if i := strings.LastIndex(rest, ":"); i >= 0 {
		repo, ref = rest[:i], rest[i+1:]
		if !ociTagRE.MatchString(ref) {
			return Source{}, fmt.Errorf("invalid OCI tag %q", ref)
		}
	}
	if !ociRepoRE.MatchString(repo) {
		return Source{}, fmt.Errorf("invalid OCI repository %q: lower-case letters, digits, separators", repo)
	}
	return Source{Kind: KindOCI, Registry: strings.ToLower(registry), Repository: repo, Reference: ref}, nil
}

func parseDir(s string) (Source, error) {
	if s == "~" || strings.HasPrefix(s, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return Source{}, fmt.Errorf("expand %s: %w", s, err)
		}
		s = filepath.Join(home, strings.TrimPrefix(s, "~"))
	}
	abs, err := filepath.Abs(s)
	if err != nil {
		return Source{}, fmt.Errorf("plugin directory %s: %w", s, err)
	}
	return Source{Kind: KindDir, Path: abs}, nil
}

// String renders the canonical form recorded in plugins.lock:
// "github.com/owner/repo@tag", "oci://registry/repo:tag" (or "@sha256:…")
// and "dir:/abs/path".
func (s Source) String() string {
	switch s.Kind {
	case KindGitHub:
		out := "github.com/" + s.Owner + "/" + s.Repo
		if s.Plugin != "" {
			out += "/" + s.Plugin
		}
		if s.Tag != "" {
			out += "@" + s.Tag
		}
		return out
	case KindOCI:
		sep := ":"
		if strings.HasPrefix(s.Reference, "sha256:") {
			sep = "@"
		}
		return "oci://" + s.Registry + "/" + s.Repository + sep + s.Reference
	case KindDir:
		return "dir:" + s.Path
	default:
		return ""
	}
}

// SameOrigin reports whether two sources are versions of the same plugin
// from the same place.
func (s Source) SameOrigin(o Source) bool {
	return s.Kind == o.Kind && strings.EqualFold(s.Owner+"/"+s.Repo, o.Owner+"/"+o.Repo) && s.Plugin == o.Plugin &&
		s.Registry == o.Registry && s.Repository == o.Repository && s.Path == o.Path
}

// releaseTag is the git tag of a GitHub source ("" = latest).
func (s Source) releaseTag() string {
	if s.Plugin == "" || s.Tag == "" {
		return s.Tag
	}
	return s.Plugin + "/" + s.Tag
}

// AtVersion returns the source pointing at another version: the release
// tag "v<version>" on GitHub ("" = latest release), the tag "<version>" in
// an OCI repository ("" = same reference). Directories are unchanged.
func (s Source) AtVersion(version string) Source {
	switch s.Kind {
	case KindGitHub:
		s.Tag = ""
		if version != "" {
			s.Tag = "v" + strings.TrimPrefix(version, "v")
		}
	case KindOCI:
		if version != "" {
			s.Reference = strings.TrimPrefix(version, "v")
		}
	}
	return s
}

// GitHubRepo derives the GitHub repository whose release workflow is
// expected to sign the source: the repository itself for GitHub sources,
// ghcr.io/<owner>/<repo>[/…] for OCI artifacts hosted on GitHub. ok is
// false when nothing can be derived (another registry, a directory).
func (s Source) GitHubRepo() (owner, repo string, ok bool) {
	switch s.Kind {
	case KindGitHub:
		return s.Owner, s.Repo, true
	case KindOCI:
		if s.Registry != "ghcr.io" {
			return "", "", false
		}
		parts := strings.Split(s.Repository, "/")
		if len(parts) < 2 {
			return "", "", false
		}
		return parts[0], parts[1], true
	}
	return "", "", false
}

// ParseSigner parses an explicit signer repository ("github.com/owner/repo"
// or "owner/repo").
func ParseSigner(s string) (owner, repo string, err error) {
	s = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s), "https://"), "github.com/")
	o, r, ok := strings.Cut(s, "/")
	if !ok || !ghOwnerRE.MatchString(o) || !ghRepoRE.MatchString(r) || r == "." || r == ".." {
		return "", "", fmt.Errorf("invalid signer %q: want github.com/owner/repo", s)
	}
	return o, r, nil
}

// RepoFromIdentity extracts "owner", "repo" from a GitHub Actions
// certificate identity (https://github.com/owner/repo/.github/workflows/…).
func RepoFromIdentity(identity string) (owner, repo string, ok bool) {
	rest, found := strings.CutPrefix(identity, "https://github.com/")
	if !found {
		return "", "", false
	}
	parts := strings.SplitN(rest, "/", 3)
	if len(parts) < 3 || !ghOwnerRE.MatchString(parts[0]) || !ghRepoRE.MatchString(parts[1]) {
		return "", "", false
	}
	return parts[0], parts[1], true
}
