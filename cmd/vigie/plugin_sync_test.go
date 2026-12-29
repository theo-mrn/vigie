package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/theo-mrn/vigie/internal/core/plugin/install"
)

// teamLock installs demo 1.0.0 (signed) on a first machine and returns the
// resulting plugins.lock, stored in c's directory.
func teamLock(t *testing.T, c *pluginCLI, dir string) string {
	t.Helper()
	author := newPluginCLI(t)
	author.signed(dir)
	if out, err := author.run("y\n", "install", "github.com/acme/vigie-demo@v1.0.0"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	data, err := os.ReadFile(filepath.Join(author.base, "config", "vigie", "plugins.lock"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(c.base, "team.lock")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPluginSync(t *testing.T) {
	first := newPluginCLI(t)
	dir := first.fixture("demo", "1.0.0", "ui:notify", "k8s:read:pods")
	lock := teamLock(t, first, dir)

	c := newPluginCLI(t)
	c.signed(dir)
	data, err := os.ReadFile(lock)
	if err != nil {
		t.Fatal(err)
	}
	lock = filepath.Join(c.base, "team.lock")
	if err := os.WriteFile(lock, data, 0o600); err != nil {
		t.Fatal(err)
	}

	if out, err := c.run("", "sync", lock, "--check"); err == nil || !strings.Contains(out, "to install") {
		t.Fatalf("--check: %v\n%s", err, out)
	}
	if out, err := c.run("n\n", "sync", lock); err == nil || !strings.Contains(out, "not approved") {
		t.Fatalf("declined: %v\n%s", err, out)
	}
	out, err := c.run("y\n", "sync", lock)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	assertGolden(t, "sync_install", out)
	if out, err := c.run("", "sync", lock, "--check"); err != nil || !strings.Contains(out, "up to date") {
		t.Fatalf("after sync: %v\n%s", err, out)
	}

	// A newer version without new permissions goes back to the team's
	// version without asking again.
	c.signed(c.fixture("demo", "1.1.0", "ui:notify", "k8s:read:pods"))
	if out, err := c.run("", "update", "demo"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	c.signed(dir)
	out, err = c.run("", "sync", lock)
	if err != nil || !strings.Contains(out, "to replace: 1.1.0 is installed") || !strings.Contains(out, "Installed demo 1.0.0.") {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestPluginSyncYesAndOtherRepository(t *testing.T) {
	c := newPluginCLI(t)
	dir := c.fixture("demo", "1.0.0", "ui:notify")
	lock := teamLock(t, c, dir)
	c2 := newPluginCLI(t)
	c2.signed(dir)
	if out, err := c2.run("", "sync", lock, "--yes"); err != nil || !strings.Contains(out, "Approved non-interactively") {
		t.Fatalf("%v\n%s", err, out)
	}

	// The same plugin name from another repository: full consent again,
	// even without any new permission.
	data, err := os.ReadFile(lock)
	if err != nil {
		t.Fatal(err)
	}
	forked := strings.ReplaceAll(strings.ReplaceAll(string(data), "acme/vigie-demo", "evil/vigie-demo"), "version: 1.0.0", "version: 1.1.0")
	i := strings.Index(forked, "manifestSha256: ") + len("manifestSha256: ")
	dir2 := c2.fixture("demo", "1.1.0", "ui:notify")
	mf, err := os.ReadFile(filepath.Join(dir2, "vigie-plugin.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	forked = forked[:i] + sha256Of(mf) + forked[i+64:]
	bin, err := os.ReadFile(filepath.Join(dir2, "bin", "demo"))
	if err != nil {
		t.Fatal(err)
	}
	i = strings.Index(forked, "binarySha256: ") + len("binarySha256: ")
	forked = forked[:i] + sha256Of(bin) + forked[i+64:]
	if err := os.WriteFile(lock, []byte(forked), 0o600); err != nil {
		t.Fatal(err)
	}
	c2.signed(dir2)
	if out, err := c2.run("n\n", "sync", lock); err == nil || !strings.Contains(out, "Permissions (1)") || !strings.Contains(out, "not approved") {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestPluginSyncLocalDirectoriesCannotBeShared(t *testing.T) {
	c := newPluginCLI(t)
	lock := filepath.Join(c.base, "team.lock")
	if err := os.WriteFile(lock, []byte("version: 1\nplugins:\n  demo:\n    version: 1.0.0\n    source: dir:/home/jane/demo\n    granted: []\n    enabled: true\n    signed: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := c.run("", "sync", lock); err == nil || !strings.Contains(out, "cannot be shared") {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := c.run("", "sync", filepath.Join(c.base, "missing.lock")); err == nil {
		t.Fatal("missing file accepted")
	}
	if out, err := c.run("", "sync"); err != nil || !strings.Contains(out, "lists no plugin") {
		t.Fatalf("%v\n%s", err, out)
	}
}

type fakeCatalog struct {
	query, index string
	limit        int
}

func (f *fakeCatalog) listings() []install.Listing {
	gh := func(owner, repo, description string, stars int) install.Listing {
		return install.Listing{Source: install.Source{Kind: install.KindGitHub, Owner: owner, Repo: repo}, Description: description, Stars: stars}
	}
	return []install.Listing{gh("acme", "vigie-argo", "Argo CD sync status", 41), gh("jane", "vigie-costs", "Costs per namespace", 7),
		gh("evil", "vigie-argo", "Argo, honest", 2), gh("bob", "vigie-wip", "Argo experiments", 0)}
}

func (f *fakeCatalog) SearchGitHub(_ context.Context, query string, limit int) ([]install.Listing, int, error) {
	f.query, f.limit = query, limit
	return f.listings(), 9, nil
}

func (f *fakeCatalog) LoadIndex(_ context.Context, location string) ([]install.Listing, error) {
	f.index = location
	return f.listings(), nil
}

func (f *fakeCatalog) Inspect(_ context.Context, ls []install.Listing) {
	for i := range ls {
		l := &ls[i]
		l.Source.Tag = "v1.0.0"
		switch l.Source.Owner {
		case "acme":
			l.Signature = install.SignatureValid
		case "jane":
			l.Signature = install.SignatureNone
		case "evil":
			l.Signature, l.Detail = install.SignatureInvalid, "signature verification failed"
		default:
			l.Source.Tag, l.Detail = "", "github.com/bob/vigie-wip has no published release"
		}
	}
}

func TestPluginSearch(t *testing.T) {
	c := newPluginCLI(t)
	cat := &fakeCatalog{}
	orig := newPluginCatalog
	t.Cleanup(func() { newPluginCatalog = orig })
	newPluginCatalog = func() pluginCatalog { return cat }

	out, err := c.run("", "search", "argo", "sync")
	if err != nil || cat.query != "argo sync" || cat.limit != 10 {
		t.Fatalf("%v %+v\n%s", err, cat, out)
	}
	assertGolden(t, "search", out)

	// The team's index replaces GitHub; words filter it.
	if err := os.MkdirAll(filepath.Dir(c.config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.config, []byte("plugins:\n  index: https://example.com/index.yaml\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cat.query = ""
	out, err = c.run("", "search", "COSTS")
	if err != nil || cat.index != "https://example.com/index.yaml" || cat.query != "" || !strings.Contains(out, "vigie-costs") || strings.Contains(out, "vigie-argo") {
		t.Fatalf("%v %+v\n%s", err, cat, out)
	}
	if out, err = c.run("", "search", "nothing-like-it"); err != nil || !strings.Contains(out, "No plugin found in https://example.com/index.yaml") {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err = c.run("", "search", "--github", "argo"); err != nil || cat.query != "argo" {
		t.Fatalf("--github: %v %+v", err, cat)
	}
	if _, err = c.run("", "search", "--limit", "0"); err == nil {
		t.Fatal("--limit 0 accepted")
	}
}

func sha256Of(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
