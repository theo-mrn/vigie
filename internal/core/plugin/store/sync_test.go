package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/theo-mrn/vigie/internal/core/plugin/install"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
)

func TestLockEntryCheck(t *testing.T) {
	a, b, c := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	pin := LockEntry{Version: "1.0.0", ManifestSHA256: a, BinarySHA256: b, Platform: "darwin/arm64", ReleaseSHA256: c}
	for name, tc := range map[string]struct {
		pin, got func(*LockEntry)
		want     string // "" = accepted
	}{
		"same files":               {nil, nil, ""},
		"other platform":           {nil, func(e *LockEntry) { e.Platform, e.BinarySHA256 = "linux/amd64", a }, ""},
		"same binary elsewhere":    {func(e *LockEntry) { e.ReleaseSHA256 = "" }, func(e *LockEntry) { e.Platform = "linux/amd64" }, ""},
		"no hash":                  {func(e *LockEntry) { e.ManifestSHA256 = "" }, nil, "no hash"},
		"version":                  {nil, func(e *LockEntry) { e.Version = "1.0.1" }, "want 1.0.0"},
		"manifest":                 {nil, func(e *LockEntry) { e.ManifestSHA256 = b }, "manifest differs"},
		"binary, same platform":    {nil, func(e *LockEntry) { e.BinarySHA256 = a }, "binary differs"},
		"binary, platform unknown": {func(e *LockEntry) { e.Platform = "" }, func(e *LockEntry) { e.BinarySHA256 = a }, "binary differs"},
		"other platform, no checksums": {func(e *LockEntry) { e.ReleaseSHA256 = "" },
			func(e *LockEntry) { e.Platform, e.BinarySHA256 = "linux/amd64", a }, "no checksums.txt"},
		"other platform, republished": {nil,
			func(e *LockEntry) { e.Platform, e.BinarySHA256, e.ReleaseSHA256 = "linux/amd64", a, a }, "published again"},
	} {
		p, g := pin, pin
		if tc.pin != nil {
			tc.pin(&p)
		}
		if tc.got != nil {
			tc.got(&g)
		}
		err := p.Check(g)
		if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

func TestInstallPinned(t *testing.T) {
	e := newEnv(t)
	pin := e.installSigned("demo", "1.0.0", "ui:notify").Lock
	if pin.Platform == "" {
		t.Fatalf("no platform recorded: %+v", pin)
	}
	mate := func(t *testing.T) *env {
		m := newEnv(t)
		m.fetch.dir, m.fetch.source, m.fetch.v = e.fetch.dir, e.fetch.source, e.fetch.v
		return m
	}
	ctx := context.Background()
	opts := func(p LockEntry) InstallOptions {
		return InstallOptions{Source: p.Source, Pin: &p, Consent: yes}
	}

	// Reproduced, disabled as in the shared lock.
	m := mate(t)
	off := pin
	off.Enabled = false
	inst, err := m.s.Install(ctx, opts(off))
	if err != nil || inst.Status != StatusOK || inst.Lock.Enabled {
		t.Fatalf("%+v, %v", inst, err)
	}

	// Other files, or no signature any more: refused before consent.
	m = mate(t)
	m.fetch.dir = plugin(t, t.TempDir(), "demo", "1.0.0", "ui:notify")
	writeBinary(t, m.fetch.dir, "demo", "something else")
	asked := false
	o := opts(pin)
	o.Consent = func(*manifest.Manifest, Verification) (bool, error) { asked = true; return true, nil }
	if _, err := m.s.Install(ctx, o); err == nil || !strings.Contains(err.Error(), "shared plugins.lock") || asked {
		t.Fatalf("err = %v, asked %v", err, asked)
	}
	m = mate(t)
	m.fetch.v = install.Verification{}
	if _, err := m.s.Install(ctx, o); !errors.Is(err, ErrSignature) || asked {
		t.Fatalf("err = %v, asked %v", err, asked)
	}

	// The expected signer is the one of the lock.
	m = mate(t)
	other := pin
	other.SignedBy = "https://github.com/acme/ci/.github/workflows/release.yml@refs/tags/v1.0.0"
	if _, err := m.s.Install(ctx, opts(other)); err != nil {
		t.Fatal(err)
	}
	if got := m.fetch.reqs[0].Signer; got != "github.com/acme/ci" {
		t.Fatalf("signer = %q", got)
	}
}

func TestInstallReplace(t *testing.T) {
	e := newEnv(t)
	e.installSigned("demo", "1.0.0", "ui:notify")
	old := e.get("demo").Lock
	oldFetch := e.fetch.dir
	e.fetch.dir = plugin(t, t.TempDir(), "demo", "2.0.0", "ui:notify")
	e.fetch.source = "github.com/acme/demo@v2.0.0"
	if _, err := e.s.Update(context.Background(), "demo", "2.0.0", yes); err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetEnabled("demo", false); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(e.s.StateDir("demo"), "k")
	if err := os.WriteFile(state, []byte("v"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Back to the pinned version; state and the disabled flag are kept.
	e.fetch.dir, e.fetch.source = oldFetch, "github.com/acme/demo@v1.0.0"
	o := InstallOptions{Source: old.Source, Pin: &old, Consent: yes}
	if _, err := e.s.Install(context.Background(), o); !errors.Is(err, ErrAlreadyInstalled) {
		t.Fatalf("without Replace: %v", err)
	}
	o.Replace = true
	inst, err := e.s.Install(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if inst.Status != StatusOK || inst.Lock.Version != "1.0.0" || inst.Lock.Enabled {
		t.Fatalf("%+v", inst)
	}
	if _, err := os.Stat(state); err != nil {
		t.Error("state lost")
	}
	if _, err := os.Stat(filepath.Join(e.root, "demo", "2.0.0")); err == nil {
		t.Error("the replaced version is still there")
	}

	// Tampered files are restored.
	writeBinary(t, inst.Dir, "demo", "tampered")
	assertStatus(t, e.get("demo"), StatusHashMismatch, "")
	if inst, err = e.s.Install(context.Background(), o); err != nil || inst.Status != StatusOK {
		t.Fatalf("%+v, %v", inst, err)
	}

	// A signed plugin is never replaced by an unsigned one.
	e.fetch.v = install.Verification{}
	if _, err := e.s.Install(context.Background(), InstallOptions{Source: old.Source, Replace: true, Consent: yes}); !errors.Is(err, ErrSignature) {
		t.Fatalf("err = %v", err)
	}
	assertStatus(t, e.get("demo"), StatusOK, "")
}

func TestReadLockFileMustExist(t *testing.T) {
	if _, err := ReadLockFile(filepath.Join(t.TempDir(), "plugins.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("err = %v", err)
	}
}
