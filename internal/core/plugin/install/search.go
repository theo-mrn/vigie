package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// Topic is the GitHub topic plugin repositories give themselves to be found.
const Topic = "vigie-plugin"

// Search bounds.
const (
	MaxSearchResults = 50
	maxIndexSize     = 1 << 20
	inspectWorkers   = 4
)

// SignatureState is what Inspect found about the latest release.
type SignatureState int

// Signature states.
const (
	SignatureUnknown SignatureState = iota // not checked, or the check failed (Detail)
	SignatureValid                         // verified, signed by the expected repository
	SignatureNone                          // not signed
	SignatureInvalid                       // a signature exists but does not verify: refused at install
)

// Listing is a plugin found by SearchGitHub or LoadIndex.
type Listing struct {
	// Source is installable as is once Inspect resolved the release.
	Source      Source
	Description string
	Stars       int
	// Signer is the signing repository an index states ("" = derived from
	// the source).
	Signer string

	// Filled in by Inspect.
	Version   string // version of the release, "" when there is none
	Signature SignatureState
	SignedBy  string
	Detail    string // why the release cannot be used, or not checked
}

// SearchGitHub lists the public repositories with the topic "vigie-plugin"
// matching query, most starred first. Anyone can give a repository that
// topic: being listed says nothing about trust.
func (f *Fetcher) SearchGitHub(ctx context.Context, query string, limit int) (found []Listing, total int, err error) {
	q := "topic:" + Topic + " archived:false"
	if query = strings.TrimSpace(query); query != "" {
		q += " " + query
	}
	v := url.Values{"q": {q}, "sort": {"stars"}, "order": {"desc"}, "per_page": {strconv.Itoa(min(max(limit, 1), MaxSearchResults))}}
	u := strings.TrimSuffix(f.githubAPI, "/") + "/search/repositories?" + v.Encode()
	data, err := getBytes(ctx, f.client, u, f.ghHeader("application/vnd.github+json"), maxAPIResponse)
	if err != nil {
		if rateLimited(err) {
			return nil, 0, errRateLimit
		}
		return nil, 0, fmt.Errorf("GitHub search: %w", err)
	}
	var res struct {
		Total int `json:"total_count"`
		Items []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Stars       int    `json:"stargazers_count"`
			Owner       struct {
				Login string `json:"login"`
			} `json:"owner"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, 0, fmt.Errorf("GitHub search: invalid JSON: %w", err)
	}
	for _, it := range res.Items {
		if !ghOwnerRE.MatchString(it.Owner.Login) || !ghRepoRE.MatchString(it.Name) {
			continue
		}
		found = append(found, Listing{Source: Source{Kind: KindGitHub, Owner: it.Owner.Login, Repo: it.Name},
			Description: protocol.SanitizeLine(it.Description, 200), Stars: it.Stars})
	}
	return found, res.Total, nil
}

// LoadIndex reads a team index, an https:// URL or a file:
//
//	plugins:
//	  - source: github.com/acme/vigie-argo       # or …/repo/plugin, or oci://…
//	    description: Argo CD sync status
//	    signer: github.com/acme/ci               # optional, as in --signer
func (f *Fetcher) LoadIndex(ctx context.Context, location string) ([]Listing, error) {
	var (
		data []byte
		err  error
	)
	if strings.HasPrefix(location, "https://") {
		data, err = getBytes(ctx, f.client, location, nil, maxIndexSize)
	} else {
		data, err = readIndexFile(location)
	}
	if err != nil {
		return nil, fmt.Errorf("plugin index: %w", err)
	}
	var idx struct {
		Plugins []struct {
			Source      string `yaml:"source"`
			Description string `yaml:"description"`
			Signer      string `yaml:"signer"`
		} `yaml:"plugins"`
	}
	if err := yaml.Unmarshal(data, &idx); err != nil {
		return nil, fmt.Errorf("plugin index %s: invalid YAML: %w", location, err)
	}
	out := make([]Listing, 0, len(idx.Plugins))
	for i, p := range idx.Plugins {
		fail := func(err error) error { return fmt.Errorf("plugin index %s: plugins[%d]: %w", location, i, err) }
		if !strings.HasPrefix(p.Source, "github.com/") && !strings.HasPrefix(p.Source, "oci://") {
			return nil, fail(fmt.Errorf("source %q: want github.com/owner/repo or oci://registry/repo", p.Source))
		}
		src, err := ParseSource(p.Source)
		if err != nil {
			return nil, fail(err)
		}
		if p.Signer != "" {
			if _, _, err := ParseSigner(p.Signer); err != nil {
				return nil, fail(err)
			}
		}
		out = append(out, Listing{Source: src, Description: protocol.SanitizeLine(p.Description, 200), Signer: p.Signer})
	}
	return out, nil
}

func readIndexFile(path string) ([]byte, error) {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		path = filepath.Join(home, rest)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return readLimited(file, maxIndexSize)
}

// Inspect looks up the release of each listing and verifies its signature,
// without downloading the plugins themselves. A listing that cannot be
// checked says why in Detail.
func (f *Fetcher) Inspect(ctx context.Context, ls []Listing) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, inspectWorkers)
	for i := range ls {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			f.inspect(ctx, &ls[i])
		})
	}
	wg.Wait()
}

func (f *Fetcher) inspect(ctx context.Context, l *Listing) {
	var (
		v   Verification
		err error
	)
	switch l.Source.Kind {
	case KindGitHub:
		v, err = f.inspectGitHub(ctx, l)
	case KindOCI:
		var p ociPlugin
		p, err = f.ociPlugin(ctx, &registry{f: f, host: l.Source.Registry, repo: l.Source.Repository}, l.Source, l.Signer)
		if err == nil {
			v, l.Version = p.verification, l.Source.versionTag()
		}
	default:
		err = ErrUnknownSource
	}
	switch {
	case err != nil:
		l.Detail = protocol.SanitizeLine(err.Error(), 300)
	case v.Err != nil:
		l.Signature, l.Detail = SignatureInvalid, protocol.SanitizeLine(v.Err.Error(), 300)
	case v.Signed:
		l.Signature, l.SignedBy = SignatureValid, v.Identity
	default:
		l.Signature = SignatureNone
	}
}

func (f *Fetcher) inspectGitHub(ctx context.Context, l *Listing) (Verification, error) {
	rel, err := f.ghRelease(ctx, l.Source)
	if err != nil {
		return Verification{}, err
	}
	tag := strings.TrimPrefix(rel.TagName, l.Source.Plugin+"/")
	if !ghTagRE.MatchString(tag) {
		return Verification{}, errors.New("the release tag is not one Vigie can install")
	}
	l.Source.Tag, l.Version = tag, trimV(tag)
	if _, err = platformAsset(rel.Assets, f.goos, f.goarch); err != nil {
		return Verification{}, err
	}
	// Without a token, files come from their public URL: the API allows
	// only 60 anonymous requests an hour.
	rs, err := f.releaseSums(ctx, l.Source, rel, l.Signer, f.token == "")
	return rs.verification, err
}

var errRateLimit = errors.New("GitHub API rate limit exceeded: set GITHUB_TOKEN to a token (no scope needed for public repositories) and retry")

// rateLimited reports whether a GitHub API call failed on the rate limit.
func rateLimited(err error) bool {
	var he *HTTPError
	return errors.As(err, &he) && (he.Status == http.StatusForbidden || he.Status == http.StatusTooManyRequests) &&
		he.Header.Get("X-RateLimit-Remaining") == "0"
}
