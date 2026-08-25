package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/internal/core/plugin/install"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
)

var fixedNow = time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

const signer = "https://github.com/acme/demo/.github/workflows/release.yml@refs/tags/v1.0.0"

// plugin writes a plugin directory and returns it.
func plugin(t *testing.T, dir, name, version string, perms ...string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "apiVersion: vigie.dev/v1\nname: %s\nversion: %s\nvigie: \">=0.6.0\"\nprotocol: 1\n", name, version)
	b.WriteString("runtime:\n  type: rpc\n  entrypoint: ./bin/" + name + "\n")
	if len(perms) > 0 {
		b.WriteString("permissions:\n")
		for _, p := range perms {
			b.WriteString("  - " + p + "\n")
		}
	}
	b.WriteString("contributes:\n  commands:\n    - id: " + name + ".hello\n      title: Hello\n")
	if err := os.WriteFile(filepath.Join(dir, manifest.FileName), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	writeBinary(t, dir, name, "binary "+version)
	return dir
}

func writeBinary(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "bin", name), []byte("#!/bin/sh\n# "+content+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// fakeFetcher stages a fixture directory as if downloaded from source.
type fakeFetcher struct {
	mu     sync.Mutex
	dir    string
	source string
	v      install.Verification
	reqs   []install.Request
}

func (f *fakeFetcher) Fetch(_ context.Context, req install.Request) (*install.Package, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	dir, source, v := f.dir, f.source, f.v
	f.mu.Unlock()
	if v.Err != nil {
		return &install.Package{Verification: v}, nil
	}
	dst := filepath.Join(req.StagingDir, "pkg")
	if err := install.CopyDir(dir, dst, install.Limits{}); err != nil {
		return nil, err
	}
	m, err := manifest.Load(filepath.Join(dst, manifest.FileName))
	if err != nil {
		return nil, err
	}
	src, err := install.ParseSource(source)
	if err != nil {
		return nil, err
	}
	return &install.Package{Dir: dst, ManifestPath: filepath.Join(dst, manifest.FileName), Manifest: m, Verification: v, Source: src}, nil
}

type env struct {
	t     *testing.T
	root  string
	lock  string
	fetch *fakeFetcher
	s     Store
}

func newEnv(t *testing.T, mods ...func(*Options)) *env {
	t.Helper()
	base := t.TempDir()
	e := &env{t: t, root: filepath.Join(base, "data", "plugins"), lock: filepath.Join(base, "config", "plugins.lock"), fetch: &fakeFetcher{}}
	o := Options{DataDir: e.root, LockPath: e.lock, VigieVersion: "1.0.0", Fetcher: e.fetch, Now: func() time.Time { return fixedNow }, LockTimeout: 2 * time.Second,
		Logger: slog.New(slog.DiscardHandler)}
	for _, m := range mods {
		m(&o)
	}
	s, err := Open(o)
	if err != nil {
		t.Fatal(err)
	}
	e.s = s
	return e
}

func yes(*manifest.Manifest, Verification) (bool, error) { return true, nil }

func (e *env) installSigned(name, version string, perms ...string) Installed {
	e.t.Helper()
	e.fetch.dir = plugin(e.t, filepath.Join(e.t.TempDir(), name), name, version, perms...)
	e.fetch.source = "github.com/acme/" + name + "@v" + version
	e.fetch.v = install.Verification{Signed: true, Identity: signer, Issuer: install.GitHubActionsIssuer}
	inst, err := e.s.Install(context.Background(), InstallOptions{Source: e.fetch.source, Consent: yes})
	if err != nil {
		e.t.Fatalf("install: %v", err)
	}
	return inst
}

func (e *env) get(name string) Installed {
	e.t.Helper()
	inst, err := e.s.Get(name)
	if err != nil {
		e.t.Fatal(err)
	}
	return inst
}

func assertStatus(t *testing.T, inst Installed, want Status, detail string) {
	t.Helper()
	if inst.Status != want {
		t.Fatalf("%s: status %d (%s), want %d", inst.Name, inst.Status, inst.Detail, want)
	}
	if detail != "" && !strings.Contains(inst.Detail, detail) {
		t.Fatalf("%s: detail %q does not contain %q", inst.Name, inst.Detail, detail)
	}
}

func TestInstallSignedRecordsLock(t *testing.T) {
	e := newEnv(t)
	inst := e.installSigned("demo", "1.0.0", "ui:notify", "k8s:read:pods")
	assertStatus(t, inst, StatusOK, "")
	if inst.Dir != filepath.Join(e.root, "demo", "1.0.0") || inst.Entrypoint != filepath.Join(inst.Dir, "bin", "demo") {
		t.Fatalf("dir %s entrypoint %s", inst.Dir, inst.Entrypoint)
	}
	l, err := e.s.Lock()
	if err != nil {
		t.Fatal(err)
	}
	le := l.Plugins["demo"]
	if le.Version != "1.0.0" || le.Source != "github.com/acme/demo@v1.0.0" || !le.Signed || le.SignedBy != signer || !le.Enabled ||
		!slices.Equal(le.Granted, []string{"k8s:read:pods", "ui:notify"}) || !le.InstalledAt.Equal(fixedNow) ||
		!validSHA256(le.ManifestSHA256) || !validSHA256(le.BinarySHA256) {
		t.Fatalf("lock entry = %+v", le)
	}
	if runtime.GOOS != "windows" {
		for path, want := range map[string]os.FileMode{e.lock: 0o600, filepath.Dir(e.lock): 0o700, e.root: 0o700, e.s.StateDir("demo"): 0o700, inst.Entrypoint: 0o700} {
			fi, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != want {
				t.Errorf("%s: mode %v, want %v", path, fi.Mode().Perm(), want)
			}
		}
	}
	// No staging leftovers.
	entries, _ := os.ReadDir(e.root)
	for _, en := range entries {
		if strings.HasPrefix(en.Name(), ".staging-") {
			t.Errorf("staging directory left: %s", en.Name())
		}
	}
}

func TestStatusMatrix(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		e := newEnv(t)
		e.installSigned("demo", "1.0.0", "ui:notify")
		assertStatus(t, e.get("demo"), StatusOK, "")
	})
	t.Run("needs grant: never granted", func(t *testing.T) {
		e := newEnv(t)
		plugin(t, filepath.Join(e.root, "demo", "1.0.0"), "demo", "1.0.0", "ui:notify")
		inst := e.get("demo")
		assertStatus(t, inst, StatusNeedsGrant, "never granted")
		if !slices.Equal(inst.NewPerms, []string{"ui:notify"}) {
			t.Errorf("new perms %v", inst.NewPerms)
		}
	})
	t.Run("needs grant: permissions not granted", func(t *testing.T) {
		e := newEnv(t)
		e.installSigned("demo", "1.0.0", "ui:notify", "k8s:read:pods")
		l, _ := e.s.Lock()
		le := l.Plugins["demo"]
		le.Granted = []string{"ui:notify"}
		l.Plugins["demo"] = le
		if err := e.s.(*fsStore).writeLock(l); err != nil {
			t.Fatal(err)
		}
		inst := e.get("demo")
		assertStatus(t, inst, StatusNeedsGrant, "1 new permission")
		if !slices.Equal(inst.NewPerms, []string{"k8s:read:pods"}) {
			t.Errorf("new perms %v", inst.NewPerms)
		}
	})
	t.Run("hash mismatch: binary", func(t *testing.T) {
		e := newEnv(t)
		inst := e.installSigned("demo", "1.0.0")
		writeBinary(t, inst.Dir, "demo", "tampered")
		assertStatus(t, e.get("demo"), StatusHashMismatch, "binary changed")
	})
	t.Run("hash mismatch: manifest", func(t *testing.T) {
		e := newEnv(t)
		inst := e.installSigned("demo", "1.0.0", "ui:notify")
		p := filepath.Join(inst.Dir, manifest.FileName)
		data, _ := os.ReadFile(p)
		if err := os.WriteFile(p, []byte(strings.Replace(string(data), "  - ui:notify", "  - ui:notify\n  - kubeconfig", 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		got := e.get("demo")
		assertStatus(t, got, StatusHashMismatch, "manifest changed")
		if !slices.Equal(got.NewPerms, []string{"kubeconfig"}) {
			t.Errorf("new perms %v", got.NewPerms)
		}
	})
	t.Run("hash mismatch: version swapped by hand", func(t *testing.T) {
		e := newEnv(t)
		inst := e.installSigned("demo", "1.0.0")
		if err := os.RemoveAll(inst.Dir); err != nil {
			t.Fatal(err)
		}
		plugin(t, filepath.Join(e.root, "demo", "2.0.0"), "demo", "2.0.0")
		assertStatus(t, e.get("demo"), StatusHashMismatch, "version changed from 1.0.0 to 2.0.0")
	})
	t.Run("invalid: corrupt manifest", func(t *testing.T) {
		e := newEnv(t)
		inst := e.installSigned("demo", "1.0.0")
		if err := os.WriteFile(filepath.Join(inst.Dir, manifest.FileName), []byte("name: [oops"), 0o600); err != nil {
			t.Fatal(err)
		}
		assertStatus(t, e.get("demo"), StatusInvalid, "vigie-plugin.yaml")
	})
	t.Run("invalid: name mismatch", func(t *testing.T) {
		e := newEnv(t)
		plugin(t, filepath.Join(e.root, "demo", "1.0.0"), "other", "1.0.0")
		assertStatus(t, e.get("demo"), StatusInvalid, "does not match")
	})
	t.Run("invalid: incompatible vigie", func(t *testing.T) {
		e := newEnv(t, func(o *Options) { o.VigieVersion = "0.5.0" })
		plugin(t, filepath.Join(e.root, "demo", "1.0.0"), "demo", "1.0.0")
		assertStatus(t, e.get("demo"), StatusInvalid, "requires Vigie >=0.6.0, this is 0.5.0")
	})
	t.Run("dev and pre-release builds satisfy every constraint", func(t *testing.T) {
		for _, v := range []string{"dev", "0.5.0-rc.1"} {
			e := newEnv(t, func(o *Options) { o.VigieVersion = v })
			plugin(t, filepath.Join(e.root, "demo", "1.0.0"), "demo", "1.0.0")
			assertStatus(t, e.get("demo"), StatusNeedsGrant, "")
		}
	})
	t.Run("invalid: in lock but not installed", func(t *testing.T) {
		e := newEnv(t)
		e.installSigned("demo", "1.0.0")
		if err := os.RemoveAll(filepath.Join(e.root, "demo")); err != nil {
			t.Fatal(err)
		}
		assertStatus(t, e.get("demo"), StatusInvalid, "vigie plugin install github.com/acme/demo@v1.0.0")
	})
	t.Run("missing binary", func(t *testing.T) {
		e := newEnv(t)
		inst := e.installSigned("demo", "1.0.0")
		if err := os.Remove(inst.Entrypoint); err != nil {
			t.Fatal(err)
		}
		assertStatus(t, e.get("demo"), StatusMissingBinary, "not found")
	})
	t.Run("missing binary: not executable", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("no exec bit")
		}
		e := newEnv(t)
		inst := e.installSigned("demo", "1.0.0")
		if err := os.Chmod(inst.Entrypoint, 0o600); err != nil {
			t.Fatal(err)
		}
		assertStatus(t, e.get("demo"), StatusMissingBinary, "not executable")
	})
	t.Run("missing binary: other platform only", func(t *testing.T) {
		e := newEnv(t, func(o *Options) { o.GOOS, o.GOARCH = "plan9", "386" })
		dir := filepath.Join(e.root, "demo", "1.0.0")
		plugin(t, dir, "demo", "1.0.0")
		data, _ := os.ReadFile(filepath.Join(dir, manifest.FileName))
		m := strings.Replace(string(data), "  entrypoint: ./bin/demo\n", "  platforms:\n    linux/amd64: ./bin/demo\n", 1)
		if err := os.WriteFile(filepath.Join(dir, manifest.FileName), []byte(m), 0o600); err != nil {
			t.Fatal(err)
		}
		assertStatus(t, e.get("demo"), StatusMissingBinary, "no entrypoint for plan9/386")
	})
	t.Run("invalid: entrypoint escaping", func(t *testing.T) {
		e := newEnv(t)
		dir := filepath.Join(e.root, "demo", "1.0.0")
		plugin(t, dir, "demo", "1.0.0")
		data, _ := os.ReadFile(filepath.Join(dir, manifest.FileName))
		m := strings.Replace(string(data), "./bin/demo", "../../../bin/sh", 1)
		if err := os.WriteFile(filepath.Join(dir, manifest.FileName), []byte(m), 0o600); err != nil {
			t.Fatal(err)
		}
		// The manifest grammar already refuses it; the store checks again.
		assertStatus(t, e.get("demo"), StatusInvalid, "runtime.entrypoint")
	})
}

func TestInstalledListsSortedAndGetUnknown(t *testing.T) {
	e := newEnv(t)
	e.installSigned("zeta", "1.0.0")
	e.installSigned("alpha", "1.0.0")
	plugin(t, filepath.Join(e.root, "mid", "0.1.0"), "mid", "0.1.0")
	if err := os.MkdirAll(filepath.Join(e.root, "Not_A_Name", "1.0.0"), 0o700); err != nil {
		t.Fatal(err)
	}
	list, err := e.s.Installed()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, i := range list {
		names = append(names, i.Name)
	}
	if !slices.Equal(names, []string{"alpha", "mid", "zeta"}) {
		t.Fatalf("names %v", names)
	}
	if _, err := e.s.Get("nope"); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("err = %v", err)
	}
	if _, err := e.s.Get("../etc"); err == nil {
		t.Fatal("invalid name accepted")
	}
}

func TestInstallConsentDecisions(t *testing.T) {
	t.Run("unsigned refused when required", func(t *testing.T) {
		e := newEnv(t)
		e.fetch.dir = plugin(t, t.TempDir(), "demo", "1.0.0")
		e.fetch.source = "github.com/acme/demo@v1.0.0"
		called := false
		_, err := e.s.Install(context.Background(), InstallOptions{Source: e.fetch.source, RequireSigned: true,
			Consent: func(*manifest.Manifest, Verification) (bool, error) { called = true; return true, nil }})
		if !errors.Is(err, ErrUnsigned) || called {
			t.Fatalf("err = %v, consent called = %v", err, called)
		}
	})
	t.Run("unsigned refused by store option", func(t *testing.T) {
		e := newEnv(t, func(o *Options) { o.RequireSigned = true })
		e.fetch.dir = plugin(t, t.TempDir(), "demo", "1.0.0")
		e.fetch.source = "github.com/acme/demo@v1.0.0"
		if _, err := e.s.Install(context.Background(), InstallOptions{Source: e.fetch.source, Consent: yes}); !errors.Is(err, ErrUnsigned) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("unsigned accepted with consent, verification passed", func(t *testing.T) {
		e := newEnv(t)
		e.fetch.dir = plugin(t, t.TempDir(), "demo", "1.0.0")
		e.fetch.source = "github.com/acme/demo@v1.0.0"
		var got Verification
		inst, err := e.s.Install(context.Background(), InstallOptions{Source: e.fetch.source,
			Consent: func(_ *manifest.Manifest, v Verification) (bool, error) { got = v; return true, nil }})
		if err != nil || got.Signed || inst.Lock.Signed {
			t.Fatalf("err %v verification %+v lock %+v", err, got, inst.Lock)
		}
	})
	t.Run("invalid signature always refused", func(t *testing.T) {
		e := newEnv(t)
		e.fetch.v = install.Verification{Err: errors.New("bad sig")}
		called := false
		_, err := e.s.Install(context.Background(), InstallOptions{Source: "github.com/acme/demo@v1.0.0",
			Consent: func(*manifest.Manifest, Verification) (bool, error) { called = true; return true, nil }})
		if !errors.Is(err, ErrSignature) || called {
			t.Fatalf("err = %v, consent called = %v", err, called)
		}
	})
	t.Run("consent denied writes nothing", func(t *testing.T) {
		e := newEnv(t)
		e.fetch.dir = plugin(t, t.TempDir(), "demo", "1.0.0", "kubeconfig")
		e.fetch.source = "github.com/acme/demo@v1.0.0"
		_, err := e.s.Install(context.Background(), InstallOptions{Source: e.fetch.source,
			Consent: func(m *manifest.Manifest, _ Verification) (bool, error) {
				if m.Name != "demo" || !slices.Equal(m.Permissions, []string{"kubeconfig"}) {
					t.Errorf("consent got %+v", m)
				}
				return false, nil
			}})
		if !errors.Is(err, ErrConsentDenied) {
			t.Fatalf("err = %v", err)
		}
		if _, err := os.Stat(e.lock); err == nil {
			t.Error("lock written")
		}
		if _, err := os.Stat(filepath.Join(e.root, "demo")); err == nil {
			t.Error("plugin directory written")
		}
	})
	t.Run("nil consent refused", func(t *testing.T) {
		e := newEnv(t)
		if _, err := e.s.Install(context.Background(), InstallOptions{Source: "./x"}); err == nil {
			t.Fatal("install without consent function")
		}
	})
	t.Run("already installed", func(t *testing.T) {
		e := newEnv(t)
		e.installSigned("demo", "1.0.0")
		_, err := e.s.Install(context.Background(), InstallOptions{Source: e.fetch.source, Consent: yes})
		if !errors.Is(err, ErrAlreadyInstalled) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("no binary for this platform", func(t *testing.T) {
		e := newEnv(t)
		e.fetch.dir = plugin(t, t.TempDir(), "demo", "1.0.0")
		_ = os.Remove(filepath.Join(e.fetch.dir, "bin", "demo"))
		e.fetch.source = "github.com/acme/demo@v1.0.0"
		_, err := e.s.Install(context.Background(), InstallOptions{Source: e.fetch.source, Consent: yes})
		if err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestInstallHonorsTeamLockPins(t *testing.T) {
	e := newEnv(t)
	e.installSigned("demo", "1.0.0", "ui:notify")
	lockData, _ := os.ReadFile(e.lock)
	// A teammate: same lock committed, nothing installed.
	t2 := newEnv(t)
	if err := os.MkdirAll(filepath.Dir(t2.lock), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(t2.lock, lockData, 0o600); err != nil {
		t.Fatal(err)
	}
	assertStatus(t, t2.get("demo"), StatusInvalid, "not installed here")
	// Different binary for the pinned version: refused before consent.
	t2.fetch.dir = plugin(t, t.TempDir(), "demo", "1.0.0", "ui:notify")
	writeBinary(t, t2.fetch.dir, "demo", "something else")
	t2.fetch.source = "github.com/acme/demo@v1.0.0"
	t2.fetch.v = e.fetch.v
	_, err := t2.s.Install(context.Background(), InstallOptions{Source: t2.fetch.source, Consent: yes})
	if err == nil || !strings.Contains(err.Error(), "pinned in plugins.lock") {
		t.Fatalf("err = %v", err)
	}
	// Same files: installed, OK.
	t2.fetch.dir = e.fetch.dir
	if _, err := t2.s.Install(context.Background(), InstallOptions{Source: t2.fetch.source, Consent: yes}); err != nil {
		t.Fatal(err)
	}
	assertStatus(t, t2.get("demo"), StatusOK, "")
}

func TestDevInstallLinksByReference(t *testing.T) {
	e := newEnv(t)
	e.s = must(Open(Options{DataDir: e.root, LockPath: e.lock, VigieVersion: "1.0.0", Now: func() time.Time { return fixedNow }}))
	src := plugin(t, t.TempDir(), "demo", "0.1.0", "ui:notify")
	inst, err := e.s.Install(context.Background(), InstallOptions{Source: src, Dev: true, Consent: yes})
	if err != nil {
		t.Fatal(err)
	}
	if inst.Dir != src || !inst.Lock.Dev || inst.Lock.Signed || inst.Lock.Source != "dir:"+src {
		t.Fatalf("inst = %+v", inst)
	}
	assertStatus(t, inst, StatusOK, "development mode")
	// Rebuilding the binary is hot reload, not tampering.
	writeBinary(t, src, "demo", "rebuilt")
	assertStatus(t, e.get("demo"), StatusOK, "")
	// A new permission in the manifest still needs consent.
	data, _ := os.ReadFile(filepath.Join(src, manifest.FileName))
	_ = os.WriteFile(filepath.Join(src, manifest.FileName), []byte(strings.Replace(string(data), "  - ui:notify", "  - ui:notify\n  - clipboard", 1)), 0o600)
	assertStatus(t, e.get("demo"), StatusNeedsGrant, "clipboard")
	if err := e.s.Grant("demo"); err != nil {
		t.Fatal(err)
	}
	assertStatus(t, e.get("demo"), StatusOK, "")
	// requireSigned refuses --dev too.
	e2 := newEnv(t)
	e2.s = must(Open(Options{DataDir: e2.root, LockPath: e2.lock, RequireSigned: true}))
	if _, err := e2.s.Install(context.Background(), InstallOptions{Source: src, Dev: true, Consent: yes}); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("err = %v", err)
	}
	// Update refuses dev plugins; remove keeps the developer's files.
	if _, err := e.s.Update(context.Background(), "demo", "", yes); err == nil || !strings.Contains(err.Error(), "development mode") {
		t.Fatalf("err = %v", err)
	}
	if err := e.s.Remove("demo"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(src, manifest.FileName)); err != nil {
		t.Fatal("remove deleted the developer's directory")
	}
}

func TestLocalCopyInstall(t *testing.T) {
	e := newEnv(t)
	e.s = must(Open(Options{DataDir: e.root, LockPath: e.lock, VigieVersion: "1.0.0"}))
	src := plugin(t, t.TempDir(), "demo", "0.1.0")
	inst, err := e.s.Install(context.Background(), InstallOptions{Source: src, Consent: yes})
	if err != nil {
		t.Fatal(err)
	}
	if inst.Dir != filepath.Join(e.root, "demo", "0.1.0") || inst.Lock.Dev {
		t.Fatalf("inst = %+v", inst)
	}
	// The copy is independent of the source.
	writeBinary(t, src, "demo", "changed")
	assertStatus(t, e.get("demo"), StatusOK, "")
	// Update re-copies the directory.
	plugin(t, src, "demo", "0.2.0")
	up, err := e.s.Update(context.Background(), "demo", "", yes)
	if err != nil || up.Manifest.Version != "0.2.0" {
		t.Fatalf("update %+v %v", up.Manifest, err)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestGrantAfterHashMismatchDropsSignature(t *testing.T) {
	e := newEnv(t)
	inst := e.installSigned("demo", "1.0.0")
	writeBinary(t, inst.Dir, "demo", "patched locally")
	assertStatus(t, e.get("demo"), StatusHashMismatch, "")
	if err := e.s.Grant("demo"); err != nil {
		t.Fatal(err)
	}
	got := e.get("demo")
	assertStatus(t, got, StatusOK, "")
	if got.Lock.Signed || got.Lock.SignedBy != "" {
		t.Fatalf("signature kept on modified files: %+v", got.Lock)
	}
}

func TestGrantNeverGrantedAndErrors(t *testing.T) {
	e := newEnv(t)
	plugin(t, filepath.Join(e.root, "demo", "1.0.0"), "demo", "1.0.0", "ui:notify")
	if err := e.s.SetEnabled("demo", true); err == nil || !strings.Contains(err.Error(), "never granted") {
		t.Fatalf("err = %v", err)
	}
	if err := e.s.Grant("demo"); err != nil {
		t.Fatal(err)
	}
	got := e.get("demo")
	assertStatus(t, got, StatusOK, "")
	if !got.Lock.Enabled || !slices.Equal(got.Lock.Granted, []string{"ui:notify"}) {
		t.Fatalf("lock = %+v", got.Lock)
	}
	if err := e.s.Grant("nope"); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("err = %v", err)
	}
	_ = os.Remove(filepath.Join(e.root, "demo", "1.0.0", "bin", "demo"))
	if err := e.s.Grant("demo"); err == nil || !strings.Contains(err.Error(), "cannot grant") {
		t.Fatalf("err = %v", err)
	}
}

func TestSetEnabled(t *testing.T) {
	e := newEnv(t)
	e.installSigned("demo", "1.0.0")
	if err := e.s.SetEnabled("demo", false); err != nil {
		t.Fatal(err)
	}
	if e.get("demo").Lock.Enabled {
		t.Fatal("still enabled")
	}
	if err := e.s.SetEnabled("demo", true); err != nil {
		t.Fatal(err)
	}
	if !e.get("demo").Lock.Enabled {
		t.Fatal("not enabled")
	}
	if err := e.s.SetEnabled("nope", true); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("err = %v", err)
	}
}

func TestUpdate(t *testing.T) {
	setup := func(t *testing.T) *env {
		e := newEnv(t)
		e.installSigned("demo", "1.0.0", "ui:notify")
		if err := os.WriteFile(filepath.Join(e.s.StateDir("demo"), "data.json"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		return e
	}
	t.Run("same permissions: no consent asked", func(t *testing.T) {
		e := setup(t)
		e.fetch.dir = plugin(t, t.TempDir(), "demo", "1.1.0", "ui:notify")
		e.fetch.source = "github.com/acme/demo@v1.1.0"
		inst, err := e.s.Update(context.Background(), "demo", "", func(*manifest.Manifest, Verification) (bool, error) {
			t.Error("consent asked without new permissions")
			return false, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		assertStatus(t, inst, StatusOK, "")
		if inst.Lock.Version != "1.1.0" || inst.Lock.Source != "github.com/acme/demo@v1.1.0" {
			t.Fatalf("lock = %+v", inst.Lock)
		}
		if _, err := os.Stat(filepath.Join(e.root, "demo", "1.0.0")); err == nil {
			t.Error("old version kept")
		}
		if _, err := os.Stat(filepath.Join(e.s.StateDir("demo"), "data.json")); err != nil {
			t.Error("state lost")
		}
		// The latest release was asked (version ""), signed by the same repo.
		req := e.fetch.reqs[len(e.fetch.reqs)-1]
		if req.Source.String() != "github.com/acme/demo" || req.Signer != "" {
			t.Errorf("request %+v", req)
		}
	})
	t.Run("new permissions: consent asked, denial changes nothing", func(t *testing.T) {
		e := setup(t)
		e.fetch.dir = plugin(t, t.TempDir(), "demo", "1.1.0", "ui:notify", "k8s:secrets")
		e.fetch.source = "github.com/acme/demo@v1.1.0"
		_, err := e.s.Update(context.Background(), "demo", "1.1.0", func(m *manifest.Manifest, v Verification) (bool, error) {
			if !v.Signed || m.Version != "1.1.0" {
				t.Errorf("consent got %+v %+v", m, v)
			}
			return false, nil
		})
		if !errors.Is(err, ErrConsentDenied) {
			t.Fatalf("err = %v", err)
		}
		got := e.get("demo")
		if got.Lock.Version != "1.0.0" {
			t.Fatalf("lock changed: %+v", got.Lock)
		}
		assertStatus(t, got, StatusOK, "")
		if req := e.fetch.reqs[len(e.fetch.reqs)-1]; req.Source.String() != "github.com/acme/demo@v1.1.0" {
			t.Errorf("request %s", req.Source)
		}
		// Accepted.
		inst, err := e.s.Update(context.Background(), "demo", "1.1.0", yes)
		if err != nil || !slices.Contains(inst.Lock.Granted, "k8s:secrets") {
			t.Fatalf("%+v %v", inst.Lock, err)
		}
		// Without a consent function: refused.
		e.fetch.dir = plugin(t, t.TempDir(), "demo", "1.2.0", "ui:notify", "k8s:secrets", "kubeconfig")
		if _, err := e.s.Update(context.Background(), "demo", "", nil); err == nil || !strings.Contains(err.Error(), "consent required") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("signed then unsigned is refused", func(t *testing.T) {
		e := setup(t)
		e.fetch.dir = plugin(t, t.TempDir(), "demo", "1.1.0", "ui:notify")
		e.fetch.v = install.Verification{}
		if _, err := e.s.Update(context.Background(), "demo", "", yes); !errors.Is(err, ErrSignature) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("invalid signature refused", func(t *testing.T) {
		e := setup(t)
		e.fetch.v = install.Verification{Err: errors.New("bad")}
		if _, err := e.s.Update(context.Background(), "demo", "", yes); !errors.Is(err, ErrSignature) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("re-published version refused", func(t *testing.T) {
		e := setup(t)
		e.fetch.dir = plugin(t, t.TempDir(), "demo", "1.0.0", "ui:notify")
		writeBinary(t, e.fetch.dir, "demo", "different")
		if _, err := e.s.Update(context.Background(), "demo", "", yes); err == nil || !strings.Contains(err.Error(), "re-published") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("up to date and no implicit downgrade", func(t *testing.T) {
		e := setup(t)
		inst, err := e.s.Update(context.Background(), "demo", "", yes)
		if err != nil || inst.Lock.Version != "1.0.0" {
			t.Fatalf("%+v %v", inst.Lock, err)
		}
		e.fetch.dir = plugin(t, t.TempDir(), "demo", "0.9.0", "ui:notify")
		if inst, err = e.s.Update(context.Background(), "demo", "", yes); err != nil || inst.Lock.Version != "1.0.0" {
			t.Fatalf("%+v %v", inst.Lock, err)
		}
	})
	t.Run("other plugin in the source refused", func(t *testing.T) {
		e := setup(t)
		e.fetch.dir = plugin(t, t.TempDir(), "evil", "1.1.0")
		if _, err := e.s.Update(context.Background(), "demo", "", yes); err == nil || !strings.Contains(err.Error(), "not \"demo\"") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("not installed", func(t *testing.T) {
		e := newEnv(t)
		if _, err := e.s.Update(context.Background(), "demo", "", yes); !errors.Is(err, ErrNotInstalled) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestUpdateOCIKeepsSigner(t *testing.T) {
	e := newEnv(t)
	e.fetch.dir = plugin(t, t.TempDir(), "demo", "1.0.0")
	e.fetch.source = "oci://registry.example.com/team/demo:1.0.0"
	e.fetch.v = install.Verification{Signed: true, Identity: signer, Issuer: install.GitHubActionsIssuer}
	if _, err := e.s.Install(context.Background(), InstallOptions{Source: e.fetch.source, Signer: "github.com/acme/demo", Consent: yes}); err != nil {
		t.Fatal(err)
	}
	if e.fetch.reqs[0].Signer != "github.com/acme/demo" {
		t.Errorf("install signer %q", e.fetch.reqs[0].Signer)
	}
	e.fetch.dir = plugin(t, t.TempDir(), "demo", "1.1.0")
	if _, err := e.s.Update(context.Background(), "demo", "1.1.0", yes); err != nil {
		t.Fatal(err)
	}
	req := e.fetch.reqs[len(e.fetch.reqs)-1]
	if req.Signer != "github.com/acme/demo" || req.Source.String() != "oci://registry.example.com/team/demo:1.1.0" {
		t.Errorf("update request %+v", req)
	}
}

func TestRemove(t *testing.T) {
	e := newEnv(t)
	e.installSigned("demo", "1.0.0")
	e.installSigned("other", "1.0.0")
	if err := e.s.Remove("demo"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(e.root, "demo")); err == nil {
		t.Error("files kept")
	}
	l, _ := e.s.Lock()
	if _, ok := l.Plugins["demo"]; ok || len(l.Plugins) != 1 {
		t.Errorf("lock = %+v", l.Plugins)
	}
	if err := e.s.Remove("demo"); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("err = %v", err)
	}
	if err := e.s.Remove("../../x"); err == nil {
		t.Fatal("invalid name accepted")
	}
}
