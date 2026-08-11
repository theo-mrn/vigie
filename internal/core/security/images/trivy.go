package images

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// TrivyResult is the subset of the `trivy image --format json` output Vigie
// reads (schema version 2).
type TrivyResult struct {
	ArtifactName string `json:"ArtifactName"`
	Metadata     struct {
		ImageID     string   `json:"ImageID"`
		RepoDigests []string `json:"RepoDigests"`
	} `json:"Metadata"`
	Results []struct {
		Target          string `json:"Target"`
		Vulnerabilities []struct {
			VulnerabilityID  string `json:"VulnerabilityID"`
			PkgName          string `json:"PkgName"`
			InstalledVersion string `json:"InstalledVersion"`
			FixedVersion     string `json:"FixedVersion"`
			Severity         string `json:"Severity"`
			Title            string `json:"Title"`
			PrimaryURL       string `json:"PrimaryURL"`
		} `json:"Vulnerabilities"`
	} `json:"Results"`
}

// ParseTrivyJSON parses the JSON output of `trivy image --format json` into
// vulnerabilities sorted with SortVulns. The same CVE found in several
// packages is kept once per package.
func ParseTrivyJSON(data []byte) ([]Vulnerability, error) {
	var tr TrivyResult
	if err := json.Unmarshal(data, &tr); err != nil {
		return nil, fmt.Errorf("parse trivy output: %w", err)
	}
	var out []Vulnerability
	seen := map[string]bool{}
	for _, r := range tr.Results {
		for _, v := range r.Vulnerabilities {
			key := v.VulnerabilityID + "|" + v.PkgName + "|" + v.InstalledVersion
			if v.VulnerabilityID == "" || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, Vulnerability{
				ID: v.VulnerabilityID, Package: v.PkgName, Installed: v.InstalledVersion, Fixed: v.FixedVersion,
				Severity: parseSeverity(v.Severity), Title: v.Title, URL: v.PrimaryURL,
			})
		}
	}
	SortVulns(out)
	return out, nil
}

// Trivy enablement modes (config security.trivy.enabled).
const (
	TrivyAuto     = "auto"
	TrivyEnabled  = "true"
	TrivyDisabled = "false"
)

// CLI defaults.
const (
	DefaultCacheTTL    = 24 * time.Hour
	DefaultScanTimeout = 5 * time.Minute
	DefaultConcurrency = 2
	// MaxConcurrency bounds parallel trivy processes: a scan is CPU, disk
	// and network heavy.
	MaxConcurrency = 2
	versionTimeout = 10 * time.Second
	maxStderr      = 512
)

// Errors of the CLI runner.
var (
	// ErrScannerDisabled is returned when the trivy integration is disabled
	// by configuration.
	ErrScannerDisabled = errors.New("trivy integration disabled by configuration")
	// ErrScannerNotFound is returned when the trivy binary is not in PATH.
	ErrScannerNotFound = errors.New("trivy not found in PATH")
)

// CLIOptions configures NewCLI. Zero values mean defaults.
type CLIOptions struct {
	// Enabled is TrivyAuto (default: use trivy when found), TrivyEnabled or
	// TrivyDisabled.
	Enabled string
	// Binary is an explicit path to trivy; "" looks "trivy" up in PATH.
	Binary string
	// CacheDir holds the cached results, one <digest>.json file per image
	// digest (required for the disk cache; "" disables it).
	CacheDir string
	// CacheTTL is how long a cached result is served (default 24h).
	CacheTTL time.Duration
	// Timeout bounds one scan (default 5m).
	Timeout time.Duration
	// Concurrency bounds parallel scans (default 2, at most MaxConcurrency).
	Concurrency int
	// Now is the clock (default time.Now).
	Now func() time.Time
}

// CLI runs the trivy CLI on demand and caches its results by image digest,
// in memory and on disk (files 0600 in a 0700 directory).
//
// Security: trivy is started with the default environment of the Vigie
// process and nothing else: no kubeconfig, token or registry credential is
// passed on its command line or added to its environment. Private
// registries work only through trivy's own credential discovery (docker
// config, cloud helpers), exactly as when the user runs trivy by hand.
// Image references come from the cluster; they are passed after the flags
// and validated so that they can never be read as an option. Safe for
// concurrent use.
type CLI struct {
	opts CLIOptions
	sem  chan struct{}

	lookOnce sync.Once
	path     string
	lookErr  error

	mu       sync.Mutex
	version  string
	mem      map[string]Report // by Image.Key()
	inflight map[string]*scanCall
}

type scanCall struct {
	done chan struct{}
	rep  Report
}

// NewCLI returns a runner; it does not look the binary up until needed.
func NewCLI(opts CLIOptions) *CLI {
	if opts.Enabled == "" {
		opts.Enabled = TrivyAuto
	}
	if opts.CacheTTL <= 0 {
		opts.CacheTTL = DefaultCacheTTL
	}
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultScanTimeout
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = DefaultConcurrency
	}
	opts.Concurrency = min(opts.Concurrency, MaxConcurrency)
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &CLI{
		opts: opts, sem: make(chan struct{}, opts.Concurrency),
		mem: map[string]Report{}, inflight: map[string]*scanCall{},
	}
}

// Path returns the trivy binary path, or why it cannot be used
// (ErrScannerDisabled, ErrScannerNotFound).
func (c *CLI) Path() (string, error) {
	if c.opts.Enabled == TrivyDisabled {
		return "", ErrScannerDisabled
	}
	c.lookOnce.Do(func() {
		bin := c.opts.Binary
		if bin == "" {
			bin = "trivy"
		}
		p, err := exec.LookPath(bin)
		if err != nil {
			c.lookErr = fmt.Errorf("%w: %w", ErrScannerNotFound, err)
			return
		}
		c.path = p
	})
	return c.path, c.lookErr
}

// Available reports whether trivy can be run.
func (c *CLI) Available() bool {
	_, err := c.Path()
	return err == nil
}

// Version returns the version probed by ProbeVersion, "" until then.
func (c *CLI) Version() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.version
}

// Describe returns "trivy <version>", "trivy" while the version is unknown,
// or "" when trivy cannot be run.
func (c *CLI) Describe() string {
	if !c.Available() {
		return ""
	}
	if v := c.Version(); v != "" {
		return "trivy " + v
	}
	return "trivy"
}

// ProbeVersion runs `trivy --version` once and remembers the version.
func (c *CLI) ProbeVersion(ctx context.Context) (string, error) {
	if v := c.Version(); v != "" {
		return v, nil
	}
	path, err := c.Path()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, versionTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version") //nolint:gosec // fixed arguments, binary from PATH
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("trivy --version: %w", err)
	}
	v := parseVersion(string(out))
	if v == "" {
		return "", fmt.Errorf("trivy --version: unexpected output %q", firstLine(string(out)))
	}
	c.mu.Lock()
	c.version = v
	c.mu.Unlock()
	return v, nil
}

// parseVersion reads "Version: 0.58.1" (or "trivy version 0.58.1").
func parseVersion(out string) string {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "Version:"); ok {
			return strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(line, "trivy version "); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}

// Peek returns the in-memory result for img (fresh only); it never touches
// the disk or runs anything.
func (c *CLI) Peek(img Image) (Report, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.mem[img.Key()]
	if !ok || !c.fresh(r) {
		return Report{}, false
	}
	return withContainer(r, img), true
}

// Cached returns a fresh result for img from memory or from the disk cache
// (digest-keyed); it never runs trivy.
func (c *CLI) Cached(img Image) (Report, bool) {
	if r, ok := c.Peek(img); ok {
		return r, true
	}
	if img.Digest == "" {
		return Report{}, false
	}
	r, ok := c.readDisk(img.Digest)
	if !ok || !c.fresh(r) {
		return Report{}, false
	}
	c.mu.Lock()
	c.mem[img.Key()] = r
	c.mu.Unlock()
	return withContainer(r, img), true
}

// Scan returns the result for img: a fresh cached one, or a new scan (bounded
// concurrency, one scan per image at a time, timeout). A failed scan gives a
// Report with Err set (failures are not cached on disk) and an error.
func (c *CLI) Scan(ctx context.Context, img Image) (Report, error) {
	if r, ok := c.Cached(img); ok {
		return r, nil
	}
	path, err := c.Path()
	if err != nil {
		return failed(img, c.opts.Now(), err), err
	}
	key := img.Key()
	c.mu.Lock()
	if call, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			return withContainer(call.rep, img), errorOf(call.rep)
		case <-ctx.Done():
			return failed(img, c.opts.Now(), ctx.Err()), fmt.Errorf("scan %s: %w", img.Target(), ctx.Err())
		}
	}
	call := &scanCall{done: make(chan struct{})}
	c.inflight[key] = call
	c.mu.Unlock()

	rep := c.run(ctx, path, img)
	c.mu.Lock()
	delete(c.inflight, key)
	if rep.Err == "" {
		c.mem[key] = rep
	}
	c.mu.Unlock()
	call.rep = rep
	close(call.done)
	if rep.Err == "" && img.Digest != "" {
		c.writeDisk(img.Digest, rep)
	}
	return rep, errorOf(rep)
}

func errorOf(r Report) error {
	if r.Err == "" {
		return nil
	}
	return errors.New(r.Err)
}

func failed(img Image, now time.Time, err error) Report {
	return Report{
		Image: img.Image, Digest: img.Digest, Container: img.Container, Source: SourceCLI,
		Scanned: now, Err: err.Error(),
	}
}

func withContainer(r Report, img Image) Report {
	r.Container, r.Image = img.Container, img.Image
	if img.Digest != "" {
		r.Digest = img.Digest
	}
	return r
}

func (c *CLI) fresh(r Report) bool {
	return c.opts.Now().Sub(r.Scanned) < c.opts.CacheTTL
}

// run executes one scan, waiting for a concurrency slot.
func (c *CLI) run(ctx context.Context, path string, img Image) Report {
	target := img.Target()
	if err := validTarget(target); err != nil {
		return failed(img, c.opts.Now(), err)
	}
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-ctx.Done():
		return failed(img, c.opts.Now(), fmt.Errorf("scan %s: %w", target, ctx.Err()))
	}
	ctx, cancel := context.WithTimeout(ctx, c.opts.Timeout)
	defer cancel()
	args := []string{"image", "--format", "json", "--quiet", "--scanners", "vuln", "--", target}
	cmd := exec.CommandContext(ctx, path, args...) //nolint:gosec // binary from PATH/config, validated image reference after "--"
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	now := c.opts.Now()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > maxStderr {
			msg = msg[len(msg)-maxStderr:]
		}
		if ctx.Err() != nil {
			err = fmt.Errorf("scan %s: %w", target, ctx.Err())
		} else if msg != "" {
			err = fmt.Errorf("scan %s: %w: %s", target, err, msg)
		} else {
			err = fmt.Errorf("scan %s: %w", target, err)
		}
		return failed(img, now, err)
	}
	vulns, err := ParseTrivyJSON(stdout.Bytes())
	if err != nil {
		return failed(img, now, fmt.Errorf("scan %s: %w", target, err))
	}
	return Report{
		Image: img.Image, Digest: img.Digest, Container: img.Container, Source: SourceCLI,
		Scanned: now, Counts: CountVulns(vulns), Vulns: vulns,
	}
}

// validTarget rejects image references that could be read as an option or
// contain characters no image reference has.
func validTarget(s string) error {
	if s == "" || strings.HasPrefix(s, "-") || len(s) > 512 {
		return fmt.Errorf("invalid image reference %q", s)
	}
	for _, r := range s {
		ok := r == '.' || r == '/' || r == ':' || r == '@' || r == '-' || r == '_' ||
			(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !ok {
			return fmt.Errorf("invalid image reference %q", s)
		}
	}
	return nil
}

// cachedReport is the on-disk format of a cached scan.
type cachedReport struct {
	Version int             `json:"version"`
	Image   string          `json:"image"`
	Digest  string          `json:"digest"`
	Scanned time.Time       `json:"scanned"`
	Vulns   []Vulnerability `json:"vulnerabilities"`
}

const cacheFormat = 1

// cacheFile returns the cache file of a digest: <dir>/<alg>-<hex>.json
// (the colon is replaced, it is not portable in file names).
func (c *CLI) cacheFile(digest string) (string, bool) {
	if c.opts.CacheDir == "" || !validDigest(digest) {
		return "", false
	}
	return filepath.Join(c.opts.CacheDir, strings.Replace(digest, ":", "-", 1)+".json"), true
}

func (c *CLI) readDisk(digest string) (Report, bool) {
	path, ok := c.cacheFile(digest)
	if !ok {
		return Report{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Report{}, false
	}
	var cr cachedReport
	if err := json.Unmarshal(data, &cr); err != nil || cr.Version != cacheFormat || cr.Digest != digest {
		return Report{}, false
	}
	SortVulns(cr.Vulns)
	return Report{
		Image: cr.Image, Digest: cr.Digest, Source: SourceCLI, Scanned: cr.Scanned,
		Counts: CountVulns(cr.Vulns), Vulns: cr.Vulns,
	}, true
}

// writeDisk stores a result atomically (temp file + rename), 0600 in a 0700
// directory. Failures only cost a future rescan.
func (c *CLI) writeDisk(digest string, r Report) {
	path, ok := c.cacheFile(digest)
	if !ok {
		return
	}
	data, err := json.Marshal(cachedReport{Version: cacheFormat, Image: r.Image, Digest: digest, Scanned: r.Scanned, Vulns: r.Vulns})
	if err != nil {
		return
	}
	if err := os.MkdirAll(c.opts.CacheDir, 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(c.opts.CacheDir, ".scan-*.tmp")
	if err != nil {
		return
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return
	}
	if err := tmp.Close(); err != nil {
		return
	}
	_ = os.Rename(tmp.Name(), path)
}
