package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/theo-mrn/vigie/internal/core/plugin/install"
	"github.com/theo-mrn/vigie/internal/version"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
)

// Errors returned by the store.
var (
	ErrNotInstalled     = errors.New("plugin not installed")
	ErrAlreadyInstalled = errors.New("plugin already installed")
	ErrConsentDenied    = errors.New("installation cancelled: consent not given")
	ErrUnsigned         = errors.New("unsigned plugin refused (plugins.requireSigned is true)")
	ErrSignature        = errors.New("invalid signature: plugin refused")
	ErrLockBusy         = errors.New("another Vigie process is changing the plugins")
)

// Fetcher fetches and stages packages (install.Fetcher; replaceable in
// tests).
type Fetcher interface {
	Fetch(ctx context.Context, req install.Request) (*install.Package, error)
}

// Options configures Open. Zero values select the defaults.
type Options struct {
	// DataDir is the plugins directory (default DefaultDataDir()).
	DataDir string
	// LockPath is plugins.lock (default DefaultLockPath()).
	LockPath string
	// VigieVersion is checked against manifests' "vigie" constraints
	// (default version.Version).
	VigieVersion string
	// GOOS and GOARCH select entrypoints (default: runtime's).
	GOOS, GOARCH string
	// RequireSigned refuses unsigned plugins for every install and update
	// (config plugins.requireSigned); InstallOptions.RequireSigned adds to it.
	RequireSigned bool
	// Fetcher fetches packages (default: install.NewFetcher).
	Fetcher Fetcher
	// FetcherOptions configures the default Fetcher.
	FetcherOptions install.Options
	// Now is the clock (default time.Now).
	Now func() time.Time
	// LockTimeout bounds the wait for another Vigie process holding the
	// lock (default 10s).
	LockTimeout time.Duration
	// Logger receives warnings (default slog.Default()).
	Logger *slog.Logger
}

type fsStore struct {
	root          string
	lockPath      string
	flockPath     string
	vigie         string
	goos, goarch  string
	requireSigned bool
	fetcher       Fetcher
	now           func() time.Time
	lockTimeout   time.Duration
	log           *slog.Logger

	mu sync.Mutex // serializes mutations within the process
}

// Open returns the Store rooted at o.DataDir. It creates the directory
// (0700) but reads nothing yet: a broken plugins.lock is reported by the
// methods, so `vigie plugin` can still explain it.
func Open(o Options) (Store, error) {
	s := &fsStore{
		root:          o.DataDir,
		lockPath:      o.LockPath,
		vigie:         o.VigieVersion,
		goos:          o.GOOS,
		goarch:        o.GOARCH,
		requireSigned: o.RequireSigned,
		fetcher:       o.Fetcher,
		now:           o.Now,
		lockTimeout:   o.LockTimeout,
		log:           o.Logger,
	}
	if s.root == "" {
		s.root = DefaultDataDir()
	}
	if s.lockPath == "" {
		s.lockPath = DefaultLockPath()
	}
	var err error
	if s.root, err = filepath.Abs(s.root); err != nil {
		return nil, err
	}
	if s.lockPath, err = filepath.Abs(s.lockPath); err != nil {
		return nil, err
	}
	s.flockPath = filepath.Join(filepath.Dir(s.lockPath), ".plugins.lock.flock")
	if s.vigie == "" {
		s.vigie = version.Version
	}
	if s.goos == "" {
		s.goos = runtime.GOOS
	}
	if s.goarch == "" {
		s.goarch = runtime.GOARCH
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.lockTimeout <= 0 {
		s.lockTimeout = 10 * time.Second
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.fetcher == nil {
		fo := o.FetcherOptions
		if fo.GOOS == "" {
			fo.GOOS, fo.GOARCH = s.goos, s.goarch
		}
		s.fetcher = install.NewFetcher(fo)
	}
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return nil, fmt.Errorf("plugins directory: %w", err)
	}
	return s, nil
}

func (s *fsStore) Root() string { return s.root }

// LockPath returns the path of plugins.lock.
func (s *fsStore) LockPath() string { return s.lockPath }

func (s *fsStore) StateDir(name string) string { return filepath.Join(s.root, name, "state") }

func (s *fsStore) Lock() (Lock, error) { return readLock(s.lockPath) }

// flock takes the inter-process lock, waiting up to lockTimeout.
func (s *fsStore) flock() (release func(), err error) {
	if err := os.MkdirAll(filepath.Dir(s.flockPath), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(s.flockPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(s.lockTimeout)
	for {
		ok, err := tryLock(f)
		if err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("lock %s: %w", s.flockPath, err)
		}
		if ok {
			return func() { _ = unlock(f); _ = f.Close() }, nil
		}
		if time.Now().After(deadline) {
			_ = f.Close()
			return nil, fmt.Errorf("%w (lock %s held for more than %s)", ErrLockBusy, s.flockPath, s.lockTimeout)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// mutate runs fn under both locks with a freshly read lock file and writes
// it back when fn reports a change.
func (s *fsStore) mutate(fn func(l *Lock) (changed bool, err error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	release, err := s.flock()
	if err != nil {
		return err
	}
	defer release()
	l, err := readLock(s.lockPath)
	if err != nil {
		return err
	}
	changed, err := fn(&l)
	if err != nil || !changed {
		return err
	}
	return s.writeLock(l)
}

func (s *fsStore) writeLock(l Lock) error {
	data, err := marshalLock(l)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(s.lockPath, data); err != nil {
		return fmt.Errorf("write %s: %w", s.lockPath, err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Discovery and status

func (s *fsStore) Installed() ([]Installed, error) {
	l, err := readLock(s.lockPath)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for n := range l.Plugins {
		names[n] = true
	}
	entries, err := os.ReadDir(s.root)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() && ValidName(e.Name()) && s.hasVersions(e.Name()) {
			names[e.Name()] = true
		}
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	slices.Sort(sorted)
	out := make([]Installed, 0, len(sorted))
	for _, n := range sorted {
		e, has := l.Plugins[n]
		out = append(out, s.inspect(n, e, has))
	}
	return out, nil
}

func (s *fsStore) Get(name string) (Installed, error) {
	if !ValidName(name) {
		return Installed{}, fmt.Errorf("invalid plugin name %q", name)
	}
	l, err := readLock(s.lockPath)
	if err != nil {
		return Installed{}, err
	}
	e, has := l.Plugins[name]
	if !has && !s.hasVersions(name) {
		return Installed{}, fmt.Errorf("%w: %s", ErrNotInstalled, name)
	}
	return s.inspect(name, e, has), nil
}

// hasVersions reports whether <root>/<name> holds at least one version.
func (s *fsStore) hasVersions(name string) bool {
	return len(s.versions(name)) > 0
}

// versions lists the version directories of a plugin, highest first.
func (s *fsStore) versions(name string) []manifest.Version {
	entries, err := os.ReadDir(filepath.Join(s.root, name))
	if err != nil {
		return nil
	}
	var vs []manifest.Version
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), "v") {
			continue
		}
		if v, err := manifest.ParseVersion(e.Name()); err == nil && v.String() == e.Name() {
			vs = append(vs, v)
		}
	}
	slices.SortFunc(vs, func(a, b manifest.Version) int { return b.Compare(a) })
	return vs
}

// pluginDir returns the directory of the plugin's current files: the
// linked directory of a --dev install, the locked version, or else the
// highest installed version. "" when none exists.
func (s *fsStore) pluginDir(name string, e LockEntry, has bool) string {
	if has && e.Dev {
		if p, ok := strings.CutPrefix(e.Source, "dir:"); ok && filepath.IsAbs(p) {
			if fi, err := os.Stat(p); err == nil && fi.IsDir() {
				return p
			}
		}
		return ""
	}
	if has && e.Version != "" {
		d := filepath.Join(s.root, name, e.Version)
		if fi, err := os.Stat(d); err == nil && fi.IsDir() {
			return d
		}
	}
	if vs := s.versions(name); len(vs) > 0 {
		return filepath.Join(s.root, name, vs[0].String())
	}
	return ""
}

// compatible applies the "vigie" constraint with the ADR 0007 rule: a dev
// or pre-release build of Vigie satisfies every constraint (with a log
// warning); a released version is compared strictly.
func (s *fsStore) compatible(m *manifest.Manifest) (bool, string) {
	if strings.TrimSpace(m.Vigie) == "" {
		return true, ""
	}
	v, err := manifest.ParseVersion(s.vigie)
	if err != nil || len(v.Pre) > 0 {
		s.log.Warn("plugin compatibility not enforced on a development build", "plugin", m.Name, "requires", m.Vigie, "vigie", s.vigie)
		return true, ""
	}
	ok, err := m.CheckVigie(s.vigie)
	if err != nil {
		return false, fmt.Sprintf("invalid vigie constraint %q: %v", m.Vigie, err)
	}
	if !ok {
		return false, fmt.Sprintf("requires Vigie %s, this is %s", m.Vigie, s.vigie)
	}
	return true, ""
}

// entrypointError distinguishes a missing binary from an invalid manifest.
type entrypointError struct {
	missing bool
	msg     string
}

func (e *entrypointError) Error() string { return e.msg }

// entrypoint resolves the manifest's entrypoint for this platform inside
// dir. It returns "" without error for a command runtime naming a program
// looked up in PATH.
func (s *fsStore) entrypoint(m *manifest.Manifest, dir string) (string, error) {
	rel, ok := m.Entrypoint(s.goos, s.goarch)
	if !ok {
		return "", &entrypointError{missing: true, msg: fmt.Sprintf("no entrypoint for %s/%s", s.goos, s.goarch)}
	}
	if m.Runtime.Type == manifest.RuntimeCommand && !strings.ContainsAny(rel, `/\`) {
		return "", nil
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", &entrypointError{msg: fmt.Sprintf("entrypoint %q is outside the plugin directory", rel)}
	}
	p := filepath.Join(dir, clean)
	fi, err := os.Lstat(p)
	if err != nil && s.goos == "windows" && filepath.Ext(p) == "" {
		// Windows executables carry .exe; manifests usually name ./bin/x.
		if fi2, err2 := os.Lstat(p + ".exe"); err2 == nil {
			p, fi, err = p+".exe", fi2, nil
		}
	}
	if err != nil {
		return "", &entrypointError{missing: true, msg: fmt.Sprintf("entrypoint %s not found for %s/%s (not built?)", rel, s.goos, s.goarch)}
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		// Allowed only inside the plugin directory (dev builds).
		resolved, err := filepath.EvalSymlinks(p)
		rootReal, rerr := filepath.EvalSymlinks(dir)
		if err != nil || rerr != nil {
			return "", &entrypointError{missing: true, msg: fmt.Sprintf("entrypoint %s: broken link", rel)}
		}
		if r, err := filepath.Rel(rootReal, resolved); err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			return "", &entrypointError{msg: fmt.Sprintf("entrypoint %s links outside the plugin directory", rel)}
		}
		if fi, err = os.Stat(p); err != nil {
			return "", &entrypointError{missing: true, msg: err.Error()}
		}
	}
	if !fi.Mode().IsRegular() {
		return "", &entrypointError{missing: true, msg: fmt.Sprintf("entrypoint %s is not a regular file", rel)}
	}
	if m.Runtime.Type != manifest.RuntimeWASM && runtime.GOOS != "windows" && fi.Mode().Perm()&0o100 == 0 {
		return "", &entrypointError{missing: true, msg: fmt.Sprintf("entrypoint %s is not executable", rel)}
	}
	return p, nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// hashes returns the SHA-256 of the manifest and of the entrypoint ("" when
// the entrypoint is a PATH command).
func hashes(manifestPath, entrypoint string) (manifestSum, binarySum string, err error) {
	if manifestSum, err = fileSHA256(manifestPath); err != nil {
		return "", "", err
	}
	if entrypoint != "" {
		if binarySum, err = fileSHA256(entrypoint); err != nil {
			return "", "", err
		}
	}
	return manifestSum, binarySum, nil
}

// inspect computes the status of one plugin (see Status).
func (s *fsStore) inspect(name string, e LockEntry, has bool) Installed {
	inst := Installed{Name: name, Lock: e}
	invalid := func(format string, args ...any) Installed {
		inst.Status = StatusInvalid
		inst.Detail = fmt.Sprintf(format, args...)
		return inst
	}
	dir := s.pluginDir(name, e, has)
	if dir == "" {
		if has && e.Dev {
			return invalid("development directory %s is gone: run `vigie plugin remove %s`", strings.TrimPrefix(e.Source, "dir:"), name)
		}
		if has {
			return invalid("listed in plugins.lock but not installed here: run `vigie plugin install %s`", e.Source)
		}
		return invalid("no installed version")
	}
	inst.Dir = dir
	m, err := manifest.Load(filepath.Join(dir, manifest.FileName))
	if err != nil {
		return invalid("%v", err)
	}
	inst.Manifest = m
	if m.Name != name {
		return invalid("manifest name %q does not match the directory %q", m.Name, name)
	}
	if ok, why := s.compatible(m); !ok {
		return invalid("%s", why)
	}
	ep, err := s.entrypoint(m, dir)
	if err != nil {
		var ee *entrypointError
		if errors.As(err, &ee) && ee.missing {
			inst.Status = StatusMissingBinary
			inst.Detail = err.Error()
			return inst
		}
		return invalid("%v", err)
	}
	inst.Entrypoint = ep
	mSum, bSum, err := hashes(filepath.Join(dir, manifest.FileName), ep)
	if err != nil {
		return invalid("hash: %v", err)
	}
	granted := has && e.ManifestSHA256 != ""
	if granted {
		inst.NewPerms = missing(m.Permissions, e.Granted)
	} else {
		inst.NewPerms = canonicalPerms(m.Permissions)
	}
	switch {
	case !granted:
		inst.Status = StatusNeedsGrant
		inst.Detail = fmt.Sprintf("permissions never granted: run `vigie plugin grant %s`", name)
	case !e.Dev && e.Version != m.Version:
		inst.Status = StatusHashMismatch
		inst.Detail = fmt.Sprintf("version changed from %s to %s without `vigie plugin update`: disabled until `vigie plugin grant %s`", e.Version, m.Version, name)
	case !e.Dev && (mSum != e.ManifestSHA256 || bSum != e.BinarySHA256):
		var changed []string
		if mSum != e.ManifestSHA256 {
			changed = append(changed, "manifest")
		}
		if bSum != e.BinarySHA256 {
			changed = append(changed, "binary")
		}
		inst.Status = StatusHashMismatch
		inst.Detail = fmt.Sprintf("%s changed since you granted it (hash mismatch, not an update): disabled until `vigie plugin grant %s` — reinstall if you did not change it",
			strings.Join(changed, " and "), name)
	case len(inst.NewPerms) > 0:
		inst.Status = StatusNeedsGrant
		inst.Detail = fmt.Sprintf("asks for %d new permission(s): %s — run `vigie plugin grant %s`", len(inst.NewPerms), strings.Join(inst.NewPerms, ", "), name)
	default:
		inst.Status = StatusOK
		if e.Dev {
			inst.Detail = "development mode: linked to " + dir + " (files reloaded, hashes not enforced)"
		}
	}
	return inst
}

// ---------------------------------------------------------------------------
// Consent bookkeeping

func (s *fsStore) Grant(name string) error {
	if !ValidName(name) {
		return fmt.Errorf("invalid plugin name %q", name)
	}
	return s.mutate(func(l *Lock) (bool, error) {
		e, has := l.Plugins[name]
		if !has && !s.hasVersions(name) {
			return false, fmt.Errorf("%w: %s", ErrNotInstalled, name)
		}
		inst := s.inspect(name, e, has)
		if inst.Status == StatusInvalid || inst.Status == StatusMissingBinary {
			return false, fmt.Errorf("cannot grant %s: %s", name, inst.Detail)
		}
		mSum, bSum, err := hashes(filepath.Join(inst.Dir, manifest.FileName), inst.Entrypoint)
		if err != nil {
			return false, err
		}
		if !has {
			e = LockEntry{Source: "dir:" + inst.Dir, Enabled: true, InstalledAt: s.now()}
		}
		if !e.Dev && e.ManifestSHA256 != "" && (mSum != e.ManifestSHA256 || bSum != e.BinarySHA256 || e.Version != inst.Manifest.Version) {
			// The files are not the ones that were verified: the signature
			// no longer applies to them.
			e.Signed, e.SignedBy, e.ReleaseSHA256 = false, "", ""
		}
		e.Version = inst.Manifest.Version
		e.ManifestSHA256, e.BinarySHA256, e.Platform = mSum, bSum, s.platform(inst.Manifest)
		e.Granted = canonicalPerms(inst.Manifest.Permissions)
		l.Plugins[name] = e
		return true, nil
	})
}

func (s *fsStore) SetEnabled(name string, enabled bool) error {
	if !ValidName(name) {
		return fmt.Errorf("invalid plugin name %q", name)
	}
	return s.mutate(func(l *Lock) (bool, error) {
		e, has := l.Plugins[name]
		if !has {
			if s.hasVersions(name) {
				return false, fmt.Errorf("%s was never granted: run `vigie plugin grant %s`", name, name)
			}
			return false, fmt.Errorf("%w: %s", ErrNotInstalled, name)
		}
		if e.Enabled == enabled {
			return false, nil
		}
		e.Enabled = enabled
		l.Plugins[name] = e
		return true, nil
	})
}

func (s *fsStore) Remove(name string) error {
	if !ValidName(name) {
		return fmt.Errorf("invalid plugin name %q", name)
	}
	return s.mutate(func(l *Lock) (bool, error) {
		_, has := l.Plugins[name]
		dir := filepath.Join(s.root, name)
		_, statErr := os.Lstat(dir)
		if !has && statErr != nil {
			return false, fmt.Errorf("%w: %s", ErrNotInstalled, name)
		}
		// Files of a --dev install are the developer's: only Vigie's own
		// directory (state) is removed.
		if statErr == nil {
			if err := os.RemoveAll(dir); err != nil {
				return false, fmt.Errorf("remove %s: %w", dir, err)
			}
		}
		delete(l.Plugins, name)
		return has, nil
	})
}

// ---------------------------------------------------------------------------
// Install and update

// platform is the os/arch the entrypoint of m is for ("" for a WebAssembly
// module).
func (s *fsStore) platform(m *manifest.Manifest) string {
	if m.Runtime.Type == manifest.RuntimeWASM {
		return ""
	}
	return s.goos + "/" + s.goarch
}

// signerOf returns the Signer to ask for so that src is signed by the
// repository that signed identity ("" when it is the default one).
func signerOf(src install.Source, identity string) string {
	o, r, ok := install.RepoFromIdentity(identity)
	if !ok {
		return ""
	}
	if so, sr, derived := src.GitHubRepo(); derived && strings.EqualFold(so+"/"+sr, o+"/"+r) {
		return ""
	}
	return "github.com/" + o + "/" + r
}

func toVerification(v install.Verification) Verification {
	return Verification{Signed: v.Signed, Identity: v.Identity, Issuer: v.Issuer, Err: v.Err}
}

// checkPackage validates a staged package before consent: name, Vigie
// compatibility, an entrypoint for this platform (made executable: zip
// archives lose modes).
func (s *fsStore) checkPackage(pkg *install.Package) (string, error) {
	m := pkg.Manifest
	if !ValidName(m.Name) {
		return "", fmt.Errorf("invalid plugin name %q", m.Name)
	}
	if ok, why := s.compatible(m); !ok {
		return "", fmt.Errorf("%s %s: %s", m.Name, m.Version, why)
	}
	if !pkg.Dev {
		if rel, ok := m.Entrypoint(s.goos, s.goarch); ok && m.Runtime.Type != manifest.RuntimeWASM && strings.ContainsAny(rel, `/\`) {
			clean := filepath.Clean(filepath.FromSlash(rel))
			if !filepath.IsAbs(clean) && !strings.HasPrefix(clean, "..") {
				p := filepath.Join(pkg.Dir, clean)
				if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() {
					_ = os.Chmod(p, 0o700) //nolint:gosec // owner-only executable
				}
			}
		}
	}
	ep, err := s.entrypoint(m, pkg.Dir)
	if err != nil {
		return "", fmt.Errorf("%s %s: %w", m.Name, m.Version, err)
	}
	return ep, nil
}

func (s *fsStore) stagingDir() (string, func(), error) {
	d, err := os.MkdirTemp(s.root, ".staging-")
	if err != nil {
		return "", nil, err
	}
	return d, func() { _ = os.RemoveAll(d) }, nil
}

func (s *fsStore) Install(ctx context.Context, opts InstallOptions) (Installed, error) {
	if opts.Consent == nil {
		return Installed{}, errors.New("install: a consent function is required")
	}
	src, err := install.ParseSource(opts.Source)
	if err != nil {
		return Installed{}, err
	}
	requireSigned := opts.RequireSigned || s.requireSigned
	req := install.Request{Source: src, Dev: opts.Dev, Signer: opts.Signer}
	if opts.Pin != nil && opts.Pin.Signed {
		req.Signer = signerOf(src, opts.Pin.SignedBy)
	}
	if !opts.Dev {
		dir, cleanup, err := s.stagingDir()
		if err != nil {
			return Installed{}, err
		}
		defer cleanup()
		req.StagingDir = dir
	}
	pkg, err := s.fetcher.Fetch(ctx, req)
	if err != nil {
		return Installed{}, err
	}
	if pkg.Verification.Err != nil {
		return Installed{}, fmt.Errorf("%w: %w", ErrSignature, pkg.Verification.Err)
	}
	v := toVerification(pkg.Verification)
	m := pkg.Manifest
	ep, err := s.checkPackage(pkg)
	if err != nil {
		return Installed{}, err
	}
	if !v.Signed && requireSigned {
		return Installed{}, fmt.Errorf("%w: %s %s", ErrUnsigned, m.Name, m.Version)
	}
	mSum, bSum, err := hashes(pkg.ManifestPath, ep)
	if err != nil {
		return Installed{}, err
	}
	name := m.Name
	entry := LockEntry{
		Version:        m.Version,
		Source:         pkg.Source.String(),
		ManifestSHA256: mSum,
		BinarySHA256:   bSum,
		Platform:       s.platform(m),
		ReleaseSHA256:  strings.TrimPrefix(pkg.Digest, "sha256:"),
		Granted:        canonicalPerms(m.Permissions),
		Enabled:        opts.Pin == nil || opts.Pin.Enabled,
		Signed:         v.Signed,
		SignedBy:       v.Identity,
		Dev:            pkg.Dev,
	}
	if opts.Pin != nil {
		if err := checkPinned(name, *opts.Pin, entry); err != nil {
			return Installed{}, err
		}
	}
	l, err := readLock(s.lockPath)
	if err != nil {
		return Installed{}, err
	}
	cur, replacing, err := s.checkReplace(l, name, opts.Replace)
	if err != nil {
		return Installed{}, err
	}
	if !replacing {
		if err := checkPin(l, entry, name); err != nil {
			return Installed{}, err
		}
	} else if cur.Signed && !v.Signed {
		return Installed{}, fmt.Errorf("%w: %s %s was signed by %s but %s %s is not signed", ErrSignature, name, cur.Version, cur.SignedBy, name, m.Version)
	}
	ok, err := opts.Consent(m, v)
	if err != nil {
		return Installed{}, err
	}
	if !ok {
		return Installed{}, ErrConsentDenied
	}

	err = s.mutate(func(l *Lock) (bool, error) {
		now, still, err := s.checkReplace(*l, name, opts.Replace)
		if err != nil {
			return false, err
		}
		if still != replacing || now.Version != cur.Version || now.ManifestSHA256 != cur.ManifestSHA256 {
			return false, fmt.Errorf("%s changed during the installation: retry", name)
		}
		if err := os.MkdirAll(s.StateDir(name), 0o700); err != nil {
			return false, err
		}
		entry.InstalledAt = s.now()
		if replacing {
			entry.Enabled = now.Enabled
		}
		if !pkg.Dev {
			dest := filepath.Join(s.root, name, m.Version)
			sw, err := s.swap(pkg.Dir, dest)
			if err != nil {
				return false, err
			}
			// Re-hash what is now in place.
			ms, bs, err := hashes(filepath.Join(dest, manifest.FileName), relocate(ep, pkg.Dir, dest))
			if err == nil && (ms != mSum || bs != bSum) {
				err = errors.New("install: files changed between consent and installation")
			}
			if err != nil {
				sw.undo()
				return false, err
			}
			sw.done()
			if replacing && now.Version != m.Version {
				_ = os.RemoveAll(filepath.Join(s.root, name, now.Version))
			}
		}
		l.Plugins[name] = entry
		return true, nil
	})
	if err != nil {
		return Installed{}, err
	}
	return s.Get(name)
}

// swapped is a directory moved into place over a previous one.
type swapped struct{ dest, trash string }

// swap moves dir to dest, keeping what was there until done.
func (s *fsStore) swap(dir, dest string) (swapped, error) {
	sw := swapped{dest: dest}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return sw, err
	}
	if _, err := os.Lstat(dest); err == nil {
		sw.trash = dest + ".old-" + fmt.Sprint(s.now().UnixNano())
		if err := os.Rename(dest, sw.trash); err != nil {
			return sw, err
		}
	}
	if err := os.Rename(dir, dest); err != nil {
		if sw.trash != "" {
			_ = os.Rename(sw.trash, dest)
		}
		return sw, fmt.Errorf("install %s: %w", dest, err)
	}
	return sw, nil
}

func (w swapped) undo() {
	_ = os.RemoveAll(w.dest)
	if w.trash != "" {
		_ = os.Rename(w.trash, w.dest)
	}
}

func (w swapped) done() {
	if w.trash != "" {
		_ = os.RemoveAll(w.trash)
	}
}

// relocate maps a path under from to the same path under to.
func relocate(p, from, to string) string {
	if p == "" {
		return ""
	}
	rel, err := filepath.Rel(from, p)
	if err != nil {
		return p
	}
	return filepath.Join(to, rel)
}

// checkReplace refuses to install over files already present, unless
// replace is set; it returns the entry being replaced. A lock entry without
// files (a plugins.lock shared by a team) is not an install.
func (s *fsStore) checkReplace(l Lock, name string, replace bool) (cur LockEntry, replacing bool, err error) {
	e, has := l.Plugins[name]
	if s.pluginDir(name, e, has) == "" {
		return LockEntry{}, false, nil
	}
	if !replace {
		return LockEntry{}, false, fmt.Errorf("%w: %s (use `vigie plugin update %s`, or remove it first)", ErrAlreadyInstalled, name, name)
	}
	if e.Dev {
		return LockEntry{}, false, fmt.Errorf("%w: %s is linked in development mode (`vigie plugin remove %s` first)", ErrAlreadyInstalled, name, name)
	}
	return e, true, nil
}

// checkPin compares a package with the entry the user's plugins.lock holds
// for the same version of a plugin that is not installed here.
func checkPin(l Lock, got LockEntry, name string) error {
	e, has := l.Plugins[name]
	if !has || e.Dev || e.Version != got.Version || e.ManifestSHA256 == "" {
		return nil
	}
	if err := e.Check(got); err != nil {
		return fmt.Errorf("%s %s does not match the hashes pinned in plugins.lock: %w: refusing; "+
			"if the new files are legitimate, remove the entry with `vigie plugin remove %s` first", name, got.Version, err, name)
	}
	return nil
}

// checkPinned compares a package with InstallOptions.Pin.
func checkPinned(name string, pin, got LockEntry) error {
	if err := pin.Check(got); err != nil {
		return fmt.Errorf("%s does not match the shared plugins.lock: %w: refusing", name, err)
	}
	if pin.Signed && !got.Signed {
		return fmt.Errorf("%w: the shared plugins.lock says %s %s is signed by %s, but it is not signed", ErrSignature, name, pin.Version, pin.SignedBy)
	}
	return nil
}

func short(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

func (s *fsStore) Update(ctx context.Context, name, ver string, consent func(*manifest.Manifest, Verification) (bool, error)) (Installed, error) {
	if !ValidName(name) {
		return Installed{}, fmt.Errorf("invalid plugin name %q", name)
	}
	l, err := readLock(s.lockPath)
	if err != nil {
		return Installed{}, err
	}
	cur, has := l.Plugins[name]
	if !has {
		return Installed{}, fmt.Errorf("%w: %s", ErrNotInstalled, name)
	}
	if cur.Dev {
		return Installed{}, fmt.Errorf("%s is linked in development mode: changes are picked up from %s, nothing to update", name, strings.TrimPrefix(cur.Source, "dir:"))
	}
	src, err := install.ParseSource(cur.Source)
	if err != nil {
		return Installed{}, fmt.Errorf("%s: source %q in plugins.lock: %w", name, cur.Source, err)
	}
	src = src.AtVersion(ver)
	req := install.Request{Source: src}
	if cur.Signed {
		// The update must be signed by the same repository.
		req.Signer = signerOf(src, cur.SignedBy)
	}
	dir, cleanup, err := s.stagingDir()
	if err != nil {
		return Installed{}, err
	}
	defer cleanup()
	req.StagingDir = dir
	pkg, err := s.fetcher.Fetch(ctx, req)
	if err != nil {
		return Installed{}, err
	}
	if pkg.Verification.Err != nil {
		return Installed{}, fmt.Errorf("%w: %w", ErrSignature, pkg.Verification.Err)
	}
	v := toVerification(pkg.Verification)
	m := pkg.Manifest
	if m.Name != name {
		return Installed{}, fmt.Errorf("%s now contains plugin %q, not %q: refusing", src, m.Name, name)
	}
	ep, err := s.checkPackage(pkg)
	if err != nil {
		return Installed{}, err
	}
	if cur.Signed && !v.Signed {
		return Installed{}, fmt.Errorf("%w: %s %s was signed by %s but %s %s is not signed", ErrSignature, name, cur.Version, cur.SignedBy, name, m.Version)
	}
	if !v.Signed && s.requireSigned {
		return Installed{}, fmt.Errorf("%w: %s %s", ErrUnsigned, name, m.Version)
	}
	mSum, bSum, err := hashes(pkg.ManifestPath, ep)
	if err != nil {
		return Installed{}, err
	}
	newV, _ := manifest.ParseVersion(m.Version)
	curV, _ := manifest.ParseVersion(cur.Version)
	if m.Version == cur.Version {
		if mSum == cur.ManifestSHA256 && bSum == cur.BinarySHA256 {
			return s.Get(name) // up to date
		}
		if src.Kind != install.KindDir {
			return Installed{}, fmt.Errorf("%s %s was re-published with different content (hashes differ from plugins.lock): refusing; ask the author to publish a new version", name, m.Version)
		}
	}
	if ver == "" && newV.Compare(curV) < 0 {
		return s.Get(name) // never downgrade implicitly
	}
	if newPerms := missing(m.Permissions, cur.Granted); len(newPerms) > 0 {
		if consent == nil {
			return Installed{}, fmt.Errorf("%s %s asks for new permissions (%s): consent required", name, m.Version, strings.Join(newPerms, ", "))
		}
		ok, err := consent(m, v)
		if err != nil {
			return Installed{}, err
		}
		if !ok {
			return Installed{}, ErrConsentDenied
		}
	}
	err = s.mutate(func(l *Lock) (bool, error) {
		e, has := l.Plugins[name]
		if !has || e.Version != cur.Version || e.ManifestSHA256 != cur.ManifestSHA256 {
			return false, fmt.Errorf("%s changed during the update: retry", name)
		}
		sw, err := s.swap(pkg.Dir, filepath.Join(s.root, name, m.Version))
		if err != nil {
			return false, err
		}
		sw.done()
		if old := filepath.Join(s.root, name, cur.Version); cur.Version != m.Version {
			_ = os.RemoveAll(old)
		}
		if err := os.MkdirAll(s.StateDir(name), 0o700); err != nil {
			return false, err
		}
		e.Version = m.Version
		e.Source = pkg.Source.String()
		e.ManifestSHA256, e.BinarySHA256, e.Platform = mSum, bSum, s.platform(m)
		e.ReleaseSHA256 = strings.TrimPrefix(pkg.Digest, "sha256:")
		e.Granted = canonicalPerms(m.Permissions)
		e.Signed, e.SignedBy = v.Signed, v.Identity
		e.InstalledAt = s.now()
		l.Plugins[name] = e
		return true, nil
	})
	if err != nil {
		return Installed{}, err
	}
	return s.Get(name)
}
