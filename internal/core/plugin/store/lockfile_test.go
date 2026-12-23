package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

func sampleLock() Lock {
	return Lock{Version: LockVersion, Plugins: map[string]LockEntry{
		"zeta": {Version: "1.0.0", Source: "github.com/acme/zeta@v1.0.0", ManifestSHA256: strings.Repeat("a", 64),
			BinarySHA256: strings.Repeat("b", 64), Granted: []string{"ui:notify", "k8s:read:pods", "ui:notify"}, Enabled: true,
			Signed: true, SignedBy: signer, InstalledAt: fixedNow},
		"alpha": {Version: "0.1.0", Source: "dir:/src/alpha", ManifestSHA256: strings.Repeat("c", 64), Dev: true,
			Granted: nil, InstalledAt: fixedNow.Add(time.Hour)},
	}}
}

func TestLockRoundTripIsStableAndSorted(t *testing.T) {
	data, err := marshalLock(sampleLock())
	if err != nil {
		t.Fatal(err)
	}
	again, err := marshalLock(sampleLock())
	if err != nil || string(again) != string(data) {
		t.Fatal("marshalling is not deterministic")
	}
	s := string(data)
	if strings.Index(s, "alpha:") > strings.Index(s, "zeta:") {
		t.Error("plugins not sorted by name")
	}
	if strings.Index(s, "k8s:read:pods") > strings.Index(s, "ui:notify") || strings.Count(s, "ui:notify") != 1 {
		t.Errorf("permissions not sorted/deduplicated:\n%s", s)
	}
	if !strings.HasPrefix(s, "# plugins.lock") || !strings.Contains(s, "granted: []") {
		t.Errorf("unexpected rendering:\n%s", s)
	}
	l, err := parseLock("plugins.lock", data)
	if err != nil {
		t.Fatal(err)
	}
	want := sampleLock()
	z := want.Plugins["zeta"]
	z.Granted = []string{"k8s:read:pods", "ui:notify"}
	want.Plugins["zeta"] = z
	a := want.Plugins["alpha"]
	a.Granted = []string{}
	want.Plugins["alpha"] = a
	if !reflect.DeepEqual(l, want) {
		t.Fatalf("round trip:\n got %+v\nwant %+v", l, want)
	}
}

func TestLockParsingErrors(t *testing.T) {
	h := strings.Repeat("a", 64)
	cases := map[string]string{
		"invalid yaml":   "version: 1\nplugins: [oops",
		"future version": "version: 99\nplugins: {}\n",
		"no version":     "plugins:\n  demo: {version: 1.0.0}\n",
		"bad name":       "version: 1\nplugins:\n  ../evil: {version: 1.0.0}\n",
		"bad version":    "version: 1\nplugins:\n  demo: {version: one}\n",
		"bad hash":       "version: 1\nplugins:\n  demo: {version: 1.0.0, manifestSha256: xyz}\n",
		"wrong type":     "version: 1\nplugins:\n  demo: {granted: notalist, manifestSha256: " + h + "}\n",
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := parseLock("/x/plugins.lock", []byte(data))
			var le *LockError
			if !errors.As(err, &le) || le.Path != "/x/plugins.lock" {
				t.Fatalf("err = %v", err)
			}
		})
	}
	// Tolerated: empty file, unknown fields (newer minor additions).
	for _, ok := range []string{"", "   \n", "version: 1\nplugins:\n  demo: {version: 1.0.0, futureField: x}\n"} {
		if _, err := parseLock("p", []byte(ok)); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
}

func TestCorruptLockFailsClosed(t *testing.T) {
	e := newEnv(t)
	e.installSigned("demo", "1.0.0")
	if err := os.WriteFile(e.lock, []byte("version: 1\nplugins: [garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Installed(); err == nil || !strings.Contains(err.Error(), "no plugin is loaded") {
		t.Fatalf("err = %v", err)
	}
	if err := e.s.SetEnabled("demo", false); err == nil {
		t.Fatal("mutation on a corrupt lock")
	}
	// The corrupt file is left for the user to inspect.
	if data, _ := os.ReadFile(e.lock); !strings.Contains(string(data), "garbage") {
		t.Fatal("corrupt lock overwritten")
	}
}

func TestRetryBusy(t *testing.T) {
	errBusy, errOther := errors.New("busy"), errors.New("other")
	busy := func(err error) bool { return errors.Is(err, errBusy) }
	run := func(errs ...error) (calls int, err error) {
		err = retryBusy(func() error {
			calls++
			return errs[min(calls, len(errs))-1]
		}, busy)
		return calls, err
	}
	if n, err := run(errBusy, errBusy, nil); n != 3 || err != nil {
		t.Errorf("busy twice: %d calls, %v", n, err)
	}
	if n, err := run(errOther, nil); n != 1 || !errors.Is(err, errOther) {
		t.Errorf("another error: %d calls, %v", n, err)
	}
	if n, err := run(errBusy); n < 2 || !errors.Is(err, errBusy) {
		t.Errorf("always busy: %d calls, %v", n, err)
	}
}

func TestLockConcurrentProcesses(t *testing.T) {
	e := newEnv(t)
	const n = 6
	for i := range n {
		e.installSigned(fmt.Sprintf("p%d", i), "1.0.0")
	}
	// Two stores on the same files stand for two Vigie processes.
	other, err := Open(Options{DataDir: e.root, LockPath: e.lock, VigieVersion: "1.0.0", Fetcher: e.fetch})
	if err != nil {
		t.Fatal(err)
	}
	stores := []Store{e.s, other}
	var wg sync.WaitGroup
	for i := range n {
		for round := range 5 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s := stores[(i+round)%2]
				if err := s.SetEnabled(fmt.Sprintf("p%d", i), round%2 == 1); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := stores[i%2].Installed(); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	l, err := e.s.Lock()
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Plugins) != n {
		t.Fatalf("lost entries: %d", len(l.Plugins))
	}
	// Every plugin ends in a consistent state, set last by one of the goroutines.
	for i := range n {
		if err := e.s.SetEnabled(fmt.Sprintf("p%d", i), false); err != nil {
			t.Fatal(err)
		}
	}
	list, _ := e.s.Installed()
	for _, p := range list {
		if p.Lock.Enabled || p.Status != StatusOK {
			t.Errorf("%s: %+v", p.Name, p)
		}
	}
}

func TestLockBusy(t *testing.T) {
	e := newEnv(t)
	e.installSigned("demo", "1.0.0")
	s := e.s.(*fsStore)
	release, err := s.flock()
	if err != nil {
		t.Fatal(err)
	}
	other, _ := Open(Options{DataDir: e.root, LockPath: e.lock, LockTimeout: 200 * time.Millisecond})
	err = other.SetEnabled("demo", false)
	release()
	if !errors.Is(err, ErrLockBusy) {
		t.Fatalf("err = %v", err)
	}
	if err := other.SetEnabled("demo", false); err != nil {
		t.Fatal(err)
	}
}

func TestAtomicWriteLeavesNoTempFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cfg")
	p := filepath.Join(dir, "plugins.lock")
	for i := range 3 {
		if err := writeFileAtomic(p, fmt.Appendf(nil, "v%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("entries: %v", entries)
	}
	if data, _ := os.ReadFile(p); string(data) != "v2" {
		t.Fatalf("content %q", data)
	}
}

func TestRiskGrouping(t *testing.T) {
	groups := GroupByRisk([]string{"ui:notify", "kubeconfig", "k8s:write:deployments.apps", "fs:write:~/.cache/x",
		"network:https://x.example.com", "k8s:read:pods", "clipboard", "k8s:write:*", "k8s:exec", "k8s:secrets", "k8s:read:secrets"})
	got := map[protocol.Risk][]string{}
	var order []protocol.Risk
	for _, g := range groups {
		got[g.Risk] = g.Permissions
		order = append(order, g.Risk)
	}
	want := map[protocol.Risk][]string{
		protocol.RiskDangerous: {"fs:write:~/.cache/x", "k8s:exec", "k8s:secrets", "k8s:write:*", "kubeconfig"},
		protocol.RiskHigh:      {"k8s:write:deployments.apps", "network:https://x.example.com"},
		protocol.RiskMedium:    {"clipboard", "k8s:read:secrets"},
		protocol.RiskLow:       {"k8s:read:pods", "ui:notify"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	if !slices.Equal(order, []protocol.Risk{protocol.RiskDangerous, protocol.RiskHigh, protocol.RiskMedium, protocol.RiskLow}) {
		t.Errorf("order %v", order)
	}
	if Risk("not-a-permission") != protocol.RiskDangerous || Describe("kubeconfig") == "" {
		t.Error("unknown permissions must be dangerous")
	}
	if m := missing([]string{"ui:notify", "k8s:read:pods"}, []string{"ui:notify", "k8s:read:*"}); !slices.Equal(m, []string{"k8s:read:pods"}) {
		t.Errorf("missing = %v", m)
	}
}

func TestDefaultPaths(t *testing.T) {
	cfg, data := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("XDG_DATA_HOME", data)
	if got := DefaultLockPath(); got != filepath.Join(cfg, "vigie", "plugins.lock") {
		t.Errorf("lock path %s", got)
	}
	if got := DefaultDataDir(); got != filepath.Join(data, "vigie", "plugins") {
		t.Errorf("data dir %s", got)
	}
	// Without XDG_CONFIG_HOME, ~/.config/vigie wins when Vigie's config is there.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	if err := os.MkdirAll(filepath.Join(home, ".config", "vigie"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".config", "vigie", "config.yaml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := DefaultLockPath(); got != filepath.Join(home, ".config", "vigie", "plugins.lock") {
		t.Errorf("lock path %s", got)
	}
}
